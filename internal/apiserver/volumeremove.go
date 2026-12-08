//go:build linux || (darwin && arm64) || (windows && amd64)

package apiserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/volume"
)

func (s *Server) volumeUnused(disk string) error {
	target, err := os.Stat(disk)
	if err != nil {
		return fmt.Errorf("volume stat: %w", err)
	}
	for _, v := range s.mgr.List() {
		for _, mount := range v.Cfg.Volumes {
			mounted, err := os.Stat(mount.DiskPath)
			if filepath.Clean(mount.DiskPath) == filepath.Clean(disk) || (err == nil && os.SameFile(target, mounted)) {
				return fmt.Errorf("volume is referenced by VM %s; remove the VM first", v.ID)
			}
		}
	}
	return nil
}

// volumePathUnmounted is volumeUnused for a disk that no longer exists: no
// VM may name its path.
func (s *Server) volumePathUnmounted(disk string) error {
	for _, v := range s.mgr.List() {
		for _, mount := range v.Cfg.Volumes {
			if filepath.Clean(mount.DiskPath) == filepath.Clean(disk) {
				return fmt.Errorf("volume is referenced by VM %s; remove the VM first", v.ID)
			}
		}
	}
	return nil
}

func (s *Server) handleVolumeRemove(raw json.RawMessage) (any, *api.RPCError) {
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	var p api.VolumeRemoveParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: err.Error()}
	}
	fail := volumeRPCError
	// Only volumes of the daemon's own store are removed: a disk path names
	// the volume to check, never another directory to delete from.
	if s.volStore == nil {
		return nil, fail(fmt.Errorf("volume store disabled"))
	}
	vol, err := s.volStore.Get(p.Name)
	if err != nil {
		return nil, fail(err)
	}
	if p.DiskPath != "" && filepath.Clean(vol.DiskPath) != filepath.Clean(p.DiskPath) {
		return nil, fail(fmt.Errorf("volume path mismatch"))
	}
	if _, statErr := os.Stat(vol.DiskPath); os.IsNotExist(statErr) {
		// A volume that lost its disk (the doctor reports it, with this
		// command as the remedy) has nothing to compare by inode: it goes
		// unless a VM still names its path.
		if err := s.volumePathUnmounted(vol.DiskPath); err != nil {
			return nil, fail(err)
		}
	} else if err := s.volumeUnused(vol.DiskPath); err != nil {
		return nil, fail(err)
	}
	if err := s.volStore.Remove(p.Name); err != nil {
		return nil, fail(err)
	}
	return map[string]string{"status": "ok"}, nil
}

// handleVolumeConvert moves a volume of the C kernel's file system to the
// jerboa kernel's, keeping the TFS disk beside it. No VM may have it
// attached, and none can attach it while the conversion runs.
func (s *Server) handleVolumeConvert(ctx context.Context, raw json.RawMessage) (any, *api.RPCError) {
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	var p api.VolumeConvertParams
	if err := json.Unmarshal(raw, &p); err != nil || p.Name == "" {
		return nil, &api.RPCError{Code: -32602, Message: "invalid volume convert parameters"}
	}
	if s.volStore == nil {
		return nil, volumeRPCError(fmt.Errorf("volume store disabled"))
	}
	if s.burrow == nil {
		return nil, &api.RPCError{Code: -32000, Message: "this daemon cannot convert volumes for the jerboa kernel: start jerboad with --burrow PATH, or put burrow on its PATH"}
	}
	vol, err := s.volStore.Get(p.Name)
	if err != nil {
		return nil, volumeRPCError(err)
	}
	if err := s.volumeUnused(vol.DiskPath); err != nil {
		return nil, volumeRPCError(err)
	}
	kept, err := volume.ConvertToBurrow(ctx, vol.DiskPath, s.burrowConvert)
	if err != nil {
		return nil, volumeRPCError(err)
	}
	return api.VolumeConvertResult{Name: p.Name, Converted: kept != "", Kept: kept}, nil
}

// burrowConvert copies a TFS volume into a new Burrow image with the burrow
// tool, which verifies the copy.
func (s *Server) burrowConvert(ctx context.Context, src, dst string, size int64) error {
	return runBurrow(s.burrow(ctx, "convert", src, dst, "--size", strconv.FormatInt(size, 10)))
}
