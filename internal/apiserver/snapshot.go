//go:build linux || (darwin && arm64) || (windows && amd64)

package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	hypervisorpkg "github.com/AitorConS/jerboa/internal/hypervisor"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/snapshot"
	"github.com/AitorConS/jerboa/internal/vm"
)

// snapshotManager is implemented only by backends with snapshot support
// (Firecracker on Linux, Spark on macOS); vm.Manager is not widened.
type snapshotManager interface {
	SnapshotCreate(ctx context.Context, id, name string) (snapshot.Info, error)
	SnapshotRestore(ctx context.Context, id, name string, opts vm.RestoreOptions) error
	SnapshotList() ([]snapshot.Entry, error)
	SnapshotInspect(name string) (snapshot.Info, error)
	SnapshotRemove(name string) error
}

func (s *Server) snapshots() (snapshotManager, *api.RPCError) {
	sm, ok := s.mgr.(snapshotManager)
	if !ok {
		return nil, &api.RPCError{Code: -32000, Message: vm.ErrSnapshotUnsupported.Error() + ": snapshots require the Firecracker backend on Linux or Spark on macOS"}
	}
	return sm, nil
}

func snapshotParams(params json.RawMessage, needID bool) (api.SnapshotParams, *api.RPCError) {
	var p api.SnapshotParams
	if err := json.Unmarshal(params, &p); err != nil {
		return p, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	if p.Name == "" || (needID && p.ID == "") {
		return p, &api.RPCError{Code: -32602, Message: "invalid params: snapshot name and VM id are required"}
	}
	return p, nil
}

func (s *Server) handleSnapshotCreate(ctx context.Context, params json.RawMessage) (any, *api.RPCError) {
	sm, rerr := s.snapshots()
	if rerr != nil {
		return nil, rerr
	}
	p, rerr := snapshotParams(params, true)
	if rerr != nil {
		return nil, rerr
	}
	info, err := sm.SnapshotCreate(ctx, p.ID, p.Name)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return toSnapshotInfo(info), nil
}

// handleSnapshotRestore serializes with VM.Run/VM.Start through resourceMu so
// the network registry checks below and the in-place restore cannot interleave
// with another VM claiming the same IP, name or alias. The lock is held for
// the whole restore, volume copies and Spark's hash of each volume included,
// so other runs, starts and removals wait for it; docs/snapshots.md says so.
// Releasing it once the VM is claimed as restoring needs the claim split out
// of SnapshotRestore, which is not done yet.
func (s *Server) handleSnapshotRestore(ctx context.Context, params json.RawMessage) (any, *api.RPCError) {
	sm, rerr := s.snapshots()
	if rerr != nil {
		return nil, rerr
	}
	p, rerr := snapshotParams(params, true)
	if rerr != nil {
		return nil, rerr
	}
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	v, err := s.mgr.Get(p.ID)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	if st := v.GetState(); st != vm.StateStopped {
		return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("snapshot restore %s: vm is %s; restore is in place and requires a stopped VM", v.ID, st)}
	}
	if err := s.checkRestoreNetwork(v); err != nil {
		return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("snapshot restore %s: %v", v.ID, err)}
	}
	if err := s.checkRestoreVolumes(v); err != nil {
		return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("snapshot restore %s: %v", v.ID, err)}
	}
	// checkRestoreVolumes ran first: a volume another VM has is refused
	// before any volume is overwritten.
	if err := sm.SnapshotRestore(ctx, v.ID, p.Name, vm.RestoreOptions{DiscardVolumeChanges: p.DiscardVolumeChanges}); err != nil {
		s.recordVMError()
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	if s.collectors != nil {
		s.collectors.VMStartsTotal.Inc()
	}
	return toInfo(v), nil
}

// checkRestoreNetwork requires the registered network to keep its subnet and
// gateway, the exact IP to remain this VM's, and the VM name and aliases to be
// unclaimed by other live VMs on that network. Restore never changes network.
func (s *Server) checkRestoreNetwork(v *vm.VM) error {
	c := v.Cfg
	if c.NetworkName == "" {
		return fmt.Errorf("%w: v1 snapshots require a VM attached to a named Jerboa network", vm.ErrSnapshotUnsupported)
	}
	n, err := s.netStore.Get(c.NetworkName)
	if err != nil {
		return fmt.Errorf("network %q is not registered: %w", c.NetworkName, err)
	}
	mask := c.SubnetMask
	if mask == "" {
		mask = "24"
	}
	_, want, err := net.ParseCIDR(c.IPAddress + "/" + mask)
	if err != nil {
		return fmt.Errorf("invalid VM address: %w", err)
	}
	_, have, err := net.ParseCIDR(n.Subnet)
	if err != nil || have.String() != want.String() || n.Gateway != c.GatewayIP {
		return fmt.Errorf("network %q changed subnet or gateway (now %s via %s; VM uses %s via %s)", c.NetworkName, n.Subnet, n.Gateway, want, c.GatewayIP)
	}
	names := slices.Clone(c.NetworkAliases)
	if c.Name != "" {
		names = append(names, c.Name)
	}
	for _, o := range s.mgr.List() {
		if o.ID == v.ID || o.Cfg.NetworkName != c.NetworkName {
			continue
		}
		if o.Cfg.IPAddress == c.IPAddress {
			return fmt.Errorf("IP %s is assigned to VM %s", c.IPAddress, o.ID)
		}
		switch o.GetState() {
		case vm.StateStarting, vm.StateRunning, vm.StateStopping, vm.StateRestoring:
		default:
			continue
		}
		for _, name := range names {
			if o.Cfg.Name == name || slices.Contains(o.Cfg.NetworkAliases, name) {
				return fmt.Errorf("name or alias %q is held by live VM %s on network %q", name, o.ID, c.NetworkName)
			}
		}
	}
	// The reservation belongs to the VM, not to the restore: a stopped VM
	// normally still holds it. Re-reserve if it was released.
	if err := s.netStore.ReserveIP(c.NetworkName, c.IPAddress); err != nil && !errors.Is(err, network.ErrIPAlreadyAllocated) {
		return fmt.Errorf("reserve ip: %w", err)
	}
	return nil
}

// checkRestoreVolumes refuses a restore that would open a volume in place
// while another live VM has it, on the rule Spark holds every VM to: a
// read-only volume may be shared by VMs that all mount it read-only, any
// other only by one VM. Spark's lock on the file would refuse the load too,
// but only after the restore had launched and the lock's error names a path,
// not the VM that holds it.
func (s *Server) checkRestoreVolumes(v *vm.VM) error {
	for _, mine := range v.Cfg.Volumes {
		target, err := os.Stat(mine.DiskPath)
		if err != nil {
			return fmt.Errorf("volume %q at %s: %w", mine.Name(), mine.GuestPath, err)
		}
		for _, o := range s.mgr.List() {
			if o.ID == v.ID {
				continue
			}
			switch o.GetState() {
			case vm.StateStarting, vm.StateRunning, vm.StateStopping, vm.StateRestoring:
			default:
				continue
			}
			for _, theirs := range o.Cfg.Volumes {
				if mine.ReadOnly && theirs.ReadOnly {
					continue
				}
				same := filepath.Clean(theirs.DiskPath) == filepath.Clean(mine.DiskPath)
				if !same {
					info, err := os.Stat(theirs.DiskPath)
					same = err == nil && os.SameFile(target, info)
				}
				if same {
					return fmt.Errorf("volume %q is in use by %s VM %s; stop it first", mine.Name(), o.GetState(), o.ID)
				}
			}
		}
	}
	return nil
}

func (s *Server) handleSnapshotList() (any, *api.RPCError) {
	sm, rerr := s.snapshots()
	if rerr != nil {
		return nil, rerr
	}
	entries, err := sm.SnapshotList()
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	out := make([]api.SnapshotInfo, 0, len(entries))
	for _, e := range entries {
		info := toSnapshotInfo(e.Info)
		if e.Err != nil {
			info.Error = e.Err.Error()
		}
		out = append(out, info)
	}
	return out, nil
}

func (s *Server) handleSnapshotInspect(params json.RawMessage) (any, *api.RPCError) {
	sm, rerr := s.snapshots()
	if rerr != nil {
		return nil, rerr
	}
	p, rerr := snapshotParams(params, false)
	if rerr != nil {
		return nil, rerr
	}
	info, err := sm.SnapshotInspect(p.Name)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return toSnapshotInfo(info), nil
}

func (s *Server) handleSnapshotRemove(params json.RawMessage) (any, *api.RPCError) {
	sm, rerr := s.snapshots()
	if rerr != nil {
		return nil, rerr
	}
	p, rerr := snapshotParams(params, false)
	if rerr != nil {
		return nil, rerr
	}
	if err := sm.SnapshotRemove(p.Name); err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return map[string]string{"status": "ok"}, nil
}

func toSnapshotInfo(i snapshot.Info) api.SnapshotInfo {
	out := api.SnapshotInfo{
		Name:           i.Name,
		VMID:           i.VMID,
		VMName:         i.VMName,
		Backend:        publicSnapshotBackend(i.Backend),
		Image:          i.Image,
		ImageDigest:    i.ImageDigest,
		Memory:         i.Memory,
		CPUs:           i.CPUs,
		Network:        i.Network.Name,
		Subnet:         i.Network.Subnet,
		Gateway:        i.Network.Gateway,
		IPAddress:      i.Network.IP,
		MAC:            i.Network.MAC,
		Aliases:        i.Network.Aliases,
		SizeBytes:      i.SizeBytes,
		ManifestSHA256: i.ManifestSHA256,
		Components:     len(i.Components),
	}
	if !i.CreatedAt.IsZero() {
		out.CreatedAt = i.CreatedAt.Format(time.RFC3339)
	}
	for _, p := range i.Ports {
		out.Ports = append(out.Ports, api.PortMapSpec{HostPort: p.HostPort, GuestPort: p.GuestPort, Protocol: p.Protocol, BindAddr: p.BindAddr})
	}
	return out
}

// publicSnapshotBackend names a snapshot's backend as users know it. Snapshot
// metadata keeps "firecracker-hvf", which every stored snapshot carries and
// restore checks; that backend is Spark.
func publicSnapshotBackend(backend string) string {
	if backend == "firecracker-hvf" {
		return hypervisorpkg.Name
	}
	return backend
}
