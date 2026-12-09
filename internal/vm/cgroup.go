//go:build linux

package vm

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The daemon runs as an ordinary user, so it cannot create cgroups anywhere it
// likes. It uses the cgroup v2 subtree its service manager delegated to it:
// the cgroup it was started in (systemd's Delegate=). That cgroup becomes the
// root of a small tree:
//
//	<root>/daemon     the daemon itself and every helper it forks
//	<root>/vm-<id>    one per VM started with --cpu-shares or --memory-max
//
// cgroup v2 lets a cgroup either hold processes or enable controllers for its
// children, not both, so the daemon moves into the leaf before it enables cpu
// and memory in <root>/cgroup.subtree_control.
const (
	cgroupDaemonLeaf = "daemon"
	cgroupVMPrefix   = "vm-"
)

// cgroupMoveAttempts bounds how often the processes of the delegated root are
// moved into the daemon leaf: a fork racing the move can leave a new child in
// the root, which the next pass picks up.
const cgroupMoveAttempts = 10

// cgroupRmdirAttempts and cgroupRmdirBackoff bound the wait for the kernel to
// release a cgroup whose last process has just been reaped.
const (
	cgroupRmdirAttempts = 200
	cgroupRmdirBackoff  = 10 * time.Millisecond
)

type CgroupLimit struct {
	CPUShares uint64
	MemoryMax int64
}

// cgroupTree is the delegated subtree of the daemon. mount is the cgroup v2
// mount point and selfCgroup the file naming the daemon's own cgroup; tests
// point both at a temporary directory.
type cgroupTree struct {
	mount      string
	selfCgroup string
	// write and rmdir reach the kernel's cgroup files; a test replaces them
	// with a fake that keeps cgroup v2 semantics in a plain directory.
	write func(name string, data []byte) error
	rmdir func(string) error
	// kill ends every process of a VM cgroup; a test replaces it so no real
	// pid is signaled.
	kill func(dir string, pids []string) error

	mu sync.Mutex
	// leafReady is set once the daemon has moved into <root>/daemon.
	leafReady bool
}

func newCgroupTree(mount, selfCgroup string) *cgroupTree {
	return &cgroupTree{mount: mount, selfCgroup: selfCgroup, write: writeCgroupFile, rmdir: os.Remove, kill: killCgroup}
}

// killCgroup ends every process of the cgroup dir: cgroup.kill where the
// kernel has it (5.14+), else SIGKILL to each pid it listed.
func killCgroup(dir string, pids []string) error {
	if err := writeCgroupFile(filepath.Join(dir, "cgroup.kill"), []byte("1")); err == nil {
		return nil
	}
	var errs []error
	for _, p := range pids {
		pid, err := strconv.Atoi(p)
		if err != nil || pid <= 0 {
			errs = append(errs, fmt.Errorf("pid %q in %s: not a pid", p, dir))
			continue
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			errs = append(errs, fmt.Errorf("kill pid %d in %s: %w", pid, dir, err))
		}
	}
	return errors.Join(errs...)
}

// writeCgroupFile writes an existing cgroup interface file; unlike
// os.WriteFile it never creates one.
func writeCgroupFile(name string, data []byte) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return fmt.Errorf("write cgroup file: %w", err)
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("write cgroup file: %w", err)
	}
	return nil
}

var hostCgroups = newCgroupTree("/sys/fs/cgroup", "/proc/self/cgroup")

// cgroupNotDelegatedError is a failure an operator fixes by delegating the
// cgroup to the daemon, as opposed to a broken host.
type cgroupNotDelegatedError struct {
	root        string
	controllers []string
	cause       error
}

func (e *cgroupNotDelegatedError) Error() string {
	return fmt.Sprintf("cgroup v2 controllers %s are not delegated to jerboad's cgroup %s (%v): "+
		"run jerboad as a systemd service with Delegate=cpu memory (the unit scripts/install.sh writes has it), "+
		"or start it with systemd-run -p Delegate=yes",
		strings.Join(e.controllers, ","), e.root, e.cause)
}

func (e *cgroupNotDelegatedError) Unwrap() error { return e.cause }

// parseProcSelfCgroup returns the cgroup v2 path in the contents of
// /proc/<pid>/cgroup: the "0::<path>" line of the unified hierarchy.
func parseProcSelfCgroup(data []byte) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "0::")
		if !ok {
			continue
		}
		if !strings.HasPrefix(rest, "/") || strings.Contains(rest, "\x00") {
			return "", fmt.Errorf("unexpected cgroup v2 path %q", rest)
		}
		return path.Clean(rest), nil
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("read cgroup list: %w", err)
	}
	return "", errors.New("no cgroup v2 entry (0::) in /proc/self/cgroup; the host uses cgroup v1 only")
}

func (t *cgroupTree) available() bool {
	_, err := os.Stat(filepath.Join(t.mount, "cgroup.controllers"))
	return err == nil
}

// root returns the absolute directory of the delegated subtree. A daemon that
// was started from inside an earlier daemon's leaf (a restart within the same
// scope) uses that leaf's parent, so the tree does not nest on every restart.
func (t *cgroupTree) root() (string, error) {
	data, err := os.ReadFile(t.selfCgroup)
	if err != nil {
		return "", fmt.Errorf("read own cgroup: %w", err)
	}
	rel, err := parseProcSelfCgroup(data)
	if err != nil {
		return "", err
	}
	if path.Base(rel) == cgroupDaemonLeaf && rel != "/"+cgroupDaemonLeaf {
		rel = path.Dir(rel)
	}
	// The top-level cgroup is the whole host's, never one delegated to the
	// daemon: using it would move every process on the machine into
	// <root>/daemon.
	if rel == "/" {
		return "", errors.New("jerboad runs in the top-level cgroup, which is the whole host's: " +
			"run it as a systemd service with Delegate=cpu memory (the unit scripts/install.sh writes has it), " +
			"or start it with systemd-run -p Delegate=yes")
	}
	return filepath.Join(t.mount, filepath.FromSlash(rel)), nil
}

func notDelegated(root string, controllers []string, cause error) error {
	return &cgroupNotDelegatedError{root: root, controllers: controllers, cause: cause}
}

func isPermission(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// prepare makes <root> able to hold per-VM cgroups with the given controllers
// and returns it: it checks that the controllers reach <root>, moves every
// process of <root> into the daemon leaf and enables the controllers for the
// children of <root>.
func (t *cgroupTree) prepare(controllers []string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	root, err := t.root()
	if err != nil {
		return "", err
	}
	have, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	if err != nil {
		return "", notDelegated(root, controllers, err)
	}
	present := strings.Fields(string(have))
	var missing []string
	for _, c := range controllers {
		if !slices.Contains(present, c) {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return "", notDelegated(root, missing, fmt.Errorf("available: %q", strings.TrimSpace(string(have))))
	}
	if !t.leafReady {
		if err := t.moveIntoLeaf(root); err != nil {
			if isPermission(err) {
				return "", notDelegated(root, controllers, err)
			}
			return "", err
		}
		t.leafReady = true
		slog.Info("cgroup: daemon moved into its leaf", "cgroup", filepath.Join(root, cgroupDaemonLeaf))
	}
	enable := make([]string, len(controllers))
	for i, c := range controllers {
		enable[i] = "+" + c
	}
	if err := t.write(filepath.Join(root, "cgroup.subtree_control"), []byte(strings.Join(enable, " "))); err != nil {
		if isPermission(err) {
			return "", notDelegated(root, controllers, err)
		}
		return "", fmt.Errorf("enable cgroup controllers %s in %s: %w", strings.Join(controllers, ","), root, err)
	}
	return root, nil
}

func (t *cgroupTree) moveIntoLeaf(root string) error {
	leaf := filepath.Join(root, cgroupDaemonLeaf)
	if err := os.Mkdir(leaf, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create daemon cgroup %s: %w", leaf, err)
	}
	for range cgroupMoveAttempts {
		pids, err := readCgroupProcs(root)
		if err != nil {
			return err
		}
		if len(pids) == 0 {
			return nil
		}
		for _, pid := range pids {
			if err := t.movePID(leaf, pid); err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("move processes of %s into %s: processes keep appearing", root, leaf)
}

func readCgroupProcs(dir string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s/cgroup.procs: %w", dir, err)
	}
	return strings.Fields(string(data)), nil
}

// movePID writes pid to dir/cgroup.procs. A process that exited in the
// meantime (ESRCH) has nothing left to move.
func (t *cgroupTree) movePID(dir, pid string) error {
	err := t.write(filepath.Join(dir, "cgroup.procs"), []byte(pid))
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return fmt.Errorf("move pid %s into %s: %w", pid, dir, err)
}

// vmCgroupDir is the cgroup of VM id below root. VM IDs are generated by the
// daemon, but the store is read back from disk: an ID that would leave root is
// refused.
func vmCgroupDir(root, id string) (string, error) {
	if id == "" || strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
		return "", fmt.Errorf("invalid VM id %q for a cgroup name", id)
	}
	return filepath.Join(root, cgroupVMPrefix+id), nil
}

// CgroupManager owns the cgroup of one VM.
type CgroupManager struct {
	vmID string
	tree *cgroupTree
	root string
	path string
}

// create makes the cgroup of a VM and sets its limits, before the VMM is
// started into it. On failure nothing is left behind.
func (t *cgroupTree) create(vmID string, limits CgroupLimit) (*CgroupManager, error) {
	var controllers []string
	if limits.CPUShares > 0 {
		controllers = append(controllers, "cpu")
	}
	if limits.MemoryMax > 0 {
		controllers = append(controllers, "memory")
	}
	root, err := t.prepare(controllers)
	if err != nil {
		return nil, err
	}
	dir, err := vmCgroupDir(root, vmID)
	if err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create cgroup %s: %w", dir, err)
	}
	m := &CgroupManager{vmID: vmID, tree: t, root: root, path: dir}
	if err := m.set(limits); err != nil {
		if rmErr := m.Remove(); rmErr != nil {
			slog.Warn("cgroup: remove after failed create", "vm_id", vmID, "cgroup", dir, "err", rmErr)
		}
		return nil, err
	}
	return m, nil
}

func (m *CgroupManager) set(limits CgroupLimit) error {
	if limits.CPUShares > 0 {
		if err := m.tree.write(filepath.Join(m.path, "cpu.weight"), []byte(strconv.FormatUint(limits.CPUShares, 10))); err != nil {
			return fmt.Errorf("cgroup set cpu.weight in %s: %w", m.path, err)
		}
	}
	if limits.MemoryMax > 0 {
		if err := m.tree.write(filepath.Join(m.path, "memory.max"), []byte(strconv.FormatInt(limits.MemoryMax, 10))); err != nil {
			return fmt.Errorf("cgroup set memory.max in %s: %w", m.path, err)
		}
	}
	slog.Info("cgroup: created VM cgroup", "vm_id", m.vmID, "cgroup", m.path,
		"cpu_weight", limits.CPUShares, "memory_max", limits.MemoryMax)
	return nil
}

// contains reports whether pid is a process of the cgroup.
func (m *CgroupManager) contains(pid int) (bool, error) {
	pids, err := readCgroupProcs(m.path)
	if err != nil {
		return false, err
	}
	return slices.Contains(pids, strconv.Itoa(pid)), nil
}

// Remove deletes the cgroup of the VM. Its VMM has normally exited, but
// Spark's --vmm-child (the guest's memory) and usernet are processes of their
// own and can outlive a supervisor that crashed or was killed: they are
// killed, since moving them out would leave them running with none of the
// limits the user asked for. Only when they cannot be killed are they moved
// into the daemon leaf, with a warning, so the cgroup can still go.
func (m *CgroupManager) Remove() error {
	pids, err := readCgroupProcs(m.path)
	if err != nil {
		return err
	}
	if len(pids) > 0 {
		if err := m.tree.kill(m.path, pids); err != nil {
			slog.Warn("cgroup: kill processes left in VM cgroup; moving them out without limits",
				"vm_id", m.vmID, "pids", pids, "err", err)
			leaf := filepath.Join(m.root, cgroupDaemonLeaf)
			for _, pid := range pids {
				if err := m.tree.movePID(leaf, pid); err != nil {
					slog.Warn("cgroup: move pid out of VM cgroup", "vm_id", m.vmID, "pid", pid, "err", err)
				}
			}
		} else {
			slog.Info("cgroup: killed processes left in VM cgroup", "vm_id", m.vmID, "pids", pids)
		}
	}
	if err := m.tree.removeDir(m.path); err != nil {
		return err
	}
	slog.Info("cgroup: removed", "vm_id", m.vmID, "cgroup", m.path)
	return nil
}

// removeDir removes an empty cgroup. The kernel releases a cgroup shortly
// after its last process is reaped, so EBUSY is retried for a bounded time.
func (t *cgroupTree) removeDir(dir string) error {
	var err error
	for range cgroupRmdirAttempts {
		err = t.rmdir(dir)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if !errors.Is(err, syscall.EBUSY) {
			break
		}
		time.Sleep(cgroupRmdirBackoff)
	}
	return fmt.Errorf("cgroup rmdir %s: %w", dir, err)
}

// restore runs at daemon start, after the store has recovered its VMs: a VM
// whose VMM survived the previous daemon is running again by then (the store
// re-adopts it, including one saved while still starting), and every other VM
// has been marked stopped. The cgroup of a running VM is reattached so it
// goes when the VM stops. The cgroup of a VM that is not running is removed,
// which kills what is left in it (a --vmm-child or usernet that outlived its
// supervisor): nothing would ever stop them otherwise. A cgroup that still
// holds processes but whose VM the store does not know is left alone with a
// warning, and an empty one is removed. It only reads the tree and removes VM
// cgroups: the daemon moves into its leaf the first time a VM asks for
// limits.
func (t *cgroupTree) restore(known map[string]*VM) {
	if !t.available() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	root, err := t.root()
	if err != nil {
		slog.Debug("cgroup: no delegated subtree to restore", "err", err)
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		slog.Debug("cgroup: list delegated subtree", "cgroup", root, "err", err)
		return
	}
	for _, e := range entries {
		id, ok := strings.CutPrefix(e.Name(), cgroupVMPrefix)
		if !e.IsDir() || !ok || id == "" {
			continue
		}
		m := &CgroupManager{vmID: id, tree: t, root: root, path: filepath.Join(root, e.Name())}
		pids, err := readCgroupProcs(m.path)
		if err != nil {
			slog.Warn("cgroup: read VM cgroup; leaving it", "vm_id", id, "cgroup", m.path, "err", err)
			continue
		}
		v, ok := known[id]
		if len(pids) > 0 && !ok {
			slog.Warn("cgroup: VM cgroup of an unknown VM still holds processes; leaving it",
				"vm_id", id, "cgroup", m.path, "pids", pids)
			continue
		}
		if ok && v.GetState() == StateRunning {
			v.mu.Lock()
			v.cgroupMgr = m
			v.mu.Unlock()
			slog.Info("cgroup: reattached VM cgroup", "vm_id", id, "cgroup", m.path)
			continue
		}
		if err := m.Remove(); err != nil {
			slog.Warn("cgroup: remove stale VM cgroup; remove it by hand once its processes exit",
				"vm_id", id, "cgroup", m.path, "err", err)
		}
	}
}

func IsCgroupV2Available() bool { return hostCgroups.available() }

// defaultPrepareLimits creates the per-VM cgroup v2 of v with the requested
// CPU weight and memory cap and has cmd start inside it (clone3 with
// CLONE_INTO_CGROUP), recording the manager on v so the cgroup goes when the
// VM stops. The VMM is born in its cgroup: Spark forks its VMM and network
// children before it reports ready, and guest memory touched while booting
// stays charged to the cgroup that allocated it, so moving the process
// afterwards would leave both outside the limits. The returned function
// closes the cgroup's descriptor once cmd has started or failed to.
//
// It returns an error, rather than logging and continuing, when the limit
// cannot be applied. Callers surface that as a failed Start: a user who asked
// for isolation must not silently get a VM with none (which can let one guest
// starve the host or its neighbors).
func defaultPrepareLimits(v *VM, cmd *exec.Cmd) (func(), error) {
	return prepareLimitsIn(hostCgroups, v, cmd)
}

// prepareLimitsIn is defaultPrepareLimits in tree t. A nil cmd only creates
// the cgroup: a fake tree in tests is no cgroup a process can start in.
func prepareLimitsIn(t *cgroupTree, v *VM, cmd *exec.Cmd) (func(), error) {
	if !t.available() {
		return nil, fmt.Errorf("resource limits (--cpu-shares/--memory-max) require cgroup v2, which is not available on this host")
	}
	cg, err := t.create(v.ID, CgroupLimit{CPUShares: v.Cfg.CPUShares, MemoryMax: v.Cfg.MemoryMax})
	if err != nil {
		return nil, fmt.Errorf("apply resource limits: %w", err)
	}
	done := func() {}
	if cmd != nil {
		dir, err := os.Open(cg.path)
		if err != nil {
			if rmErr := cg.Remove(); rmErr != nil {
				slog.Warn("cgroup: remove after failed open", "vm_id", v.ID, "err", rmErr)
			}
			return nil, fmt.Errorf("apply resource limits: open %s: %w", cg.path, err)
		}
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.UseCgroupFD = true
		cmd.SysProcAttr.CgroupFD = int(dir.Fd())
		done = func() { _ = dir.Close() }
	}
	v.mu.Lock()
	v.cgroupMgr = cg
	v.mu.Unlock()
	return done, nil
}

// defaultApplyLimits checks, once the VMM runs, that it was started in the
// cgroup defaultPrepareLimits made for it.
func defaultApplyLimits(v *VM, pid int) error {
	v.mu.RLock()
	cg := v.cgroupMgr
	v.mu.RUnlock()
	if cg == nil {
		return fmt.Errorf("apply resource limits: the VM has no cgroup")
	}
	ok, err := cg.contains(pid)
	if err != nil {
		return fmt.Errorf("apply resource limits: %w", err)
	}
	if !ok {
		return fmt.Errorf("apply resource limits: process %d is not in %s", pid, cg.path)
	}
	slog.Info("cgroup: VMM started in its cgroup", "vm_id", v.ID, "pid", pid, "cgroup", cg.path)
	return nil
}

// releaseLimits removes the cgroup of a VM whose VMM has exited.
func releaseLimits(v *VM) {
	v.mu.Lock()
	cg := v.cgroupMgr
	v.cgroupMgr = nil
	v.mu.Unlock()
	if cg == nil {
		return
	}
	if err := cg.Remove(); err != nil {
		slog.Warn("cgroup: remove VM cgroup", "vm_id", v.ID, "err", err)
	}
}

// restoreLimits reattaches or removes the VM cgroups a previous daemon left.
func restoreLimits(vms []*VM) {
	known := make(map[string]*VM, len(vms))
	for _, v := range vms {
		known[v.ID] = v
	}
	hostCgroups.restore(known)
}
