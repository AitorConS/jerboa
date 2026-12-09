//go:build linux || (darwin && arm64)

package apiserver

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/netconst"
	"github.com/AitorConS/jerboa/internal/vm"
)

// On Linux a VM reaches its published ports through a network. A run
// that publishes ports without naming one joins the default network, which
// the daemon creates on first use; a run that publishes nothing stays
// without a network. These tests run the Linux behavior on every host.

func joinDefaultNetwork(t *testing.T, on bool) {
	t.Helper()
	prev := portsJoinDefaultNetwork
	portsJoinDefaultNetwork = on
	t.Cleanup(func() { portsJoinDefaultNetwork = prev })
}

func publish(host, guest uint16) []api.PortMapSpec {
	return []api.PortMapSpec{{HostPort: host, GuestPort: guest, Protocol: "tcp"}}
}

func (e *faultEnv) vmByID(id string) *vm.VM {
	e.t.Helper()
	v, err := e.mgr.Get(id)
	require.NoError(e.t, err)
	return v
}

// defaultLeases returns the addresses the default network has leased to VMs.
func (e *faultEnv) defaultLeases() []string {
	e.t.Helper()
	n, err := e.nets.Get(netconst.DefaultNetwork)
	require.NoError(e.t, err)
	out := []string{}
	for _, ip := range leasesOf(e.t, e.netRoot, netconst.DefaultNetwork) {
		if ip != n.Gateway {
			out = append(out, ip)
		}
	}
	return out
}

func (e *faultEnv) defaultVMAddrs() []string {
	out := []string{}
	for _, v := range e.mgr.List() {
		if v.Cfg.NetworkName == netconst.DefaultNetwork {
			out = append(out, v.Cfg.IPAddress)
		}
	}
	sort.Strings(out)
	return out
}

func (e *faultEnv) hasDefaultNetwork() bool {
	_, err := e.nets.Get(netconst.DefaultNetwork)
	return err == nil
}

func TestDefaultNetwork_PortsWithoutNetworkJoinIt(t *testing.T) {
	joinDefaultNetwork(t, true)
	e := newFaultEnv(t)
	require.False(t, e.hasDefaultNetwork())

	first, rpcErr := e.run(api.RunParams{Name: "web", PortMaps: publish(8080, 80)})
	require.Nil(t, rpcErr)
	n, err := e.nets.Get(netconst.DefaultNetwork)
	require.NoError(t, err, "the first run that publishes ports creates the default network")
	_, subnet, err := net.ParseCIDR(n.Subnet)
	require.NoError(t, err)

	v := e.vmByID(first.ID)
	assert.Equal(t, netconst.DefaultNetwork, v.Cfg.NetworkName)
	assert.True(t, subnet.Contains(net.ParseIP(v.Cfg.IPAddress)), "%s is outside %s", v.Cfg.IPAddress, n.Subnet)
	assert.Equal(t, n.Gateway, v.Cfg.GatewayIP)
	assert.Equal(t, n.Bridge, v.Cfg.BridgeName)
	require.Len(t, v.Cfg.PortMaps, 1)
	assert.EqualValues(t, 8080, v.Cfg.PortMaps[0].HostPort)

	// Its subnet is not one another network holds.
	_, appNet, err := net.ParseCIDR(faultSubnet)
	require.NoError(t, err)
	assert.False(t, appNet.Contains(subnet.IP) || subnet.Contains(appNet.IP), "default network %s overlaps %s", n.Subnet, faultSubnet)

	second, rpcErr := e.run(api.RunParams{Name: "api", PortMaps: publish(8081, 80)})
	require.Nil(t, rpcErr)
	again, err := e.nets.Get(netconst.DefaultNetwork)
	require.NoError(t, err)
	assert.Equal(t, n.Subnet, again.Subnet, "later runs reuse the network")
	assert.NotEqual(t, v.Cfg.IPAddress, e.vmByID(second.ID).Cfg.IPAddress)
	assert.Equal(t, e.defaultVMAddrs(), e.defaultLeases())

	// It is an ordinary network: listed like the others.
	res, rpcErr := e.call("Network.List", nil)
	require.Nil(t, rpcErr)
	var names []string
	for _, info := range res.([]api.NetworkInfo) {
		names = append(names, info.Name)
	}
	assert.ElementsMatch(t, []string{faultNet, netconst.DefaultNetwork}, names)
}

func TestDefaultNetwork_VMsWithoutPortsStayOffNetworks(t *testing.T) {
	joinDefaultNetwork(t, true)
	e := newFaultEnv(t)
	info, rpcErr := e.run(api.RunParams{Name: "batch"})
	require.Nil(t, rpcErr)
	v := e.vmByID(info.ID)
	assert.Empty(t, v.Cfg.NetworkName)
	assert.Empty(t, v.Cfg.IPAddress)
	assert.False(t, e.hasDefaultNetwork(), "a run that publishes nothing creates no network")
}

func TestDefaultNetwork_NamedNetworkWins(t *testing.T) {
	joinDefaultNetwork(t, true)
	e := newFaultEnv(t)
	info, rpcErr := e.run(api.RunParams{Name: "web", NetworkName: faultNet, PortMaps: publish(8080, 80)})
	require.Nil(t, rpcErr)
	assert.Equal(t, faultNet, e.vmByID(info.ID).Cfg.NetworkName)
	assert.False(t, e.hasDefaultNetwork())
}

func TestDefaultNetwork_NotUsedWhereVMsPublishWithoutOne(t *testing.T) {
	joinDefaultNetwork(t, false) // macOS
	e := newFaultEnv(t)
	info, rpcErr := e.run(api.RunParams{Name: "web", PortMaps: publish(8080, 80)})
	require.Nil(t, rpcErr)
	v := e.vmByID(info.ID)
	assert.Empty(t, v.Cfg.NetworkName)
	assert.Len(t, v.Cfg.PortMaps, 1)
	assert.False(t, e.hasDefaultNetwork())
}

func storeImageWithPorts(t *testing.T, e *faultEnv, name string, ports []string) {
	t.Helper()
	src := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(src, []byte(name), 0o644))
	m := image.Manifest{
		SchemaVersion: image.SchemaKernel, Kernel: image.KernelJerboa, Name: name, Tag: "v1", Created: time.Now().UTC(), Architecture: runtime.GOARCH,
		Config: image.Config{Memory: "256M", CPUs: 1, Ports: ports}, DiskSize: int64(len(name)),
	}
	require.NoError(t, e.imgs.Put(name, "v1", m, src))
}

func TestDefaultNetwork_BakedPortsJoinIt(t *testing.T) {
	joinDefaultNetwork(t, true)
	e := newFaultEnv(t)
	storeImageWithPorts(t, e, "nginx", []string{"0.0.0.0:8080:80"})

	info, rpcErr := e.run(api.RunParams{Name: "web", Image: "nginx:v1"})
	require.Nil(t, rpcErr)
	v := e.vmByID(info.ID)
	assert.Equal(t, netconst.DefaultNetwork, v.Cfg.NetworkName, "baked ports publish without --network")
	require.Len(t, v.Cfg.PortMaps, 1)
	assert.EqualValues(t, 8080, v.Cfg.PortMaps[0].HostPort)
	assert.Equal(t, "127.0.0.1", v.Cfg.PortMaps[0].BindAddr, "an image still cannot choose where its ports publish")

	// Explicit ports replace the baked ones.
	info, rpcErr = e.run(api.RunParams{Name: "web2", Image: "nginx:v1", PortMaps: publish(9090, 80)})
	require.Nil(t, rpcErr)
	v = e.vmByID(info.ID)
	require.Len(t, v.Cfg.PortMaps, 1)
	assert.EqualValues(t, 9090, v.Cfg.PortMaps[0].HostPort)

	// An image without ports runs without a network.
	storeImageWithPorts(t, e, "job", nil)
	info, rpcErr = e.run(api.RunParams{Name: "job", Image: "job:v1"})
	require.Nil(t, rpcErr)
	assert.Empty(t, e.vmByID(info.ID).Cfg.NetworkName)
}

func TestConcurrentFault_RunsCreateOneDefaultNetwork(t *testing.T) {
	joinDefaultNetwork(t, true)
	e := newFaultEnv(t)
	const runs = 16
	errs := together(runs, func(i int) *api.RPCError {
		_, rpcErr := e.s.handleRun(context.Background(), rawParams(t, api.RunParams{
			Name: fmt.Sprintf("vm%d", i), ImagePath: "/images/app.img", PortMaps: publish(uint16(9000+i), 80),
		}))
		return rpcErr
	})
	for _, err := range errs {
		require.Nil(t, err)
	}
	// Network.Create racing the runs for the same name loses cleanly.
	_, rpcErr := e.call("Network.Create", api.NetworkCreateParams{Name: netconst.DefaultNetwork})
	requireRPCError(t, rpcErr, -32000, "already exists")

	addrs := e.defaultVMAddrs()
	require.Len(t, addrs, runs)
	for i := 1; i < len(addrs); i++ {
		require.NotEqual(t, addrs[i-1], addrs[i], "two VMs share an address")
	}
	assert.Equal(t, addrs, e.defaultLeases())
	e.requireNoLeak()
}

func TestFaults_DefaultNetworkStartFailureNamesItAndLeavesNothing(t *testing.T) {
	joinDefaultNetwork(t, true)
	e := newFaultEnv(t)
	e.failStart()
	_, rpcErr := e.run(api.RunParams{Name: "web", PortMaps: publish(8080, 80)})
	requireRPCError(t, rpcErr, -32000, errInjected.Error())
	assert.Contains(t, rpcErr.Message, `joined the "default" network`, "the user named no network, so the error says which one")
	require.Empty(t, e.mgr.List())
	assert.False(t, e.hasDefaultNetwork(), "a failed run removes the network it created")

	// Once a VM uses it, a later failed run frees its address and keeps it.
	e.mgr.StartFn = nil
	_, rpcErr = e.run(api.RunParams{Name: "web", PortMaps: publish(8080, 80)})
	require.Nil(t, rpcErr)
	e.failStart()
	_, rpcErr = e.run(api.RunParams{Name: "api", PortMaps: publish(8081, 80)})
	requireRPCError(t, rpcErr, -32000, errInjected.Error())
	require.True(t, e.hasDefaultNetwork(), "a network a VM uses is never removed")
	assert.Equal(t, e.defaultVMAddrs(), e.defaultLeases(), "the failed VM's address stays leased")

	// A start failure on a network the user named is not annotated.
	_, rpcErr = e.run(api.RunParams{Name: "other", NetworkName: faultNet, PortMaps: publish(8082, 80)})
	requireRPCError(t, rpcErr, -32000, errInjected.Error())
	assert.NotContains(t, rpcErr.Message, "default")
}

func TestFaults_RunRefusedLaterLeavesNoDefaultNetwork(t *testing.T) {
	joinDefaultNetwork(t, true)
	e := newFaultEnv(t)
	_, rpcErr := e.run(api.RunParams{Name: "web"})
	require.Nil(t, rpcErr)
	// The name is taken: the run is refused after the network was ensured.
	_, rpcErr = e.run(api.RunParams{Name: "web", PortMaps: publish(8080, 80)})
	requireRPCError(t, rpcErr, -32000, "already in use")
	assert.False(t, e.hasDefaultNetwork())

	// A default network that existed before the failed run stays.
	_, err := e.nets.Create(netconst.DefaultNetwork, "10.120.0.0/24", "bridge")
	require.NoError(t, err)
	_, rpcErr = e.run(api.RunParams{Name: "web", PortMaps: publish(8080, 80)})
	requireRPCError(t, rpcErr, -32000, "already in use")
	assert.True(t, e.hasDefaultNetwork(), "only the network this run created is removed")
}

func TestDefaultNetwork_NamedExplicitlyIsCreatedOnFirstUse(t *testing.T) {
	for _, joins := range []bool{true, false} {
		t.Run(fmt.Sprintf("implicit-join=%v", joins), func(t *testing.T) {
			joinDefaultNetwork(t, joins)
			e := newFaultEnv(t)
			info, rpcErr := e.run(api.RunParams{Name: "web", NetworkName: netconst.DefaultNetwork})
			require.Nil(t, rpcErr)
			v := e.vmByID(info.ID)
			assert.Equal(t, netconst.DefaultNetwork, v.Cfg.NetworkName)
			assert.NotEmpty(t, v.Cfg.IPAddress)
			assert.True(t, e.hasDefaultNetwork())
		})
	}
}

func TestNoNetwork_BakedPortsAreNotPublished(t *testing.T) {
	joinDefaultNetwork(t, true)
	e := newFaultEnv(t)
	storeImageWithPorts(t, e, "nginx", []string{"8080:80", "8443:443"})

	info, rpcErr := e.run(api.RunParams{Name: "web", Image: "nginx:v1", NetworkName: netconst.NoNetwork})
	require.Nil(t, rpcErr)
	v := e.vmByID(info.ID)
	assert.Empty(t, v.Cfg.NetworkName, "none is no network, not a network called none")
	assert.Empty(t, v.Cfg.IPAddress)
	assert.Empty(t, v.Cfg.PortMaps)
	require.Len(t, info.Notices, 1)
	assert.Contains(t, info.Notices[0], "8080:80, 8443:443")
	assert.Contains(t, info.Notices[0], "--network none")
	assert.False(t, e.hasDefaultNetwork())

	// No baked ports, no notice.
	info, rpcErr = e.run(api.RunParams{Name: "plain", NetworkName: netconst.NoNetwork})
	require.Nil(t, rpcErr)
	assert.Empty(t, info.Notices)
}

func TestNoNetwork_RefusesWhatNeedsANetwork(t *testing.T) {
	joinDefaultNetwork(t, true)
	e := newFaultEnv(t)
	_, rpcErr := e.run(api.RunParams{Name: "a", NetworkName: netconst.NoNetwork, PortMaps: publish(8080, 80)})
	requireRPCError(t, rpcErr, -32602, "publishes no ports")
	_, rpcErr = e.run(api.RunParams{Name: "b", NetworkName: netconst.NoNetwork, IPAddress: "10.100.0.9"})
	requireRPCError(t, rpcErr, -32602, "drop --ip")
	assert.Empty(t, e.mgr.List())
	assert.False(t, e.hasDefaultNetwork())

	joinDefaultNetwork(t, false) // macOS: every VM has a network of its own
	_, rpcErr = e.run(api.RunParams{Name: "c", NetworkName: netconst.NoNetwork})
	requireRPCError(t, rpcErr, -32602, "not supported on macOS")
	assert.Empty(t, e.mgr.List())
}

func TestDefaultNetwork_MalformedBakedPortsAreLoggedAndSkipped(t *testing.T) {
	joinDefaultNetwork(t, true)
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	e := newFaultEnv(t)
	storeImageWithPorts(t, e, "mixed", []string{"8080:80", "http:web"})
	info, rpcErr := e.run(api.RunParams{Name: "web", Image: "mixed:v1"})
	require.Nil(t, rpcErr)
	v := e.vmByID(info.ID)
	require.Len(t, v.Cfg.PortMaps, 1, "the valid entry still publishes")
	assert.EqualValues(t, 8080, v.Cfg.PortMaps[0].HostPort)
	assert.Contains(t, logs.String(), "image port ignored")
	assert.Contains(t, logs.String(), "mixed:v1")
	assert.Contains(t, logs.String(), "http:web")
}

func TestFaults_UnreadableDefaultNetworkIsReportedWithTheWayOut(t *testing.T) {
	joinDefaultNetwork(t, true)
	e := newFaultEnv(t)
	_, rpcErr := e.run(api.RunParams{Name: "web", PortMaps: publish(8080, 80)})
	require.Nil(t, rpcErr)
	meta := filepath.Join(e.netRoot, netconst.DefaultNetwork, "meta.json")
	require.NoError(t, os.WriteFile(meta, []byte("{garbage"), 0o600))

	_, rpcErr = e.run(api.RunParams{Name: "api", PortMaps: publish(8081, 80)})
	requireRPCError(t, rpcErr, -32000, "jerboa network rm default")
	assert.Contains(t, rpcErr.Message, "--network")
	assert.Len(t, e.mgr.List(), 1, "no VM is registered for the refused run")
	got, err := os.ReadFile(meta)
	require.NoError(t, err)
	assert.Equal(t, "{garbage", string(got), "the daemon does not overwrite a network it cannot read")
}

func TestDefaultNetwork_NoNetworkStore(t *testing.T) {
	joinDefaultNetwork(t, true)
	e := newFaultEnv(t)
	e.s.netStore = nil
	_, rpcErr := e.run(api.RunParams{Name: "web", PortMaps: publish(8080, 80)})
	requireRPCError(t, rpcErr, -32000, "needs a network")
	assert.Empty(t, e.mgr.List())
}
