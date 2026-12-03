package compose

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/AitorConS/jerboa/internal/durable"
)

// storeVersion is the format of a project file. A file of a newer format is
// refused rather than rewritten in the old one.
const storeVersion = 1

// maxRecordSize bounds a project file read back from disk.
const maxRecordSize = 4 << 20

// Store keeps the state of every compose project of a daemon, one file per
// project, each replaced whole with internal/durable: after a crash a file
// holds either its previous state or its new one.
type Store struct {
	dir string
	mu  sync.Mutex
	// byVM maps the ID of each VM a project records to the project, so
	// the daemon can tell whether a VM is a project's without reading every
	// file. It is rebuilt from the files when stale: at first use and after
	// a write that failed, which may or may not have reached the disk.
	byVM  map[string]string
	stale bool
}

type record struct {
	Version int `json:"version"`
	State
}

// OpenStore opens (creating it if needed) the store in dir and removes what
// interrupted writes left behind.
func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("compose store: %w", err)
	}
	if n, _ := durable.RemoveTemps(dir); n > 0 {
		slog.Info("compose store: removed files of interrupted writes", "dir", dir, "count", n)
	}
	return &Store{dir: dir, stale: true}, nil
}

// path is where a project's state is kept. The identifier is hashed: it is
// whatever the client chose (the CLI uses a path) and is never a file name.
func (s *Store) path(project string) string {
	sum := sha256.Sum256([]byte(project))
	return filepath.Join(s.dir, fmt.Sprintf("%x.json", sum[:16]))
}

// Get returns a project's state, or an error wrapping os.ErrNotExist when the
// store has none.
func (s *Store) Get(project string) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.read(s.path(project))
	if err != nil {
		return State{}, err
	}
	if st.Project != project {
		// Two identifiers with one digest: not this project's file.
		return State{}, fmt.Errorf("compose store: %s records project %q: %w", filepath.Base(s.path(project)), st.Project, os.ErrNotExist)
	}
	return st, nil
}

// Put records a project's state, replacing any it had.
func (s *Store) Put(st State) error {
	if err := CheckState(st); err != nil {
		return fmt.Errorf("compose store: %w", err)
	}
	data, err := json.MarshalIndent(record{Version: storeVersion, State: st}, "", "  ")
	if err != nil {
		return fmt.Errorf("compose store: marshal: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := durable.WriteFile(s.path(st.Project), data, 0o600); err != nil {
		s.stale = true
		return fmt.Errorf("compose store: %w", err)
	}
	if !s.stale {
		s.forget(st.Project)
		for _, id := range st.Services {
			s.byVM[id] = st.Project
		}
	}
	return nil
}

// forget drops a project from byVM.
func (s *Store) forget(project string) {
	for id, p := range s.byVM {
		if p == project {
			delete(s.byVM, id)
		}
	}
}

// ProjectOf returns the project that records the VM id, if one does.
func (s *Store) ProjectOf(id string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stale {
		states, err := s.list()
		if err != nil {
			return "", false, err
		}
		s.byVM = map[string]string{}
		for _, st := range states {
			for _, vmID := range st.Services {
				s.byVM[vmID] = st.Project
			}
		}
		s.stale = false
	}
	project, ok := s.byVM[id]
	return project, ok, nil
}

// Delete forgets a project. Forgetting one the store does not have succeeds.
func (s *Store) Delete(project string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.path(project)); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.stale = true
		return fmt.Errorf("compose store: %w", err)
	}
	if !s.stale {
		s.forget(project)
	}
	durable.SyncDir(s.dir)
	return nil
}

// List returns every project's state, ordered by project. A file that cannot
// be read is logged and left out, so one damaged project does not hide the
// others; Get on it reports the error.
func (s *Store) List() ([]State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.list()
}

func (s *Store) list() ([]State, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("compose store: %w", err)
	}
	out := []State{}
	for _, e := range entries {
		if !e.Type().IsRegular() || durable.IsTemp(e.Name()) || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(s.dir, e.Name())
		st, err := s.read(path)
		if err == nil && s.path(st.Project) != path {
			err = fmt.Errorf("it records project %q, which is kept elsewhere", st.Project)
		}
		if err != nil {
			slog.Warn("compose store: skipping unreadable project", "file", path, "err", err)
			continue
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Project < out[j].Project })
	return out, nil
}

func (s *Store) read(path string) (State, error) {
	f, err := os.Open(path) //nolint:gosec // G304: a file of the store, named by a digest.
	if err != nil {
		return State{}, fmt.Errorf("compose store: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := readAtMost(f, maxRecordSize)
	if err != nil {
		return State{}, fmt.Errorf("compose store: read %s: %w", filepath.Base(path), err)
	}
	var rec record
	if err := json.Unmarshal(data, &rec); err != nil {
		return State{}, fmt.Errorf("compose store: parse %s: %w", filepath.Base(path), err)
	}
	if rec.Version != storeVersion {
		return State{}, fmt.Errorf("compose store: %s has format version %d; this jerboad reads version %d", filepath.Base(path), rec.Version, storeVersion)
	}
	if err := CheckState(rec.State); err != nil {
		return State{}, fmt.Errorf("compose store: %s: %w", filepath.Base(path), err)
	}
	if rec.Services == nil {
		rec.Services = map[string]string{}
	}
	return rec.State, nil
}

func readAtMost(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err //nolint:wrapcheck // wrapped by the caller
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file is larger than the %d bytes a project may hold", limit)
	}
	return data, nil
}
