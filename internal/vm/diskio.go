//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import "fmt"

// Disk I/O engines (Config.DiskIOEngine).
const (
	// DiskIOEngineSync performs blocking host I/O on the VMM's device thread,
	// one request at a time. It has no kernel requirements.
	DiskIOEngineSync = "sync"
	// DiskIOEngineAsync asked for io_uring host I/O. Spark runs block I/O on
	// its own workers and refuses it; the value stays so that a VM recorded
	// with it is told why it cannot start.
	DiskIOEngineAsync = "async"
)

// Volume cache modes (Config.VolumeCache).
const (
	// VolumeCacheWriteback forwards guest flush requests to host storage, so
	// an fsync inside the guest (e.g. a database commit) survives a host crash.
	// It is the default for volumes on every hypervisor.
	VolumeCacheWriteback = "writeback"
	// VolumeCacheUnsafe ignores guest flushes. Writes are faster, but data the
	// guest believed durable can be lost if the host crashes or loses power.
	VolumeCacheUnsafe = "unsafe"
)

// validateDiskIO checks the hypervisor-neutral disk I/O options.
func validateDiskIO(cfg Config) error {
	switch cfg.DiskIOEngine {
	case "", DiskIOEngineSync, DiskIOEngineAsync:
	default:
		return fmt.Errorf("validate config: DiskIOEngine %q is invalid (want %s or %s)", cfg.DiskIOEngine, DiskIOEngineSync, DiskIOEngineAsync)
	}
	switch cfg.VolumeCache {
	case "", VolumeCacheWriteback, VolumeCacheUnsafe:
	default:
		return fmt.Errorf("validate config: VolumeCache %q is invalid (want %s or %s)", cfg.VolumeCache, VolumeCacheWriteback, VolumeCacheUnsafe)
	}
	return nil
}
