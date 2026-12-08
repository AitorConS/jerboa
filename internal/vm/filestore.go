//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/AitorConS/jerboa/internal/durable"
)

// vmState is the on-disk representation of a VM, used for persistence.
type vmState struct {
	ID              string     `json:"id"`
	Config          Config     `json:"config"`
	State           State      `json:"state"`
	CreatedAt       time.Time  `json:"created_at"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	StoppedAt       *time.Time `json:"stopped_at,omitempty"`
	DaemonRecovered bool       `json:"daemon_recovered,omitempty"`
	HealthStatus    string     `json:"health_status,omitempty"`
	RestartCount    int        `json:"restart_count,omitempty"`
	PID             int        `json:"pid,omitempty"`
}

// FileStore is a Store that persists VM state to disk as JSON files.
// It wraps a MemoryStore for in-memory lookups and mirrors every mutation
// to ~/.jerboa/vms/<id>/state.json.
type FileStore struct {
	MemoryStore
	root string // e.g. ~/.jerboa/vms
	mu   sync.Mutex
}

// NewFileStore returns a FileStore rooted at dir (~/.jerboa/vms).
// Call Restore() to load any previously persisted VMs.
func NewFileStore(dir string) *FileStore {
	return &FileStore{
		MemoryStore: *NewMemoryStore(),
		root:        dir,
	}
}

func (s *FileStore) Create(cfg Config) (*VM, error) {
	v, err := s.MemoryStore.Create(cfg)
	if err != nil {
		return nil, err
	}
	if err := s.writeState(v); err != nil {
		_ = s.MemoryStore.Remove(v.ID)
		return nil, fmt.Errorf("persist vm %s: %w", v.ID, err)
	}
	return v, nil
}

func (s *FileStore) Remove(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.MemoryStore.Remove(id); err != nil {
		return err
	}
	dir := filepath.Join(s.root, id)
	if err := os.RemoveAll(dir); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove vm dir %s: %w", id, err)
	}
	return nil
}

func (s *FileStore) Save(v *VM) error {
	return s.writeState(v)
}

// Restore loads all persisted VMs from disk into memory. VMs that were
// in the "running" or "starting" state are marked as "stopped" with
// DaemonRecovered=true, since the QEMU process died with the daemon.
func (s *FileStore) Restore() error {
	s.mu.Lock()

	entries, err := os.ReadDir(s.root)
	if err != nil {
		s.mu.Unlock()
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("restore: read vms dir: %w", err)
	}

	// VMs whose in-memory state diverged from disk during recovery; persisted
	// after the lock is released since Save re-acquires s.mu.
	var toSave []*VM

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.root, e.Name(), "state.json"))
		if err != nil {
			slog.Warn("restore: skip vm", "id", e.Name(), "err", err)
			continue
		}
		var st vmState
		if err := json.Unmarshal(data, &st); err != nil {
			slog.Warn("restore: parse vm state", "id", e.Name(), "err", err)
			continue
		}
		v := &VM{
			ID:              st.ID,
			Cfg:             st.Config,
			State:           st.State,
			CreatedAt:       st.CreatedAt,
			StartedAt:       st.StartedAt,
			StoppedAt:       st.StoppedAt,
			RestartCount:    st.RestartCount,
			DaemonRecovered: st.DaemonRecovered,
			done:            make(chan struct{}),
		}
		if st.HealthStatus != "" {
			v.HealthStatus = HealthStatus(st.HealthStatus)
		}

		switch st.State {
		case StateRunning, StateStarting, StateStopping:
			// A stop in progress when the daemon exited is resolved like a
			// running VM: re-adopted if its process survived, else stopped.
			// Re-adopt the process if it survived the daemon; otherwise mark
			// the VM stopped and flag it as daemon-recovered.
			if recoverVM(s, v, st.PID) {
				toSave = append(toSave, v)
			}
		case StateStopped:
			close(v.done)
		default:
			// StateCreated or unknown: keep as-is.
		}

		s.vms[v.ID] = v
	}
	s.mu.Unlock()

	// Persist the recovered stopped state so a dead VM is not re-recovered (and
	// its network re-reconciled) on every subsequent daemon restart.
	for _, v := range toSave {
		if err := s.Save(v); err != nil {
			slog.Warn("restore: persist recovered vm", "vm_id", v.ID, "err", err)
		}
	}
	return nil
}

func (s *FileStore) writeState(v *VM) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.Get(v.ID); err != nil {
		return nil
	}
	v.mu.RLock()
	st := vmState{
		ID:              v.ID,
		Config:          v.Cfg,
		State:           v.State,
		CreatedAt:       v.CreatedAt,
		StartedAt:       v.StartedAt,
		StoppedAt:       v.StoppedAt,
		DaemonRecovered: v.DaemonRecovered,
		HealthStatus:    string(v.HealthStatus),
		RestartCount:    v.RestartCount,
		PID:             v.pid,
	}
	v.mu.RUnlock()

	dir := filepath.Join(s.root, v.ID)
	// state.json persists the VM's full config, including any environment
	// passed with -e (which may hold secrets), so keep it owner-only.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create vm dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chmod vm dir: %w", err)
	}

	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal vm state: %w", err)
	}

	path := filepath.Join(dir, "state.json")
	// Rewritten on every state change of a start or stop, where a flush to
	// stable storage costs milliseconds; an atomic replace keeps a daemon crash
	// from ever leaving half a file, and Restore skips a record a power cut
	// emptied.
	if err := durable.WriteFileNoSync(path, data, 0o600); err != nil {
		return fmt.Errorf("write vm state: %w", err)
	}
	return nil
}
