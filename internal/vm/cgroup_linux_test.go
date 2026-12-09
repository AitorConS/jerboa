//go:build linux

package vm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeCgroups is a cgroup v2 hierarchy in a plain directory. Its write keeps
// the kernel rules the daemon depends on: a pid is in exactly one
// cgroup.procs, a cgroup with processes cannot enable controllers for its
// children (EBUSY), a controller must be in cgroup.controllers to be enabled,
// a limit file exists only when its controller is enabled in the parent, and
// a cgroup with processes cannot be removed.
type fakeCgroups struct {
	mount string
	tree  *cgroupTree
	// failWrite, when set, fails a write to a file of that base name.
	failWrite map[string]error
	// killed lists the pids the tree killed; killErr makes killing fail.
	killed  []string
	killErr error
}

// newFakeCgroups creates the daemon's own cgroup own (e.g. /svc) offering
// controllers, holding pids, and points a cgroupTree at it.
func newFakeCgroups(t *testing.T, own, controllers string, pids ...string) *fakeCgroups {
	t.Helper()
	base := t.TempDir()
	f := &fakeCgroups{mount: filepath.Join(base, "cgroup"), failWrite: map[string]error{}}
	require.NoError(t, os.MkdirAll(f.mount, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(f.mount, "cgroup.controllers"), []byte("cpu memory io pids\n"), 0o644))
	dir := f.dir(own)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cgroup.controllers"), []byte(controllers+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(strings.Join(pids, "\n")), 0o644))
	self := filepath.Join(base, "self-cgroup")
	require.NoError(t, os.WriteFile(self, []byte("0::"+own+"\n"), 0o644))
	f.tree = newCgroupTree(f.mount, self)
	f.tree.write = f.write
	f.tree.rmdir = f.rmdir
	f.tree.kill = f.kill
	return f
}

// kill ends the processes of dir as cgroup.kill would: they leave it.
func (f *fakeCgroups) kill(dir string, pids []string) error {
	if f.killErr != nil {
		return f.killErr
	}
	f.killed = append(f.killed, pids...)
	return os.WriteFile(filepath.Join(dir, "cgroup.procs"), nil, 0o644)
}

func (f *fakeCgroups) dir(rel string) string { return filepath.Join(f.mount, filepath.FromSlash(rel)) }

func (f *fakeCgroups) read(t *testing.T, rel, file string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir(rel), file))
	require.NoError(t, err)
	return strings.TrimSpace(string(data))
}

func (f *fakeCgroups) procs(dir string) []string {
	data, _ := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	return strings.Fields(string(data))
}

func (f *fakeCgroups) write(name string, data []byte) error {
	dir, base := filepath.Dir(name), filepath.Base(name)
	if err := f.failWrite[base]; err != nil {
		return err
	}
	if _, err := os.Stat(dir); err != nil {
		return err
	}
	parentEnabled := func(c string) bool {
		b, _ := os.ReadFile(filepath.Join(filepath.Dir(dir), "cgroup.subtree_control"))
		return slices.Contains(strings.Fields(string(b)), c)
	}
	switch base {
	case "cgroup.procs":
		pid := strings.TrimSpace(string(data))
		err := filepath.WalkDir(f.mount, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.Name() != "cgroup.procs" {
				return err
			}
			kept := slices.DeleteFunc(f.procs(filepath.Dir(p)), func(s string) bool { return s == pid })
			return os.WriteFile(p, []byte(strings.Join(kept, "\n")), 0o644)
		})
		if err != nil {
			return err
		}
		return os.WriteFile(name, []byte(strings.Join(append(f.procs(dir), pid), "\n")), 0o644)
	case "cgroup.subtree_control":
		if len(f.procs(dir)) > 0 {
			return syscall.EBUSY
		}
		have, _ := os.ReadFile(filepath.Join(dir, "cgroup.controllers"))
		enabled := strings.Fields(readOr(name))
		for _, w := range strings.Fields(string(data)) {
			c := strings.TrimPrefix(w, "+")
			if !slices.Contains(strings.Fields(string(have)), c) {
				return syscall.ENOENT
			}
			if !slices.Contains(enabled, c) {
				enabled = append(enabled, c)
			}
		}
		return os.WriteFile(name, []byte(strings.Join(enabled, " ")), 0o644)
	case "cpu.weight":
		if !parentEnabled("cpu") {
			return syscall.ENOENT
		}
	case "memory.max":
		if !parentEnabled("memory") {
			return syscall.ENOENT
		}
	}
	return os.WriteFile(name, data, 0o644)
}

// apply creates the cgroup of VM id and starts pid in it, as the kernel does
// for a process cloned into the cgroup.
func (f *fakeCgroups) apply(id string, pid int, limits CgroupLimit) (*CgroupManager, error) {
	m, err := f.tree.create(id, limits)
	if err != nil {
		return nil, err
	}
	return m, f.write(filepath.Join(m.path, "cgroup.procs"), []byte(strconv.Itoa(pid)))
}

// limit has mgr create VM cgroups in f, and starts each VMM in its cgroup.
func (f *fakeCgroups) limit(mgr *FirecrackerManager) {
	mgr.prepareLimits = func(v *VM, _ *exec.Cmd) (func(), error) { return prepareLimitsIn(f.tree, v, nil) }
	mgr.applyLimits = func(v *VM, pid int) error {
		if v.cgroupMgr != nil {
			if err := f.write(filepath.Join(v.cgroupMgr.path, "cgroup.procs"), []byte(strconv.Itoa(pid))); err != nil {
				return err
			}
		}
		return defaultApplyLimits(v, pid)
	}
}

func readOr(name string) string {
	b, _ := os.ReadFile(name)
	return string(b)
}

func (f *fakeCgroups) rmdir(dir string) error {
	if _, err := os.Stat(dir); err != nil {
		return err
	}
	if len(f.procs(dir)) > 0 {
		return syscall.EBUSY
	}
	return os.RemoveAll(dir)
}

// A daemon in the top-level cgroup has nothing delegated to it: limits are
// refused, and nothing is moved or removed, rather than every process on the
// host being moved into /daemon.
func TestCgroup_TopLevelCgroupIsNeverUsed(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	require.NoError(t, os.WriteFile(filepath.Join(f.mount, "cgroup.procs"), []byte("1\n2\n3"), 0o644))
	require.NoError(t, os.Mkdir(f.dir("/vm-other"), 0o755))
	require.NoError(t, os.WriteFile(f.tree.selfCgroup, []byte("0::/\n"), 0o644))

	_, err := f.tree.prepare([]string{"cpu"})
	require.ErrorContains(t, err, "top-level cgroup")
	f.tree.restore(map[string]*VM{})

	require.Equal(t, []string{"1", "2", "3"}, f.procs(f.mount))
	require.NoDirExists(t, f.dir("/daemon"))
	require.DirExists(t, f.dir("/vm-other"))
}

func TestParseProcSelfCgroup(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"unified", "0::/system.slice/jerboad.service\n", "/system.slice/jerboad.service"},
		{"hybrid", "12:cpu,cpuacct:/x\n1:name=systemd:/user.slice\n0::/user.slice/user-1000.slice/session-3.scope\n", "/user.slice/user-1000.slice/session-3.scope"},
		{"root", "0::/\n", "/"},
		{"unclean", "0::/a/../b/\n", "/b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseProcSelfCgroup([]byte(c.in))
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
	for _, in := range []string{"", "4:memory:/x\n", "0::relative\n", "0::/a\x00b\n"} {
		_, err := parseProcSelfCgroup([]byte(in))
		require.Error(t, err, "input %q", in)
	}
}

func FuzzParseProcSelfCgroup(f *testing.F) {
	f.Add([]byte("0::/system.slice/jerboad.service\n"))
	f.Add([]byte("1:name=systemd:/\n0::/\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := parseProcSelfCgroup(data)
		if err != nil {
			return
		}
		if !strings.HasPrefix(p, "/") || slices.Contains(strings.Split(p, "/"), "..") {
			t.Fatalf("path %q escapes the cgroup mount", p)
		}
		dir, err := vmCgroupDir(filepath.Join("/sys/fs/cgroup", p), "abc")
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(dir, "/sys/fs/cgroup/"), dir)
	})
}

func TestCgroupApply_MovesDaemonIntoLeafAndSetsLimits(t *testing.T) {
	f := newFakeCgroups(t, "/system.slice/jerboad.service", "cpu memory pids", "100", "101")
	m, err := f.apply("abc", 4242, CgroupLimit{CPUShares: 512, MemoryMax: 64 << 20})
	require.NoError(t, err)

	svc := "/system.slice/jerboad.service"
	require.Empty(t, f.read(t, svc, "cgroup.procs"), "the delegated root must hold no processes")
	require.Equal(t, []string{"100", "101"}, strings.Fields(f.read(t, svc+"/daemon", "cgroup.procs")))
	require.Equal(t, "cpu memory", f.read(t, svc, "cgroup.subtree_control"))
	require.Equal(t, "512", f.read(t, svc+"/vm-abc", "cpu.weight"))
	require.Equal(t, "67108864", f.read(t, svc+"/vm-abc", "memory.max"))
	require.Equal(t, "4242", f.read(t, svc+"/vm-abc", "cgroup.procs"))
	require.Equal(t, f.dir(svc+"/vm-abc"), m.path)

	// A second VM reuses the leaf and enables only what it needs.
	_, err = f.apply("def", 4343, CgroupLimit{CPUShares: 100})
	require.NoError(t, err)
	require.Equal(t, "100", f.read(t, svc+"/vm-def", "cpu.weight"))
	require.NoFileExists(t, filepath.Join(f.dir(svc+"/vm-def"), "memory.max"))
}

func TestCgroupApply_CPUOnlyNeedsOnlyCPU(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu", "100")
	_, err := f.apply("abc", 7, CgroupLimit{CPUShares: 100})
	require.NoError(t, err)
	require.Equal(t, "cpu", f.read(t, "/svc", "cgroup.subtree_control"))
}

func TestCgroupApply_RestartInsideLeafUsesParent(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory")
	require.NoError(t, os.MkdirAll(f.dir("/svc/daemon"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(f.dir("/svc/daemon"), "cgroup.procs"), []byte("300"), 0o644))
	require.NoError(t, os.WriteFile(f.tree.selfCgroup, []byte("0::/svc/daemon\n"), 0o644))
	_, err := f.apply("abc", 9, CgroupLimit{MemoryMax: 1 << 20})
	require.NoError(t, err)
	require.DirExists(t, f.dir("/svc/vm-abc"))
	require.NoDirExists(t, f.dir("/svc/daemon/daemon"))
	require.Equal(t, "300", f.read(t, "/svc/daemon", "cgroup.procs"))
}

func TestCgroupApply_ControllersNotDelegated(t *testing.T) {
	f := newFakeCgroups(t, "/user.slice/user-1000.slice/session-3.scope", "pids", "100")
	_, err := f.apply("abc", 9, CgroupLimit{CPUShares: 100, MemoryMax: 1 << 20})
	var nd *cgroupNotDelegatedError
	require.ErrorAs(t, err, &nd)
	msg := err.Error()
	require.Contains(t, msg, "cgroup v2 controllers cpu,memory are not delegated")
	require.Contains(t, msg, "session-3.scope")
	require.Contains(t, msg, "Delegate=")
	// Nothing was changed: the daemon stays where it was.
	require.Equal(t, "100", f.read(t, "/user.slice/user-1000.slice/session-3.scope", "cgroup.procs"))
	require.NoDirExists(t, f.dir("/user.slice/user-1000.slice/session-3.scope/daemon"))
}

func TestCgroupApply_PermissionDeniedIsNotDelegated(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	f.failWrite["cgroup.procs"] = os.ErrPermission
	_, err := f.apply("abc", 9, CgroupLimit{CPUShares: 100})
	var nd *cgroupNotDelegatedError
	require.ErrorAs(t, err, &nd)
	require.ErrorIs(t, err, os.ErrPermission)

	// Once delegation is fixed, the next start succeeds: the failure is not cached.
	delete(f.failWrite, "cgroup.procs")
	_, err = f.apply("abc", 9, CgroupLimit{CPUShares: 100})
	require.NoError(t, err)
}

func TestCgroupApply_RootOwnedCgroupIsNotDelegated(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	require.NoError(t, os.Chmod(f.dir("/svc"), 0o555))
	t.Cleanup(func() { _ = os.Chmod(f.dir("/svc"), 0o755) })
	_, err := f.apply("abc", 9, CgroupLimit{CPUShares: 100})
	var nd *cgroupNotDelegatedError
	require.ErrorAs(t, err, &nd)
}

func TestCgroupApply_FailedLimitRemovesVMCgroup(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	f.failWrite["memory.max"] = syscall.EINVAL
	_, err := f.apply("abc", 9, CgroupLimit{CPUShares: 100, MemoryMax: 1})
	require.ErrorIs(t, err, syscall.EINVAL)
	require.NoDirExists(t, f.dir("/svc/vm-abc"))
}

func TestCgroupApply_RejectsIDOutsideRoot(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	_, err := f.apply("../escape", 9, CgroupLimit{CPUShares: 100})
	require.Error(t, err)
	require.NoDirExists(t, f.dir("/escape"))
}

// Spark's --vmm-child and usernet can outlive a supervisor that crashed:
// they are killed with the cgroup, never moved out of their limits.
func TestCgroupRemove_KillsStragglersAndRemoves(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	m, err := f.apply("abc", 4242, CgroupLimit{CPUShares: 100, MemoryMax: 64 << 20})
	require.NoError(t, err)
	require.NoError(t, f.write(filepath.Join(m.path, "cgroup.procs"), []byte("4343")))
	require.NoError(t, m.Remove())
	require.NoDirExists(t, f.dir("/svc/vm-abc"))
	require.ElementsMatch(t, []string{"4242", "4343"}, f.killed)
	daemon := strings.Fields(f.read(t, "/svc/daemon", "cgroup.procs"))
	require.NotContains(t, daemon, "4242")
	require.NotContains(t, daemon, "4343")
	require.NoError(t, m.Remove(), "removing twice is not an error")
}

// Only a straggler that cannot be killed is moved out, so the cgroup can go.
func TestCgroupRemove_MovesStragglersItCannotKill(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	m, err := f.apply("abc", 4242, CgroupLimit{CPUShares: 100})
	require.NoError(t, err)
	f.killErr = syscall.EPERM
	require.NoError(t, m.Remove())
	require.NoDirExists(t, f.dir("/svc/vm-abc"))
	require.Contains(t, strings.Fields(f.read(t, "/svc/daemon", "cgroup.procs")), "4242")
}

func TestCgroupRestore_ReattachesRunningAndRemovesStale(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	_, err := f.apply("live", 1, CgroupLimit{CPUShares: 100})
	require.NoError(t, err)
	stale, err := f.apply("gone", 2, CgroupLimit{CPUShares: 100})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stale.path, "cgroup.procs"), nil, 0o644))
	require.NoError(t, os.Mkdir(f.dir("/svc/unrelated"), 0o755))

	// A new daemon starts in the leaf.
	require.NoError(t, os.WriteFile(f.tree.selfCgroup, []byte("0::/svc/daemon\n"), 0o644))
	tree := newCgroupTree(f.mount, f.tree.selfCgroup)
	tree.write, tree.rmdir, tree.kill = f.write, f.rmdir, f.kill
	v := &VM{ID: "live", State: StateRunning}
	tree.restore(map[string]*VM{"live": v})

	require.NoDirExists(t, f.dir("/svc/vm-gone"))
	require.DirExists(t, f.dir("/svc/unrelated"))
	require.DirExists(t, f.dir("/svc/vm-live"))
	require.NotNil(t, v.cgroupMgr)

	// The adopted VM stops: its cgroup goes with it.
	releaseLimits(v)
	require.NoDirExists(t, f.dir("/svc/vm-live"))
	require.Nil(t, v.cgroupMgr)
}

// By the time limits are restored the store has re-adopted every VM whose
// VMM survived (one saved while starting included) as running. A VM that is
// not running has no VMM to adopt: what is left in its cgroup (a
// --vmm-child or usernet that outlived its supervisor) is killed and the
// cgroup removed, since nothing would stop it otherwise. A live cgroup no VM
// claims is left where it is.
func TestCgroupRestore_KillsWhatOutlivedAVMThatIsNotRunning(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	_, err := f.apply("adopted", 6, CgroupLimit{CPUShares: 100, MemoryMax: 64 << 20})
	require.NoError(t, err)
	_, err = f.apply("stopped", 7, CgroupLimit{CPUShares: 100})
	require.NoError(t, err)
	_, err = f.apply("orphan", 8, CgroupLimit{CPUShares: 100})
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(f.tree.selfCgroup, []byte("0::/svc/daemon\n"), 0o644))
	tree := newCgroupTree(f.mount, f.tree.selfCgroup)
	tree.write, tree.rmdir, tree.kill = f.write, f.rmdir, f.kill
	adopted := &VM{ID: "adopted", State: StateRunning}
	stopped := &VM{ID: "stopped", State: StateStopped}
	tree.restore(map[string]*VM{"adopted": adopted, "stopped": stopped})

	require.Equal(t, "6", f.read(t, "/svc/vm-adopted", "cgroup.procs"))
	require.Equal(t, "67108864", f.read(t, "/svc/vm-adopted", "memory.max"))
	require.NotNil(t, adopted.cgroupMgr, "the cgroup goes when the VM stops")

	require.NoDirExists(t, f.dir("/svc/vm-stopped"))
	require.Nil(t, stopped.cgroupMgr)
	require.Equal(t, []string{"7"}, f.killed)

	require.Equal(t, "8", f.read(t, "/svc/vm-orphan", "cgroup.procs"))
	daemon := strings.Fields(f.read(t, "/svc/daemon", "cgroup.procs"))
	for _, pid := range []string{"6", "7", "8"} {
		require.NotContains(t, daemon, pid)
	}
}

func TestCgroupApplyLimits_StopRemovesCgroup(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	mgr := fakeManager(t, true)
	f.limit(mgr)
	cfg := faultCfg(t)
	cfg.CPUShares = 300
	cfg.MemoryMax = 32 << 20
	v, err := mgr.Create(context.Background(), cfg)
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	vmDir := "/svc/vm-" + v.ID
	require.Equal(t, "300", f.read(t, vmDir, "cpu.weight"))
	require.Equal(t, "33554432", f.read(t, vmDir, "memory.max"))
	require.Equal(t, strconv.Itoa(v.pid), f.read(t, vmDir, "cgroup.procs"))

	require.NoError(t, mgr.Stop(context.Background(), v.ID))
	select {
	case <-v.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("VM did not stop")
	}
	require.NoDirExists(t, f.dir(vmDir))
}

func TestCgroupApplyLimits_NotDelegatedFailsStart(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "pids", "100")
	mgr := fakeManager(t, true)
	f.limit(mgr)
	cfg := faultCfg(t)
	cfg.MemoryMax = 32 << 20
	v, err := mgr.Create(context.Background(), cfg)
	require.NoError(t, err)
	err = mgr.Start(context.Background(), v.ID)
	var nd *cgroupNotDelegatedError
	require.ErrorAs(t, err, &nd)
	require.Equal(t, StateStopped, v.GetState())
}

func TestCgroupApplyLimits_VMMOutsideItsCgroupFailsStart(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	mgr := fakeManager(t, true)
	f.limit(mgr)
	// The VMM was not started in its cgroup (clone3 did not place it).
	mgr.applyLimits = defaultApplyLimits
	cfg := faultCfg(t)
	cfg.CPUShares = 100
	v, err := mgr.Create(context.Background(), cfg)
	require.NoError(t, err)
	err = mgr.Start(context.Background(), v.ID)
	require.ErrorContains(t, err, "is not in")
	require.Equal(t, StateStopped, v.GetState())
	require.NoDirExists(t, f.dir("/svc/vm-"+v.ID), "the aborted start removes the VM cgroup")
}

func TestCgroupPrepareLimits_StartsCommandInCgroup(t *testing.T) {
	f := newFakeCgroups(t, "/svc", "cpu memory", "100")
	v := &VM{ID: "abc", Cfg: Config{CPUShares: 100}}
	cmd := exec.Command("true")
	done, err := prepareLimitsIn(f.tree, v, cmd)
	require.NoError(t, err)
	defer done()
	require.NotNil(t, cmd.SysProcAttr)
	require.True(t, cmd.SysProcAttr.UseCgroupFD)
	dir, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", cmd.SysProcAttr.CgroupFD))
	require.NoError(t, err)
	require.Equal(t, f.dir("/svc/vm-abc"), dir)
	require.Equal(t, f.dir("/svc/vm-abc"), v.cgroupMgr.path)
}
