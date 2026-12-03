package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/compose"
)

// Earlier versions kept a compose project's state on the client: in
// ~/.jerboa/compose/<hash>.json and, before that, in a file next to the
// compose file. The daemon keeps it now. A state found in either place is
// checked here, handed to the daemon (Compose.Import, which checks the VMs it
// names), and removed only once the daemon holds it, so a running stack is
// never lost track of.

// errForeignState marks a state file that compose up did not write for the
// project it is found for. Nothing it names may be stopped or removed.
var errForeignState = errors.New("not written by compose up for this project")

// canonicalComposePath is the absolute path of composeFile with symlinks
// resolved. A compose file that is gone resolves through its directory, so
// that a project whose file was deleted keeps its identity and can still be
// taken down.
func canonicalComposePath(composeFile string) string {
	canonical, err := filepath.Abs(composeFile)
	if err != nil {
		canonical = filepath.Clean(composeFile)
	}
	if resolved, err := filepath.EvalSymlinks(canonical); err == nil {
		return resolved
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(canonical)); err == nil {
		return filepath.Join(dir, filepath.Base(canonical))
	}
	return canonical
}

// composeProject identifies a compose project. It is the path where earlier
// versions kept the state, next to the compose file; it is what the daemon
// keeps the project under and is hashed into the names of the project's
// networks and volumes, so it must not change.
func composeProject(composeFile string) string {
	canonical := canonicalComposePath(composeFile)
	sum := sha256.Sum256([]byte(canonical))
	return filepath.Join(filepath.Dir(canonical), fmt.Sprintf(".jerboa-compose-%x.json", sum[:16]))
}

// legacyStateFilePath is where the oldest versions kept a project's state: in
// the project directory, where whoever wrote the project can put one too.
func legacyStateFilePath(composeFile string) string { return composeProject(composeFile) }

// composeScopePrefix is what the project puts before the names of the
// networks and volumes it owns.
func composeScopePrefix(composeFile string) string {
	return compose.ScopePrefix(composeProject(composeFile))
}

// clientStateDir is where the previous version kept the state of every
// compose project of this user.
func clientStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".jerboa", "compose")
	}
	return filepath.Join(home, ".jerboa", "compose")
}

// stateFilePath is where the previous version kept a project's state.
func stateFilePath(composeFile string) string {
	sum := sha256.Sum256([]byte(canonicalComposePath(composeFile)))
	return filepath.Join(clientStateDir(), fmt.Sprintf("%x.json", sum[:16]))
}

// loadState reads a project's client-side state from the user's compose state
// directory or, failing that, from the state file next to the compose file.
// Either file must pass readStateFile's checks. It returns an error wrapping
// os.ErrNotExist when there is neither.
func loadState(composeFile string) (compose.State, string, error) {
	path := stateFilePath(composeFile)
	state, err := readStateFile(path, composeFile)
	if !errors.Is(err, os.ErrNotExist) {
		return state, path, err
	}
	path = legacyStateFilePath(composeFile)
	state, err = readStateFile(path, composeFile)
	return state, path, err
}

func readStateFile(path, composeFile string) (compose.State, error) {
	foreign := func(reason string) error {
		return fmt.Errorf("state file %s is %w: %s; remove it if you did not create it", path, errForeignState, reason)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return compose.State{}, fmt.Errorf("read state: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return compose.State{}, foreign("it is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return compose.State{}, fmt.Errorf("read state: %w", err)
	}
	defer func() { _ = f.Close() }()
	// Check the file that was opened, not one swapped in after the Lstat.
	opened, err := f.Stat()
	if err != nil {
		return compose.State{}, fmt.Errorf("read state: %w", err)
	}
	if !os.SameFile(fi, opened) {
		return compose.State{}, foreign("it changed while being read")
	}
	if err := checkStateFileOwner(opened); err != nil {
		return compose.State{}, foreign(err.Error())
	}
	data, err := io.ReadAll(io.LimitReader(f, 4<<20))
	if err != nil {
		return compose.State{}, fmt.Errorf("read state: %w", err)
	}
	var state compose.State
	if err := json.Unmarshal(data, &state); err != nil {
		return compose.State{}, fmt.Errorf("parse state %s: %w", path, err)
	}
	if err := checkState(composeFile, state); err != nil {
		return compose.State{}, foreign(err.Error())
	}
	return state, nil
}

// checkState accepts a state only if it records this project and names no
// network or volume outside the project's scope, so that compose down cannot
// be pointed at another project's resources.
func checkState(composeFile string, state compose.State) error {
	if state.Project != composeProject(composeFile) {
		return fmt.Errorf("it records project %q", state.Project)
	}
	return compose.CheckState(state)
}

// importClientState hands the daemon the state an earlier version kept on
// this machine for composeFile, if there is one, and then removes it. The
// daemon checks that each VM it names is that service's, by full ID and name.
// While the compose file can be read, every service the state records must
// also be in it. A stack whose compose file was deleted, moved or broken
// since is still handed over, as the previous version's down read only the
// state, so that it can be stopped. A state that fails a check is left where
// it is and reported, and nothing it names is touched.
func importClientState(ctx context.Context, client *api.Client, composeFile string) error {
	state, path, err := loadState(composeFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// An earlier version may have left the state in both places. Both are
	// removed once the daemon holds it, so they must record the same stack:
	// otherwise the VMs of one would be lost track of.
	if path == stateFilePath(composeFile) {
		legacy := legacyStateFilePath(composeFile)
		if other, err := readStateFile(legacy, composeFile); err == nil && !sameClientState(state, other) {
			return fmt.Errorf("%s and %s are two different compose states of this project; remove the one that is not current (jerboa ps lists the VMs) and run the command again", path, legacy)
		}
	}
	if f, err := readComposeFile(composeFile); err == nil {
		for name := range state.Services {
			if _, ok := f.Services[name]; !ok {
				return fmt.Errorf("state file %s is %w: service %q is not in the compose file", path, errForeignState, name)
			}
		}
	}
	state.Name = canonicalComposePath(composeFile)
	if _, err := client.ComposeImport(ctx, state); err != nil {
		if isMethodNotFound(err) {
			return fmt.Errorf("the running daemon is older than this CLI and does not keep compose projects; restart the daemon (the state in %s is kept)", path)
		}
		return fmt.Errorf("hand the compose state in %s to the daemon: %w", path, err)
	}
	return removeClientState(composeFile)
}

// removeClientState removes the client-side state of composeFile from both
// places it may be. A file next to the compose file is removed only if it is
// this project's state; anything else stays to be reported.
func removeClientState(composeFile string) error {
	if err := os.Remove(stateFilePath(composeFile)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove the compose state the daemon now keeps: %w", err)
	}
	legacy := legacyStateFilePath(composeFile)
	if _, err := readStateFile(legacy, composeFile); err == nil {
		if err := os.Remove(legacy); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove the compose state the daemon now keeps: %w", err)
		}
	}
	return nil
}

// sameClientState reports whether two client-side states record the same
// stack, ignoring the display name and empty versus missing maps and lists.
func sameClientState(a, b compose.State) bool {
	norm := func(s compose.State) string {
		s.Name = ""
		for _, m := range []*map[string]string{&s.Services, &s.ServiceNetworks, &s.ServiceIPs} {
			if len(*m) == 0 {
				*m = nil
			}
		}
		if len(s.CreatedVolumes) == 0 {
			s.CreatedVolumes = nil
		}
		if len(s.CreatedNetworks) == 0 {
			s.CreatedNetworks = nil
		}
		data, _ := json.Marshal(s) // strings, maps and slices always marshal
		return string(data)
	}
	return norm(a) == norm(b)
}
