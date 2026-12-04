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
	"github.com/AitorConS/jerboa/internal/durable"
)

// Earlier versions kept a compose project's state on the client: in
// ~/.jerboa/compose/<hash>.json and, before that, in a file next to the
// compose file. The daemon keeps it now. A state found in either place is
// checked here and handed to the daemon (Compose.Import, which checks the VMs
// it names).
//
// The file in ~/.jerboa/compose is not removed once the daemon holds the
// state: it is kept as a copy of the daemon's project, written after every
// compose command, so that the previous release, which reads only that file,
// still manages the stack after a downgrade. The copy is marked as written
// for the daemon (keptByDaemon); the previous release drops the mark
// whenever it writes the file itself. So a marked file is only a copy and is
// never handed over again, while an unmarked one records what an earlier CLI
// did after the daemon took the project, and replaces the daemon's state.
// A state file next to the compose file is removed once handed over, as the
// previous release already moved it to ~/.jerboa/compose.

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

// clientStateFile is the format of a client-side state file: the state the
// previous release reads and writes, and the mark of a copy this CLI wrote
// of the daemon's project, which the previous release ignores and drops.
type clientStateFile struct {
	compose.State
	KeptByDaemon bool `json:"kept_by_daemon,omitempty"`
}

// loadState reads a project's client-side state from the user's compose state
// directory or, failing that, from the state file next to the compose file.
// Either file must pass readStateFile's checks. It returns an error wrapping
// os.ErrNotExist when there is neither.
func loadState(composeFile string) (clientStateFile, string, error) {
	path := stateFilePath(composeFile)
	state, err := readStateFile(path, composeFile)
	if !errors.Is(err, os.ErrNotExist) {
		return state, path, err
	}
	path = legacyStateFilePath(composeFile)
	state, err = readStateFile(path, composeFile)
	return state, path, err
}

func readStateFile(path, composeFile string) (clientStateFile, error) {
	foreign := func(reason string) error {
		return fmt.Errorf("state file %s is %w: %s; remove it if you did not create it", path, errForeignState, reason)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return clientStateFile{}, fmt.Errorf("read state: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return clientStateFile{}, foreign("it is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return clientStateFile{}, fmt.Errorf("read state: %w", err)
	}
	defer func() { _ = f.Close() }()
	// Check the file that was opened, not one swapped in after the Lstat.
	opened, err := f.Stat()
	if err != nil {
		return clientStateFile{}, fmt.Errorf("read state: %w", err)
	}
	if !os.SameFile(fi, opened) {
		return clientStateFile{}, foreign("it changed while being read")
	}
	if err := checkStateFileOwner(opened); err != nil {
		return clientStateFile{}, foreign(err.Error())
	}
	data, err := io.ReadAll(io.LimitReader(f, 4<<20))
	if err != nil {
		return clientStateFile{}, fmt.Errorf("read state: %w", err)
	}
	var state clientStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return clientStateFile{}, fmt.Errorf("parse state %s: %w", path, err)
	}
	if err := checkState(composeFile, state.State); err != nil {
		return clientStateFile{}, foreign(err.Error())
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

// importClientState hands the daemon the state an earlier CLI kept on this
// machine for composeFile, if there is one that is not already a copy of the
// daemon's, and then leaves a copy of what the daemon holds in its place. The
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
	home := stateFilePath(composeFile)
	if state.KeptByDaemon {
		// A copy this CLI wrote: the daemon's state is the current one.
		return nil
	}
	// An earlier version may have left the state in both places. Both are
	// replaced once the daemon holds it, so they must record the same stack:
	// otherwise the VMs of one would be lost track of.
	if path == home {
		legacy := legacyStateFilePath(composeFile)
		if other, err := readStateFile(legacy, composeFile); err == nil && !sameClientState(state.State, other.State) {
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
	imported := state.State
	imported.Name = canonicalComposePath(composeFile)
	// An unmarked file in ~/.jerboa/compose was written by an earlier CLI
	// after anything this CLI recorded (this CLI marks every copy it writes):
	// it is newer than what the daemon may keep. A file next to the compose
	// file is only ever older, and can be put there by the project's author.
	p, err := client.ComposeImport(ctx, imported, path == home)
	if err != nil {
		if isMethodNotFound(err) {
			return fmt.Errorf("the running daemon is older than this CLI and does not keep compose projects; restart the daemon (the state in %s is kept)", path)
		}
		return fmt.Errorf("hand the compose state in %s to the daemon: %w", path, err)
	}
	if err := removeLegacyState(composeFile); err != nil {
		return err
	}
	if err := writeClientCopy(composeFile, p); err != nil {
		// Without the mark, the file would be handed over again and replace
		// whatever the daemon does next: remove it instead.
		if rmErr := os.Remove(home); rmErr != nil && !os.IsNotExist(rmErr) {
			return fmt.Errorf("keep a copy of the compose state for earlier versions: %w; remove %s: %w", err, home, rmErr)
		}
	}
	return nil
}

// removeLegacyState removes the state file next to composeFile, if it is
// this project's state; anything else stays to be reported.
func removeLegacyState(composeFile string) error {
	legacy := legacyStateFilePath(composeFile)
	if _, err := readStateFile(legacy, composeFile); err == nil {
		if err := os.Remove(legacy); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove the compose state the daemon now keeps: %w", err)
		}
	}
	return nil
}

// removeClientState removes the client-side state of composeFile from both
// places it may be. A file next to the compose file is removed only if it is
// this project's state.
func removeClientState(composeFile string) error {
	if err := os.Remove(stateFilePath(composeFile)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove the copy of the compose state: %w", err)
	}
	return removeLegacyState(composeFile)
}

// clientCopyOf is the state the previous release would have kept for the
// project the daemon describes: each service with the VM shown for it, and
// what the project owns. A service without a VM is left out, as the
// previous release records a service only once its VM is started.
func clientCopyOf(p api.ComposeProject) compose.State {
	s := compose.State{
		Project:         p.Project,
		Services:        map[string]string{},
		CreatedVolumes:  p.Volumes,
		CreatedNetworks: p.Networks,
	}
	for _, svc := range p.Services {
		if svc.ID == "" {
			continue
		}
		s.Services[svc.Service] = svc.ID
		if svc.Network != "" {
			if s.ServiceNetworks == nil {
				s.ServiceNetworks = map[string]string{}
			}
			s.ServiceNetworks[svc.Service] = svc.Network
		}
		if svc.IP != "" {
			if s.ServiceIPs == nil {
				s.ServiceIPs = map[string]string{}
			}
			s.ServiceIPs[svc.Service] = svc.IP
		}
	}
	return s
}

// writeClientCopy writes, marked, the copy of the daemon's project p that
// the previous release reads for composeFile.
func writeClientCopy(composeFile string, p api.ComposeProject) error {
	state := clientCopyOf(p)
	if err := checkState(composeFile, state); err != nil {
		return fmt.Errorf("the daemon's project is not this compose file's: %w", err)
	}
	data, err := json.MarshalIndent(clientStateFile{State: state, KeptByDaemon: true}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal compose state: %w", err)
	}
	path := stateFilePath(composeFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	if err := durable.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// removeClientCopy removes the copy of a project the daemon no longer keeps.
// A file that is not a copy (an earlier CLI wrote it, and it is handed over
// by the next command) is left.
func removeClientCopy(composeFile string) error {
	path := stateFilePath(composeFile)
	if !isClientCopy(path, composeFile) {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

// isClientCopy reports whether path holds a copy this CLI wrote of the
// daemon's project. A file that is missing, fails the checks or is not
// marked is not one.
func isClientCopy(path, composeFile string) bool {
	state, err := readStateFile(path, composeFile)
	return err == nil && state.KeptByDaemon
}

// syncClientCopy brings the copy of composeFile's project up to date with
// the daemon after a command that may have changed it. The command has
// already done its work, so a failure is a warning: the previous release
// would see the stack as it was before.
func syncClientCopy(ctx context.Context, client *api.Client, errOut io.Writer, composeFile string) {
	p, err := client.ComposeGet(ctx, composeProject(composeFile))
	switch {
	case api.IsNotFound(err):
		err = removeClientCopy(composeFile)
	case err == nil:
		err = writeClientCopy(composeFile, p)
	}
	warnClientCopy(errOut, err)
}

// warnClientCopy reports a copy that could not be brought up to date.
func warnClientCopy(errOut io.Writer, err error) {
	if err != nil {
		fmt.Fprintf(errOut, "warning: the copy of the compose state that earlier versions of jerboa read is not up to date: %s\n", termField(err.Error()))
	}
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
