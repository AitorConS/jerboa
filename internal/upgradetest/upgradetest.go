// Package upgradetest restores, for tests, the on-disk state that released
// versions of Jerboa left behind, so the current code can be shown to still
// open it: the images, names, VMs, volumes, networks, compose project,
// credentials and settings of a user who upgrades.
//
// A fixture is recorded by scripts/upgrade/make-fixture.py, which runs the
// released jerboa and jerboad through a fixed scenario and packs their home
// directories (testdata/<version>-<os>-<arch>/state.tar.zst) together with
// what that version answered about them (fixture.json). Nothing in a fixture
// is written by hand. Record one for every release:
//
//	scripts/upgrade/make-fixture-docker.sh v0.1.0         # Linux with KVM, in a container
//	python3 scripts/upgrade/make-fixture.py --version v0.1.0 \
//	    --out internal/upgradetest/testdata                 # macOS, natively
//
// The fixtures of v0.55.1 to v0.63.0 are of the line before Jerboa restarted
// at 0.1.0 (the C kernel on QEMU and Firecracker). That line is not an
// upgrade source: their homes are kept to show that the current code refuses
// their images by name and loses none of their data. Their version numbers
// are higher than those of the 0.1 line, so a fixture is ordered by its line
// first (CKernel), then by its version.
//
// The state names absolute paths, and a compose project is identified by a
// hash of its path, so a fixture is restored where it was recorded: a fixed
// directory (Fixture.Root) that Restore creates for the calling test alone
// and removes afterwards. Tests of different packages take turns through a
// lock file; a fixture recorded on another operating system is skipped.
package upgradetest

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

//go:embed testdata
var testdata embed.FS

// File is one entry of a fixture's state as it was recorded.
type File struct {
	Path   string `json:"path"`
	Mode   string `json:"mode"`
	Dir    bool   `json:"dir"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Perm returns the recorded permission bits.
func (f File) Perm() fs.FileMode {
	mode, err := strconv.ParseUint(strings.TrimPrefix(f.Mode, "0o"), 8, 32)
	if err != nil {
		panic(fmt.Sprintf("upgradetest: mode %q of %s", f.Mode, f.Path))
	}
	return fs.FileMode(mode)
}

// VM is what the released `jerboa inspect` printed for a VM.
type VM struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	State         string            `json:"state"`
	Image         string            `json:"image"`
	Memory        string            `json:"memory"`
	CPUs          int               `json:"cpus"`
	Env           []string          `json:"env"`
	IPAddress     string            `json:"ip_address"`
	GatewayIP     string            `json:"gateway_ip"`
	RestartPolicy string            `json:"restart_policy"`
	Health        string            `json:"health"`
	CreatedAt     string            `json:"created_at"`
	Volumes       []json.RawMessage `json:"volumes"`
	Ports         []json.RawMessage `json:"ports"`
}

// ComposeState is the compose state file of the released version.
type ComposeState struct {
	Project         string            `json:"project"`
	Services        map[string]string `json:"services"`
	CreatedVolumes  []string          `json:"created_volumes"`
	CreatedNetworks []string          `json:"created_networks"`
}

// Expected is what the released version reported before it was stopped. The
// raw lists are the JSON its CLI printed (`jerboa images --output json` and
// so on), kept as printed so the same commands of the current CLI can be
// compared with them.
type Expected struct {
	Images    []map[string]any  `json:"images"`
	Volumes   []map[string]any  `json:"volumes"`
	Networks  []map[string]any  `json:"networks"`
	Snapshots []map[string]any  `json:"snapshots"`
	VMs       map[string]VM     `json:"vms"`
	ImageDirs []string          `json:"image_dirs"`
	Creds     map[string]string `json:"credentials"`
	// Signed reports whether probe:latest was signed with `jerboa sign`.
	Signed bool `json:"signed"`
	// ImageDigest is the disk probe:latest and probe:v1 name.
	ImageDigest string `json:"image_digest"`
	// ReplacedImages are disks a rebuild of their tag left without a name:
	// one a VM still boots from, and one nothing used (which the released
	// daemon had already deleted).
	ReplacedImages struct {
		InUse  string `json:"in_use"`
		Unused string `json:"unused"`
	} `json:"replaced_images"`
	Config struct {
		// Hypervisor is the setting of the line before 0.1.0; empty since.
		Hypervisor string `json:"hypervisor"`
		Endpoint   string `json:"endpoint"`
		Token      string `json:"token"`
		// LogFormat is set with the released CLI from 0.1.0 on.
		LogFormat string `json:"log_format"`
	} `json:"config"`
	Compose struct {
		File      string           `json:"file"`
		StateFile string           `json:"state_file"`
		State     ComposeState     `json:"state"`
		PS        []map[string]any `json:"ps"`
	} `json:"compose"`
	// SQLite is the second home, whose daemon was moved to --vm-store sqlite.
	SQLite struct {
		VMs map[string]VM `json:"vms"`
		// RemovedButLeftOnDisk is a VM removed after the move: the released
		// version deleted its row and left its state.json in the file
		// registry.
		RemovedButLeftOnDisk string `json:"removed_but_left_on_disk"`
	} `json:"sqlite"`
}

// Fixture is the recorded state of one released version on one platform.
type Fixture struct {
	// Name is the directory under testdata: <version>-<os>-<arch>.
	Name       string `json:"-"`
	Version    string `json:"version"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	Hypervisor string `json:"hypervisor"`
	// Kernel is "rust" for a release of the 0.1 line and later, and empty for
	// one of the line before it, whose fixtures were recorded with the C
	// kernel before this field existed.
	Kernel string `json:"kernel"`
	// Root is where the state was recorded and is restored.
	Root          string   `json:"root"`
	ArchiveSHA256 string   `json:"archive_sha256"`
	Files         []File   `json:"files"`
	Expected      Expected `json:"expected"`
}

// Home is the home directory of the user of the default (file) VM store.
func (f *Fixture) Home() string { return filepath.Join(f.Root, "home") }

// Data is that user's ~/.jerboa.
func (f *Fixture) Data() string { return filepath.Join(f.Home(), ".jerboa") }

// SQLiteHome is the home directory whose daemon ran with --vm-store sqlite.
func (f *Fixture) SQLiteHome() string { return filepath.Join(f.Root, "home-sqlite") }

// CKernel reports whether the fixture is of the line before the restart at
// 0.1.0, whose images are of the C kernel that Jerboa no longer runs.
func (f *Fixture) CKernel() bool { return f.Kernel == "" }

// Before reports whether the fixture is of a release of the line before
// 0.1.0 older than version ("v0.56.0"), for what a later release of that line
// changed on purpose. A fixture of the 0.1 line is after all of them.
func (f *Fixture) Before(version string) bool {
	return f.CKernel() && versionLess(f.Version, version)
}

// VMNames returns the recorded VM names, sorted.
func (f *Fixture) VMNames() []string {
	names := make([]string, 0, len(f.Expected.VMs))
	for name := range f.Expected.VMs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// All returns every committed fixture, oldest first: those of the line
// before 0.1.0, then those of the 0.1 line, each by version.
func All(t testing.TB) []*Fixture {
	t.Helper()
	entries, err := testdata.ReadDir("testdata")
	if err != nil {
		t.Fatalf("upgradetest: %v", err)
	}
	var out []*Fixture
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := testdata.ReadFile(path.Join("testdata", e.Name(), "fixture.json"))
		if err != nil {
			t.Fatalf("upgradetest: %v", err)
		}
		f := &Fixture{Name: e.Name()}
		if err := json.Unmarshal(data, f); err != nil {
			t.Fatalf("upgradetest: %s: %v", e.Name(), err)
		}
		if e.Name() != f.Version+"-"+f.OS+"-"+f.Arch {
			t.Fatalf("upgradetest: %s holds the fixture of %s %s/%s", e.Name(), f.Version, f.OS, f.Arch)
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CKernel() != out[j].CKernel() {
			return out[i].CKernel()
		}
		return versionLess(out[i].Version, out[j].Version)
	})
	return out
}

// Each runs test once per fixture recorded on this operating system, as a
// subtest named after it, each over a freshly restored copy. It fails when
// there is none for this system, unless the system is one fixtures cannot be
// recorded on.
func Each(t *testing.T, test func(t *testing.T, f *Fixture)) {
	t.Helper()
	ran := false
	for _, f := range All(t) {
		if f.OS != runtime.GOOS {
			continue
		}
		ran = true
		t.Run(f.Name, func(t *testing.T) {
			f.Restore(t)
			test(t, f)
		})
	}
	if ran {
		return
	}
	if runtime.GOOS == "linux" {
		t.Fatal("upgradetest: no fixture is committed for linux")
	}
	t.Skipf("no upgrade fixture is recorded for %s", runtime.GOOS)
}

func versionLess(a, b string) bool {
	parse := func(v string) (out [3]int) {
		for i, part := range strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3) {
			out[i], _ = strconv.Atoi(part)
		}
		return out
	}
	pa, pb := parse(a), parse(b)
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

// Restore puts the recorded state back under f.Root, exactly as it was left
// (content, permissions and modification times), for the calling test only:
// other tests wait until this one ends, when the directory is removed.
func (f *Fixture) Restore(t testing.TB) {
	t.Helper()
	if f.OS != runtime.GOOS {
		t.Skipf("fixture %s was recorded on %s", f.Name, f.OS)
	}
	unlock, err := lock(f.Root + ".lock")
	if err != nil {
		t.Fatalf("upgradetest: %v", err)
	}
	t.Cleanup(func() {
		_ = removeTree(f.Root)
		unlock()
	})
	if err := f.restore(); err != nil {
		t.Fatalf("upgradetest: restore %s: %v", f.Name, err)
	}
}

// Reset puts the recorded state back again, discarding what the test did to
// it. Only for a fixture this test restored.
func (f *Fixture) Reset(t testing.TB) {
	t.Helper()
	if err := f.restore(); err != nil {
		t.Fatalf("upgradetest: restore %s: %v", f.Name, err)
	}
}

// removeTree removes root and everything under it. Read-only directories
// keep RemoveAll from emptying them, and a test that runs the go command
// with the fixture's home leaves a module cache made of them.
func removeTree(root string) error {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) //nolint:gosec // a directory of this test
		}
		return nil
	})
	if err := os.RemoveAll(root); err != nil {
		return fmt.Errorf("remove %s: %w", root, err)
	}
	return nil
}

func (f *Fixture) restore() error {
	st, err := f.state()
	if err != nil {
		return err
	}
	// A run that was killed leaves the directory behind; anything else at
	// this well-known path is not ours to remove.
	if info, err := os.Lstat(f.Root); err == nil {
		if !info.IsDir() || !ownedByUs(info) {
			return fmt.Errorf("%s exists and is not a directory of this user; remove it", f.Root)
		}
		if err := removeTree(f.Root); err != nil {
			return fmt.Errorf("remove stale %s: %w", f.Root, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inspect %s: %w", f.Root, err)
	}
	if err := os.Mkdir(f.Root, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", f.Root, err)
	}
	var dirs []*entry
	for _, e := range st.entries {
		target := filepath.Join(f.Root, filepath.FromSlash(e.name))
		if e.dir {
			// Writable until its content is in place.
			if err := os.Mkdir(target, 0o700); err != nil {
				return fmt.Errorf("restore %s: %w", e.name, err)
			}
			dirs = append(dirs, e)
			continue
		}
		if err := writeSparse(target, e); err != nil {
			return fmt.Errorf("restore %s: %w", e.name, err)
		}
		if err := os.Chtimes(target, e.mtime, e.mtime); err != nil {
			return fmt.Errorf("restore %s: %w", e.name, err)
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		target := filepath.Join(f.Root, filepath.FromSlash(d.name))
		if err := os.Chmod(target, d.mode); err != nil {
			return fmt.Errorf("restore %s: %w", d.name, err)
		}
		if err := os.Chtimes(target, d.mtime, d.mtime); err != nil {
			return fmt.Errorf("restore %s: %w", d.name, err)
		}
	}
	return nil
}

// blockSize is the unit in which a restored file is left sparse: a block of
// zeros is a hole, as it was in the home the fixture was recorded from (VM
// disks, volumes and snapshot memory are sparse files).
const blockSize = 4096

// entry is one archive entry, decompressed and checked against fixture.json.
type entry struct {
	name  string
	dir   bool
	mode  fs.FileMode
	mtime time.Time
	size  int64
	// blocks are the blocks of the file that are not all zeros.
	blocks []block
}

type block struct {
	off  int64
	data []byte
}

// state is a fixture's archive, decompressed and verified.
type state struct {
	entries []*entry
}

// states holds the state of every fixture this process restored. Restoring
// is what upgrade tests spend their time on: the homes of the 0.1 line hold
// 815 MB of disks and snapshot memory, of which 29 MB is not zeros and 6 MB
// is not repeated, and the tests restore them hundreds of times. So each
// archive is decompressed and verified once, kept as its distinct non-zero
// blocks, and written back as sparse files. The archives are embedded and
// cannot change while the process runs, so nothing invalidates an entry; the
// map holds at most one per committed fixture.
var states struct {
	sync.Mutex
	m map[string]*state
}

func (f *Fixture) state() (*state, error) {
	states.Lock()
	defer states.Unlock()
	if st, ok := states.m[f.Name]; ok {
		return st, nil
	}
	st, err := f.decode()
	if err != nil {
		return nil, err
	}
	if states.m == nil {
		states.m = map[string]*state{}
	}
	states.m[f.Name] = st
	return st, nil
}

// decode reads the fixture's archive and checks every entry against
// fixture.json: its name, its type, its size and its digest.
func (f *Fixture) decode() (*state, error) {
	archive, err := testdata.ReadFile(path.Join("testdata", f.Name, "state.tar.zst"))
	if err != nil {
		return nil, fmt.Errorf("read archive: %w", err)
	}
	if sum := sha256.Sum256(archive); hex.EncodeToString(sum[:]) != f.ArchiveSHA256 {
		return nil, errors.New("state.tar.zst is not the archive fixture.json was recorded with")
	}
	// The archive is compressed with a 128 MiB window, so that VM boot disks
	// cost little beside the image they were cloned from.
	dec, err := zstd.NewReader(bytes.NewReader(archive), zstd.WithDecoderMaxWindow(1<<27))
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	defer dec.Close()
	recorded := make(map[string]File, len(f.Files))
	for _, file := range f.Files {
		recorded[file.Path] = file
	}
	st := &state{}
	distinct := map[[sha256.Size]byte][]byte{}
	tr := tar.NewReader(dec)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read archive: %w", err)
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		want, ok := recorded[name]
		if !ok || !filepath.IsLocal(filepath.FromSlash(name)) {
			return nil, fmt.Errorf("archive entry %q is not in fixture.json", hdr.Name)
		}
		delete(recorded, name)
		e := &entry{name: name, mtime: hdr.ModTime}
		switch hdr.Typeflag {
		case tar.TypeDir:
			e.dir = true
			e.mode = fs.FileMode(hdr.Mode).Perm() //nolint:gosec // the recorded mode
		case tar.TypeReg:
			// Exactly the recorded bits, whatever the umask.
			e.mode = want.Perm()
			if err := e.read(tr, want, distinct); err != nil {
				return nil, fmt.Errorf("restore %s: %w", hdr.Name, err)
			}
		default:
			// Jerboa's state is directories and regular files; the recorder
			// refuses anything else, and so does this.
			return nil, fmt.Errorf("archive entry %q has an unexpected type", hdr.Name)
		}
		st.entries = append(st.entries, e)
	}
	if len(recorded) != 0 {
		return nil, fmt.Errorf("the archive lacks %d entries of fixture.json", len(recorded))
	}
	return st, nil
}

// read takes the file's content from r, keeping its non-zero blocks, each
// distinct one once.
func (e *entry) read(r io.Reader, want File, distinct map[[sha256.Size]byte][]byte) error {
	h := sha256.New()
	buf := make([]byte, blockSize)
	zero := make([]byte, blockSize)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			b := buf[:n]
			h.Write(b)
			if !bytes.Equal(b, zero[:n]) {
				key := sha256.Sum256(b)
				data, ok := distinct[key]
				if !ok || !bytes.Equal(data, b) {
					data = bytes.Clone(b)
					distinct[key] = data
				}
				e.blocks = append(e.blocks, block{off: e.size, data: data})
			}
			e.size += int64(n)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return err //nolint:wrapcheck // the caller names the entry
		}
	}
	if e.size != want.Size || hex.EncodeToString(h.Sum(nil)) != want.SHA256 {
		return errors.New("content differs from what was recorded")
	}
	return nil
}

// writeSparse creates target with e's content, its zero blocks as holes.
func writeSparse(target string, e *entry) error {
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err //nolint:wrapcheck // the caller names the entry
	}
	for _, b := range e.blocks {
		if _, err = out.WriteAt(b.data, b.off); err != nil {
			break
		}
	}
	if err == nil {
		err = out.Truncate(e.size)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err //nolint:wrapcheck // the caller names the entry
	}
	return os.Chmod(target, e.mode) //nolint:wrapcheck // the caller names the entry
}
