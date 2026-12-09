package image

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/AitorConS/jerboa/internal/durable"
)

// Store is a content-addressable local image store.
//
// Layout on disk:
//
//	<root>/
//	  <sha256>/
//	    disk.img
//	    manifest.json      (latest manifest stored for this disk)
//	    sbom.cdx.json      (what the disk contains, when built here)
//	    tags/<ref>.json    (manifest per name:tag)
//	  refs.json            (name:tag → sha256)
//
// Reproducible builds give different tags the same disk, so per-tag metadata
// (name, tag, creation time, default memory, CPUs, ports) lives next to the
// shared disk instead of in a single manifest that the last build overwrote.
type Store struct {
	root string
	mu   sync.RWMutex
}

// NewStore opens (or creates) a Store rooted at root.
func NewStore(root string) (*Store, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("image store mkdir %s: %w", root, err)
	}
	return &Store{root: root}, nil
}

// Put stores the disk image at diskPath and its manifest under name:tag.
// The file at diskPath is copied and left untouched.
func (s *Store) Put(name, tag string, m Manifest, diskPath string) error {
	_, err := s.put(name, tag, m, diskPath, false)
	return err
}

// PutMove stores like Put but moves diskPath into the store (rename, falling
// back to copy across filesystems), avoiding a full rewrite of the disk image.
// The file at diskPath is consumed on success. Returns the stored manifest
// with DiskDigest populated.
func (s *Store) PutMove(name, tag string, m Manifest, diskPath string) (Manifest, error) {
	return s.put(name, tag, m, diskPath, true)
}

func (s *Store) put(name, tag string, m Manifest, diskPath string, move bool) (Manifest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	digest, err := fileSHA256(diskPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("image store put: %w", err)
	}
	m.DiskDigest = digest
	m.Name, m.Tag = name, tag

	imgDir := filepath.Join(s.root, stripPrefix(digest))
	if err := os.MkdirAll(imgDir, 0o755); err != nil {
		return Manifest{}, fmt.Errorf("image store put mkdir: %w", err)
	}
	dst := filepath.Join(imgDir, "disk.img")
	// A disk already here is kept only if it really is this disk: a copy that
	// an older daemon left half-written (the disk filled up, the machine lost
	// power) sits under the right name with the wrong content, and must be
	// replaced instead of being recorded as the image.
	if _, err := os.Stat(dst); err == nil && s.Trusted(dst, digest) {
		// The same disk is already stored (a reproducible rebuild or another
		// tag): keep the existing file, which VMs may be cloning from.
		if move {
			_ = os.Remove(diskPath)
		}
	} else {
		// What is there is damaged or another disk, and is replaced. It was
		// stored read-only, and Windows renames nothing over a read-only
		// file (Unix does). Only a regular file is touched, never what a
		// link points to; whatever else fails shows at the rename or copy.
		if runtime.GOOS == "windows" {
			if fi, err := os.Lstat(dst); err == nil && fi.Mode().IsRegular() {
				_ = os.Chmod(dst, 0o644)
			}
		}
		renamed := move && os.Rename(diskPath, dst) == nil
		if !renamed {
			if err := copyFile(diskPath, dst); err != nil {
				return Manifest{}, fmt.Errorf("image store put disk: %w", err)
			}
		}
		// Stored disks are never written in place; VMs boot private clones.
		if err := os.Chmod(dst, 0o444); err != nil {
			return Manifest{}, fmt.Errorf("image store put disk: %w", err)
		}
		// A renamed file is the one just hashed; a copy is hashed again.
		if renamed {
			_ = markVerified(imgDir, digest)
		} else {
			_ = s.verifyDisk(imgDir, digest)
		}
	}
	return s.record(imgDir, digest, m)
}

// PutStored tags the disk the store already holds for m.DiskDigest as
// name:tag with m's metadata, without another copy of the disk: what a pull
// of an image whose disk is already here needs. ok is false when the store
// does not hold that disk, intact.
func (s *Store) PutStored(name, tag string, m Manifest) (stored Manifest, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sha := stripPrefix(m.DiskDigest)
	if !isSHA256Hex(sha) {
		return Manifest{}, false, nil
	}
	imgDir := filepath.Join(s.root, sha)
	if !s.Trusted(filepath.Join(imgDir, "disk.img"), m.DiskDigest) {
		return Manifest{}, false, nil
	}
	m.Name, m.Tag = name, tag
	stored, err = s.record(imgDir, m.DiskDigest, m)
	return stored, err == nil, err
}

// Has reports whether the store holds the disk with this digest, intact.
func (s *Store) Has(diskDigest string) bool {
	sha := stripPrefix(diskDigest)
	if !isSHA256Hex(sha) {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Trusted(filepath.Join(s.root, sha, "disk.img"), diskDigest)
}

// record writes m as the manifest of m.Name:m.Tag on the disk in imgDir and
// points that ref at the disk. The disk's shared manifest.json, which digest
// references resolve to, is written only when the disk has none yet: config
// and recipe are not part of the disk digest, so a later tag of the same
// disk (a pull of another repository's recipe for it, say) must not change
// the defaults an existing image is run with by digest. The caller holds s.mu.
func (s *Store) record(imgDir, digest string, m Manifest) (Manifest, error) {
	data, err := Marshal(m)
	if err != nil {
		return Manifest{}, fmt.Errorf("image store put manifest: %w", err)
	}
	shared := filepath.Join(imgDir, "manifest.json")
	if _, err := os.Stat(shared); errors.Is(err, os.ErrNotExist) {
		if err := writeFileAtomic(shared, data); err != nil {
			return Manifest{}, fmt.Errorf("image store put write manifest: %w", err)
		}
	} else if err != nil {
		return Manifest{}, fmt.Errorf("image store put manifest: %w", err)
	}
	ref := m.Name + ":" + m.Tag
	if err := os.MkdirAll(filepath.Join(imgDir, "tags"), 0o755); err != nil {
		return Manifest{}, fmt.Errorf("image store put mkdir: %w", err)
	}
	if err := writeFileAtomic(tagManifestPath(imgDir, ref), data); err != nil {
		return Manifest{}, fmt.Errorf("image store put write tag manifest: %w", err)
	}
	if err := s.addRef(ref, stripPrefix(digest)); err != nil {
		return Manifest{}, fmt.Errorf("image store put ref: %w", err)
	}
	return m, nil
}

// Get returns the manifest and disk path after verifying the actual disk contents.
func (s *Store) Get(ref string) (Manifest, string, error) {
	m, diskPath, err := s.Resolve(ref)
	if err != nil {
		return Manifest{}, "", err
	}
	if !s.Trusted(diskPath, m.DiskDigest) {
		return Manifest{}, "", fmt.Errorf("image integrity mismatch: %s", ref)
	}
	return m, diskPath, nil
}

// diskIdentity pins the exact disk file whose contents were hashed.
type diskIdentity struct {
	Dev      uint64 `json:"dev"`
	Ino      uint64 `json:"ino"`
	Size     int64  `json:"size"`
	ModNs    int64  `json:"mod_ns"`
	ChangeNs int64  `json:"change_ns"`
	// Usn is the file's last update sequence number on Windows, which plays
	// the part of the status-change time there. Zero elsewhere.
	Usn int64 `json:"usn,omitempty"`
}

// verifiedRecord is <digest dir>/verified.json: the disk file that was last
// found to hash to Digest.
type verifiedRecord struct {
	Digest string       `json:"digest"`
	Disk   diskIdentity `json:"disk"`
}

// Trusted reports whether the store disk at path holds exactly digest. The
// disk is hashed once; afterwards it is trusted while it is the same,
// unmodified file (see fileIdentity), so starting a VM or resolving an image
// no longer reads the whole disk every time. A path outside the store, or for
// another digest, is never trusted.
func (s *Store) Trusted(path, digest string) bool {
	sha := stripPrefix(digest)
	if !isSHA256Hex(sha) {
		return false
	}
	dir := filepath.Join(s.root, sha)
	if filepath.Clean(path) != filepath.Join(dir, "disk.img") {
		return false
	}
	if rec, ok := readVerified(dir); ok && rec.Digest == digest {
		if id, ok := fileIdentity(path); ok && id == rec.Disk {
			return true
		}
	}
	return s.verifyDisk(dir, digest) == nil
}

// verifyDisk hashes the disk in dir and, when it matches digest, records it
// as verified.
func (s *Store) verifyDisk(dir, digest string) error {
	got, err := fileSHA256(filepath.Join(dir, "disk.img"))
	if err != nil {
		return err
	}
	if got != digest {
		return fmt.Errorf("image integrity mismatch: %s", digest)
	}
	return markVerified(dir, digest)
}

// markVerified records the current disk file in dir as holding digest.
func markVerified(dir, digest string) error {
	id, ok := fileIdentity(filepath.Join(dir, "disk.img"))
	if !ok {
		return nil
	}
	data, err := json.Marshal(verifiedRecord{Digest: digest, Disk: id})
	if err != nil {
		return fmt.Errorf("mark verified: %w", err)
	}
	return writeFileAtomic(filepath.Join(dir, "verified.json"), data)
}

func readVerified(dir string) (verifiedRecord, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "verified.json"))
	if err != nil {
		return verifiedRecord{}, false
	}
	var rec verifiedRecord
	if json.Unmarshal(data, &rec) != nil {
		return verifiedRecord{}, false
	}
	return rec, true
}

// Resolve pins a reference to its manifest and content-addressed disk path.
// It checks the manifest against the address, but does not read the disk.
// Boot callers must verify the bytes copied to their private boot image before
// launching a VM. Use Get when verified disk contents are needed immediately.
func (s *Store) Resolve(ref string) (Manifest, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sha, name, err := s.resolveRefName(ref)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("image store resolve %s: %w", ref, err)
	}
	m, err := s.readRefManifest(sha, name)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("image store resolve %s: %w", ref, err)
	}
	if m.DiskDigest != "sha256:"+sha {
		return Manifest{}, "", fmt.Errorf("image integrity mismatch: %s", ref)
	}
	return m, filepath.Join(s.root, sha, "disk.img"), nil
}

// List returns the manifest of every name:tag in the store, sorted by ref.
// Tags that share a disk are listed separately, each with its own metadata.
func (s *Store) List() ([]Manifest, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	refs, err := s.readRefs()
	if err != nil {
		return nil, fmt.Errorf("image store list: %w", err)
	}
	names := make([]string, 0, len(refs))
	for ref := range refs {
		names = append(names, ref)
	}
	sort.Strings(names)
	out := make([]Manifest, 0, len(names))
	for _, ref := range names {
		m, err := s.readRefManifest(refs[ref], ref)
		if errors.Is(err, os.ErrNotExist) {
			// The image this ref names was deleted from disk behind the
			// store. One stale ref must not hide every other image; the next
			// prune drops it.
			continue
		}
		if errors.Is(err, ErrCKernel) {
			// Reported once at daemon start (CKernelRefs) and by jerboa
			// system check, with how to remove it.
			continue
		}
		if err != nil {
			// A manifest that no longer parses names one broken image; the
			// rest of the store is still there and must stay listed.
			slog.Warn("image store: skipping an image whose manifest is unreadable", "ref", ref, "err", err)
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// CKernelRefs returns, sorted, the names of the images in the store that were
// built for the C kernel. List leaves them out and they no longer run, but
// their disks stay until they are removed by name, so the daemon names them.
func (s *Store) CKernelRefs() ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	refs, err := s.readRefs()
	if err != nil {
		return nil, fmt.Errorf("image store: %w", err)
	}
	var out []string
	for ref, sha := range refs {
		if _, err := s.readRefManifest(sha, ref); errors.Is(err, ErrCKernel) {
			out = append(out, ref)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Remove removes the ref from the index. Deletes the image dir if no refs remain.
func (s *Store) Remove(ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	refs, err := s.readRefs()
	if err != nil {
		return fmt.Errorf("image store remove: %w", err)
	}
	sha, ok := refs[ref]
	if !ok && !strings.Contains(ref, ":") {
		// Bare name without tag → try :latest (mirrors Resolve behavior).
		sha, ok = refs[ref+":latest"]
		if ok {
			ref += ":latest"
		}
	}
	if !ok {
		// Try resolving as sha256 prefix.
		sha, ok = s.findBySHA(refs, ref)
	}
	if !ok {
		return fmt.Errorf("image store remove: %s not found", ref)
	}
	if _, named := refs[ref]; named {
		delete(refs, ref)
		_ = os.Remove(tagManifestPath(filepath.Join(s.root, sha), ref))
	} else {
		for name, digest := range refs {
			if digest == sha {
				delete(refs, name)
				_ = os.Remove(tagManifestPath(filepath.Join(s.root, sha), name))
			}
		}
	}
	if err := s.writeRefs(refs); err != nil {
		return fmt.Errorf("image store remove write refs: %w", err)
	}
	// Remove image dir if no remaining refs point to this sha.
	for _, v := range refs {
		if v == sha {
			return nil
		}
	}
	if err := os.RemoveAll(filepath.Join(s.root, sha)); err != nil {
		return fmt.Errorf("image store remove dir: %w", err)
	}
	return nil
}

// DiskPath returns the absolute path to the disk image for ref.
func (s *Store) DiskPath(ref string) (string, error) {
	_, path, err := s.Get(ref)
	if err != nil {
		return "", fmt.Errorf("image store disk path: %w", err)
	}
	return path, nil
}

// resolveRefName resolves ref to a disk digest and, when ref names a tag, the
// full name:tag it matched (empty for a digest reference).
func (s *Store) resolveRefName(ref string) (string, string, error) {
	refs, err := s.readRefs()
	if err != nil {
		return "", "", err
	}
	if sha, ok := refs[ref]; ok {
		return sha, ref, nil
	}
	// Bare name without tag → try :latest.
	if !strings.Contains(ref, ":") {
		if sha, ok := refs[ref+":latest"]; ok {
			return sha, ref + ":latest", nil
		}
	}
	// Try direct sha256 match or prefix.
	if sha, ok := s.findBySHA(refs, ref); ok {
		return sha, "", nil
	}
	return "", "", fmt.Errorf("%s %w", ref, ErrNotFound)
}

// Tag gives the image ref resolves to another name:tag, as a second tag of
// the same stored disk with the same config and recipe.
func (s *Store) Tag(ref, name, tag string) (Manifest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sha, srcRef, err := s.resolveRefName(ref)
	if err != nil {
		return Manifest{}, err
	}
	m, err := s.readRefManifest(sha, srcRef)
	if err != nil {
		return Manifest{}, err
	}
	m.Name, m.Tag = name, tag
	data, err := Marshal(m)
	if err != nil {
		return Manifest{}, fmt.Errorf("image store tag: %w", err)
	}
	imgDir := filepath.Join(s.root, sha)
	dst := name + ":" + tag
	if err := os.MkdirAll(filepath.Join(imgDir, "tags"), 0o755); err != nil {
		return Manifest{}, fmt.Errorf("image store tag: %w", err)
	}
	if err := writeFileAtomic(tagManifestPath(imgDir, dst), data); err != nil {
		return Manifest{}, fmt.Errorf("image store tag: %w", err)
	}
	if err := s.addRef(dst, sha); err != nil {
		return Manifest{}, fmt.Errorf("image store tag: %w", err)
	}
	return m, nil
}

// TempFile creates an empty file inside the store, on the same file system
// as stored disks, so PutMove of it is a rename.
func (s *Store) TempFile(pattern string) (string, error) {
	f, err := os.CreateTemp(s.root, pattern)
	if err != nil {
		return "", fmt.Errorf("image store temp: %w", err)
	}
	name := f.Name()
	_ = f.Close()
	return name, nil
}

// SetRecipe records the recipe digest of the image tagged ref.
func (s *Store) SetRecipe(ref, digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sha, name, err := s.resolveRefName(ref)
	if err != nil {
		return err
	}
	if name == "" {
		return fmt.Errorf("image store set recipe: %s is not a tag", ref)
	}
	m, err := s.readRefManifest(sha, name)
	if err != nil {
		return err
	}
	m.Recipe = digest
	data, err := Marshal(m)
	if err != nil {
		return fmt.Errorf("image store set recipe: %w", err)
	}
	imgDir := filepath.Join(s.root, sha)
	if err := os.MkdirAll(filepath.Join(imgDir, "tags"), 0o755); err != nil {
		return fmt.Errorf("image store set recipe: %w", err)
	}
	if err := writeFileAtomic(tagManifestPath(imgDir, name), data); err != nil {
		return fmt.Errorf("image store set recipe: %w", err)
	}
	return nil
}

// ErrNoSBOM reports that an image has no stored SBOM: it was pulled, or
// built before images recorded one.
var ErrNoSBOM = errors.New("image has no SBOM")

// ErrNotFound is the error for a reference the store holds no image for.
var ErrNotFound = errors.New("not found")

const sbomFile = "sbom.cdx.json"

// SetSBOM stores the software bill of materials of the disk with digest.
// It describes the disk's contents, so every tag of the disk shares it.
func (s *Store) SetSBOM(digest string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	imgDir := filepath.Join(s.root, stripPrefix(digest))
	if !isSHA256Hex(stripPrefix(digest)) {
		return fmt.Errorf("image store set sbom: invalid digest %q", digest)
	}
	if _, err := os.Stat(imgDir); err != nil {
		return fmt.Errorf("image store set sbom: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(imgDir, sbomFile), data); err != nil {
		return fmt.Errorf("image store set sbom: %w", err)
	}
	return nil
}

// SBOM returns the software bill of materials of the image ref names, or
// ErrNoSBOM.
func (s *Store) SBOM(ref string) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sha, _, err := s.resolveRefName(ref)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(s.root, sha, sbomFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoSBOM
	}
	if err != nil {
		return nil, fmt.Errorf("image store sbom: %w", err)
	}
	return data, nil
}

// tagManifestPath is where the manifest of ref is kept inside an image dir.
func tagManifestPath(imgDir, ref string) string {
	return filepath.Join(imgDir, "tags", tagFileName(ref)+".json")
}

// tagFileName is ref escaped for a file name. PathEscape keeps the colon
// between name and tag, which Windows refuses in a file name (it names an
// alternate data stream there), so on Windows the colon is escaped too.
// Elsewhere the name stays as earlier releases wrote it; both forms read
// back through url.PathUnescape.
func tagFileName(ref string) string {
	name := url.PathEscape(ref)
	if runtime.GOOS == "windows" {
		name = strings.ReplaceAll(name, ":", "%3A")
	}
	return name
}

// readRefManifest reads the manifest stored for ref on disk sha, falling back
// to the disk's manifest.json for images stored before per-tag manifests and
// for digest references (ref == "").
func (s *Store) readRefManifest(sha, ref string) (Manifest, error) {
	if ref != "" {
		data, err := os.ReadFile(tagManifestPath(filepath.Join(s.root, sha), ref))
		if err == nil {
			m, err := Parse(data)
			if err != nil {
				return Manifest{}, fmt.Errorf("parse manifest %s for %s: %w", sha, ref, err)
			}
			return m, nil
		}
		if !os.IsNotExist(err) {
			return Manifest{}, fmt.Errorf("read manifest %s for %s: %w", sha, ref, err)
		}
	}
	m, err := s.readManifest(sha)
	if err != nil || ref == "" {
		return m, err
	}
	// The shared manifest may belong to another tag of the same disk; the ref
	// itself is authoritative for the name and tag.
	if i := strings.LastIndex(ref, ":"); i > 0 {
		m.Name, m.Tag = ref[:i], ref[i+1:]
	}
	return m, nil
}

// writeFileAtomic replaces path with data so that readers, a crash and a
// power cut all see either the previous file or the whole new one.
func writeFileAtomic(path string, data []byte) error {
	return durable.WriteFile(path, data, 0o644) //nolint:wrapcheck // callers add context
}

func (s *Store) findBySHA(refs map[string]string, ref string) (string, bool) {
	needle := strings.TrimPrefix(ref, "sha256:")
	match := ""
	for _, sha := range refs {
		if sha == needle || strings.HasPrefix(sha, needle) {
			if match != "" && match != sha {
				return "", false
			}
			match = sha
		}
	}
	return match, match != ""
}

func (s *Store) readManifest(sha string) (Manifest, error) {
	data, err := os.ReadFile(filepath.Join(s.root, sha, "manifest.json"))
	if err != nil {
		return Manifest{}, fmt.Errorf("read manifest %s: %w", sha, err)
	}
	m, err := Parse(data)
	if err != nil {
		return Manifest{}, fmt.Errorf("parse manifest %s: %w", sha, err)
	}
	return m, nil
}

func (s *Store) addRef(ref, sha string) error {
	refs, err := s.readRefs()
	if err != nil {
		return err
	}
	old, moved := refs[ref]
	refs[ref] = sha
	if err := s.writeRefs(refs); err != nil {
		return err
	}
	// The tag now names another disk: the manifest it had on the old one is
	// stale, and rebuildRefs must not find it there.
	if moved && old != sha {
		_ = os.Remove(tagManifestPath(filepath.Join(s.root, old), ref))
	}
	return nil
}

func (s *Store) readRefs() (map[string]string, error) {
	path := filepath.Join(s.root, "refs.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return make(map[string]string), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read refs.json: %w", err)
	}
	var refs map[string]string
	if err := json.Unmarshal(data, &refs); err != nil || refs == nil {
		// One unreadable index must not take every image with it: each image
		// directory records the tags it carries, so the index is rebuilt.
		slog.Warn("image store: refs.json is unreadable, rebuilding it from the stored images", "err", err)
		return s.rebuildRefs(data)
	}
	return refs, nil
}

// rebuildRefs reconstructs the name index from the per-tag manifests kept in
// every image directory, sets the unreadable index aside as refs.json.corrupt
// and writes the rebuilt one. A tag found on two disks goes to the one whose
// manifest was written last, which is where a rebuild of that tag left it.
func (s *Store) rebuildRefs(corrupt []byte) (map[string]string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, fmt.Errorf("rebuild refs.json: %w", err)
	}
	refs := make(map[string]string)
	newest := make(map[string]time.Time)
	claim := func(ref, sha string, at time.Time) {
		if prev, ok := newest[ref]; ok && !at.After(prev) {
			return
		}
		refs[ref], newest[ref] = sha, at
	}
	for _, e := range entries {
		sha := e.Name()
		if !e.IsDir() || !isSHA256Hex(sha) {
			continue
		}
		imgDir := filepath.Join(s.root, sha)
		if _, err := os.Stat(filepath.Join(imgDir, "disk.img")); err != nil {
			continue
		}
		tags, _ := os.ReadDir(filepath.Join(imgDir, "tags"))
		found := false
		for _, t := range tags {
			name, ok := strings.CutSuffix(t.Name(), ".json")
			if !ok || t.IsDir() {
				continue
			}
			ref, err := url.PathUnescape(name)
			if err != nil || !strings.Contains(ref, ":") {
				continue
			}
			m, err := s.readRefManifest(sha, ref)
			if errors.Is(err, ErrCKernel) {
				// Kept under its name, as a whole index keeps it: refused
				// and reported, removable with jerboa rmi, never pruned as
				// a disk nothing names.
				if _, _, ok := cKernelManifest(tagManifestPath(imgDir, ref), sha); !ok {
					continue
				}
			} else if err != nil || m.DiskDigest != "sha256:"+sha {
				continue
			}
			var at time.Time
			if info, err := t.Info(); err == nil {
				at = info.ModTime()
			}
			claim(ref, sha, at)
			found = true
		}
		if found {
			continue
		}
		// Stored before per-tag manifests: the image's own manifest names it.
		if name, tag, ok := cKernelManifest(filepath.Join(imgDir, "manifest.json"), sha); ok {
			var at time.Time
			if info, err := os.Stat(filepath.Join(imgDir, "manifest.json")); err == nil {
				at = info.ModTime()
			}
			claim(name+":"+tag, sha, at)
		} else if m, err := s.readManifest(sha); err == nil && m.Name != "" && m.Tag != "" && m.DiskDigest == "sha256:"+sha {
			var at time.Time
			if info, err := os.Stat(filepath.Join(imgDir, "manifest.json")); err == nil {
				at = info.ModTime()
			}
			claim(m.Name+":"+m.Tag, sha, at)
		}
	}
	if len(corrupt) > 0 {
		_ = os.WriteFile(filepath.Join(s.root, "refs.json.corrupt"), corrupt, 0o600)
	}
	if err := s.writeRefs(refs); err != nil {
		return nil, fmt.Errorf("rebuild refs.json: %w", err)
	}
	slog.Info("image store: rebuilt refs.json", "images", len(refs))
	return refs, nil
}

// cKernelManifest reports whether path holds the manifest of an image built
// for the C kernel (schema 1) of disk sha, and the name and tag it records.
// Such a manifest no longer parses (ErrCKernel), but the index keeps the
// image's name so that it is reported and can be removed.
func cKernelManifest(path, sha string) (name, tag string, ok bool) {
	data, err := os.ReadFile(path) //nolint:gosec // a file of the store
	if err != nil {
		return "", "", false
	}
	var m struct {
		SchemaVersion int    `json:"schemaVersion"`
		Name          string `json:"name"`
		Tag           string `json:"tag"`
		DiskDigest    string `json:"diskDigest"`
	}
	if json.Unmarshal(data, &m) != nil || m.SchemaVersion != schemaC || m.DiskDigest != "sha256:"+sha {
		return "", "", false
	}
	return m.Name, m.Tag, m.Name != "" && m.Tag != ""
}

func (s *Store) writeRefs(refs map[string]string) error {
	data, err := json.MarshalIndent(refs, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal refs: %w", err)
	}
	// Every image name lives in this one file: a crash while it is being
	// rewritten must leave the old one, not half of the new.
	if err := writeFileAtomic(filepath.Join(s.root, "refs.json"), data); err != nil {
		return fmt.Errorf("write refs.json: %w", err)
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			_ = err // best effort
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// copyFile copies src to dst so that dst only ever exists complete: the bytes
// go to a temporary file beside it, are flushed, and are renamed into place. A
// full disk or a crash half-way leaves no dst rather than a truncated one that
// a later Put would take for the image.
func copyFile(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open src %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()
	tmp := dst + partialSuffix
	_ = os.Remove(tmp)
	out, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create dst %s: %w", dst, err)
	}
	defer func() {
		if err != nil {
			_ = out.Close()
			_ = os.Remove(tmp)
		}
	}()
	if _, err := copyDisk(out, in); err != nil {
		return fmt.Errorf("copy %s→%s: %w", src, dst, err)
	}
	if err := out.Sync(); err != nil {
		return fmt.Errorf("flush %s: %w", dst, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close %s: %w", dst, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("place %s: %w", dst, err)
	}
	durable.SyncDir(filepath.Dir(dst))
	return nil
}

// partialSuffix marks a disk that is still being copied into the store.
const partialSuffix = ".partial"

// copyDisk is io.Copy, replaceable so tests can make the copy fail half-way.
var copyDisk = io.Copy

func stripPrefix(digest string) string {
	return strings.TrimPrefix(digest, "sha256:")
}

// PruneUnreferenced deletes stored images that no ref points to and that
// inUse does not claim, and returns the digests it removed ("sha256:<hex>").
//
// Rebuilding a tag moves its ref to the new image but used to leave the old
// image directory behind, unreachable by name, so the store grew with every
// build. inUse receives a digest in "sha256:<hex>" form and must report the
// images a VM still boots from: a stopped VM clones its disk from the store on
// every start.
func (s *Store) PruneUnreferenced(inUse func(digest string) bool) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	refs, err := s.readRefs()
	if err != nil {
		return nil, fmt.Errorf("image store prune: %w", err)
	}
	// A ref whose image directory is gone names nothing: drop it, so a store
	// that lost images outside jerboa heals instead of failing on them.
	dangling := false
	for ref, sha := range refs {
		if _, err := os.Stat(filepath.Join(s.root, sha)); os.IsNotExist(err) {
			delete(refs, ref)
			dangling = true
		}
	}
	if dangling {
		if err := s.writeRefs(refs); err != nil {
			return nil, fmt.Errorf("image store prune: %w", err)
		}
	}
	unreferenced, err := s.unreferencedLocked(refs, inUse)
	if err != nil {
		return nil, fmt.Errorf("image store prune: %w", err)
	}
	var removed []string
	for _, digest := range unreferenced {
		if err := os.RemoveAll(filepath.Join(s.root, stripPrefix(digest))); err != nil {
			return removed, fmt.Errorf("image store prune %s: %w", digest, err)
		}
		removed = append(removed, digest)
	}
	return removed, nil
}

// Unreferenced returns the digests ("sha256:<hex>") of the stored images that
// PruneUnreferenced would delete: no ref names them and inUse does not claim
// them. Nothing is changed.
func (s *Store) Unreferenced(inUse func(digest string) bool) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	refs, err := s.readRefs()
	if err != nil {
		return nil, fmt.Errorf("image store: %w", err)
	}
	return s.unreferencedLocked(refs, inUse)
}

func (s *Store) unreferencedLocked(refs map[string]string, inUse func(digest string) bool) ([]string, error) {
	referenced := make(map[string]bool, len(refs))
	for _, sha := range refs {
		referenced[sha] = true
	}
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err //nolint:wrapcheck // callers add context
	}
	var out []string
	for _, e := range entries {
		sha := e.Name()
		if !e.IsDir() || !isSHA256Hex(sha) || referenced[sha] {
			continue
		}
		digest := "sha256:" + sha
		if inUse != nil && inUse(digest) {
			continue
		}
		out = append(out, digest)
	}
	return out, nil
}

// Root returns the directory the store keeps its images in.
func (s *Store) Root() string { return s.root }

// Refs returns every name in the store and the digest ("sha256:<hex>") of the
// disk it points at, whether or not that disk is still there.
func (s *Store) Refs() (map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	refs, err := s.readRefs()
	if err != nil {
		return nil, fmt.Errorf("image store: %w", err)
	}
	out := make(map[string]string, len(refs))
	for ref, sha := range refs {
		out[ref] = "sha256:" + sha
	}
	return out, nil
}

// Digests returns the digest of every image directory in the store, named or
// not.
func (s *Store) Digests() ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, fmt.Errorf("image store: %w", err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && isSHA256Hex(e.Name()) {
			out = append(out, "sha256:"+e.Name())
		}
	}
	return out, nil
}

// VerifyDisk hashes the disk stored for digest, ignoring any earlier
// verification, and reports whether it still is that disk.
func (s *Store) VerifyDisk(digest string) error {
	sha := stripPrefix(digest)
	if !isSHA256Hex(sha) {
		return fmt.Errorf("image store: %q is not a digest", digest)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.verifyDisk(filepath.Join(s.root, sha), digest)
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
