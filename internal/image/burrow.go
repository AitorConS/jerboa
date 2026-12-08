package image

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// BurrowFunc returns the command that runs the burrow tool with args. It is
// how an image for the Rust kernel is made: `burrow mkfs` writes a Burrow
// file system from a directory and the manifest that says what to run.
type BurrowFunc func(ctx context.Context, args ...string) *exec.Cmd

// burrowSlack is the room an image for the Rust kernel has beyond what it
// holds, when the build asks for no disk size: a program writes its
// temporary files and logs to its root, and a Burrow file system does not
// grow with the disk the daemon extends.
const burrowSlack = 64 << 20

// programGuestPath is where the program lives in the image, without the
// leading slash: ProgramPath cleaned, or "program".
func programGuestPath(cfg BuildConfig) string {
	if cfg.ProgramPath != "" {
		// A path that cleans to the root names no file: the flat layout is
		// used instead. path.Clean, not filepath.Clean: guest paths are
		// slash-separated on every host.
		if cleaned := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(cfg.ProgramPath)), "/"); cleaned != "" {
			return cleaned
		}
	}
	return "program"
}

// burrowArgs is the `burrow mkfs` command line for cfg, the tree at from and
// the image at img, size bytes long.
func burrowArgs(cfg BuildConfig, img, from string, size int64) []string {
	args := []string{
		"mkfs", img,
		"--from", from,
		"--size", strconv.FormatInt(size, 10),
		"--program", "/" + programGuestPath(cfg),
		"--time", strconv.FormatInt(created(cfg.Created).Unix(), 10),
	}
	if cfg.UUID != "" {
		args = append(args, "--uuid", cfg.UUID)
	}
	if cfg.Entrypoint != "" {
		args = append(args, "--arg", "/"+filepath.ToSlash(cfg.Entrypoint))
	}
	for _, a := range cfg.Args {
		args = append(args, "--arg", a)
	}
	keys := make([]string, 0, len(cfg.Env))
	for k := range cfg.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--env", k+"="+cfg.Env[k])
	}
	return args
}

// stageTree lays out under dir what the image holds: every package file at
// its guest path and the program at its own, last, so it wins over a
// package file at the same path. It returns the bytes the files hold.
func stageTree(cfg BuildConfig, dir string) (int64, error) {
	var total int64
	place := func(host, guest string, isDir bool, mode os.FileMode) error {
		rel := path.Clean("/" + filepath.ToSlash(guest))
		if rel == "/" {
			return fmt.Errorf("stage %s: names the root", guest)
		}
		dst := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(rel, "/")))
		if isDir {
			return os.MkdirAll(dst, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("stage %s: %w", guest, err)
		}
		n, err := stageFile(host, dst, mode)
		if err != nil {
			return fmt.Errorf("stage %s: %w", guest, err)
		}
		total += n
		return nil
	}
	for _, f := range cfg.PkgFiles {
		guest := f.GuestPath
		if guest == "" {
			guest = filepath.Base(f.HostPath)
		}
		if err := place(f.HostPath, guest, f.IsDir, 0); err != nil {
			return 0, err
		}
	}
	if err := place(cfg.BinaryPath, programGuestPath(cfg), false, 0o755); err != nil {
		return 0, err
	}
	return total, nil
}

// stageFile copies src to dst, replacing dst. The mode is src's permission
// bits, or mode when it is not zero. It returns the bytes copied.
func stageFile(src, dst string, mode os.FileMode) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", src, err)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%s is not a regular file", src)
	}
	if mode == 0 {
		mode = info.Mode().Perm()
	}
	// A program file packaged twice is replaced, not appended to.
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return 0, fmt.Errorf("replace %s: %w", dst, err)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", dst, err)
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, fmt.Errorf("copy %s to %s: %w", src, dst, err)
	}
	// The umask may have taken bits the file must keep.
	if err := os.Chmod(dst, mode); err != nil {
		return 0, fmt.Errorf("chmod %s: %w", dst, err)
	}
	return n, nil
}

// buildBurrow writes the image for the Rust kernel at img: the tree staged
// in a temporary directory, then `burrow mkfs`. The directory is removed on
// every path.
func buildBurrow(ctx context.Context, cfg BuildConfig, img string, minDisk int64) error {
	dir, err := os.MkdirTemp("", "jerboa-burrow-*")
	if err != nil {
		return fmt.Errorf("stage image tree: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	held, err := stageTree(cfg, dir)
	if err != nil {
		return err
	}
	// Room for what the files hold, their metadata and what the program
	// writes; at least the disk size the build asked for.
	size := held + held/4 + burrowSlack
	if minDisk > size {
		size = minDisk
	}
	// A whole number of MiB, as burrow lays out the image.
	size = (size + 1<<20 - 1) &^ (1<<20 - 1)
	cmd := cfg.BurrowRun(ctx, burrowArgs(cfg, img, dir, size)...)
	out := cfg.Output
	if out == nil {
		out = os.Stderr
	}
	said := &boundedBuffer{max: burrowSaidMax}
	// One writer for both: exec then copies them in one goroutine, and the
	// buffer is never written from two at once.
	both := io.MultiWriter(out, said)
	cmd.Stdout = both
	cmd.Stderr = both
	err = cmd.Run()
	// burrow says what went wrong, and what it warns of, in lines that
	// start with its name.
	var told []string
	for _, line := range strings.Split(said.String(), "\n") {
		if rest, ok := strings.CutPrefix(line, "burrow: "); ok {
			told = append(told, rest)
		}
	}
	if err != nil {
		if len(told) > 0 {
			return fmt.Errorf("burrow mkfs: %s: %w", strings.Join(told, "; "), err)
		}
		return fmt.Errorf("burrow mkfs: %w", err)
	}
	if cfg.Warn != nil {
		for _, w := range told {
			cfg.Warn(w)
		}
	}
	return nil
}

// burrowSaidMax bounds what is kept of burrow's output: its errors and
// warnings are a few lines.
const burrowSaidMax = 64 << 10

// boundedBuffer keeps the first max bytes written to it and drops the rest.
type boundedBuffer struct {
	buf strings.Builder
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }
