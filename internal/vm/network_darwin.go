package vm

import (
	"context"
)

// initGuestEgress installs the default egress policy of QEMU guests: they reach
// public addresses, but not the host's loopback (through their gateway) nor
// private, shared or link-local addresses, unless WithGuestHostAccess is set.
// Traffic inside a network and published ports are not affected.
func (m *QEMUManager) initGuestEgress() {
	if m.guestHostAccess {
		return
	}
	m.nativeEgress = func(_, address string, _ uint16, _ bool) bool {
		return publicEgressAddress(address)
	}
}

func (m *QEMUManager) prepareHostVM(v *VM) (func(), error) {
	if v.Cfg.EmulateX86 {
		v.AddWarning("x86 guest uses explicit TCG CPU emulation; ARM64 guests use native HVF")
	}
	return m.nativeNetworkHost.prepareHostVM(v)
}

// QEMU reconnects its private stream after daemon replacement. Rebuild the
// switch, port bindings, probes and collectors for every adopted process.
func (m *QEMUManager) RestoreHostRuntime(ctx context.Context) error {
	for _, v := range m.List() {
		if v.GetState() != StateRunning {
			continue
		}
		if _, err := m.prepareHostVM(v); err != nil {
			return err
		}
		if v.Cfg.CPUShares > 0 || v.Cfg.MemoryMax > 0 {
			if err := m.applyLimits(v, v.pid); err != nil {
				return err
			}
		}
		m.hchecker.Start(ctx, v)
		pid := v.pid
		v.SetStatsProvider(newStatsCollector(pid, v).Collect)
	}
	go func() {
		<-ctx.Done()
		for _, v := range m.List() {
			v.mu.RLock()
			cleanup := v.hostCleanup
			v.mu.RUnlock()
			if cleanup != nil {
				cleanup()
			}
		}
	}()
	return nil
}
