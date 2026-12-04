package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/AitorConS/jerboa/internal/release"
)

// kernelFileLocalNames maps the manifest's kernel file keys to their on-disk
// names in the tools dir (mkfs/dump drop their -linux-amd64 suffix).
var kernelFileLocalNames = map[string]string{
	"kernel.img":    "kernel.img",
	"boot.img":      "boot.img",
	"kernel-fc.img": fcKernelLocalName,
	"mkfs":          "mkfs",
	"dump":          "dump",
}

// optionalKernelFiles are absent from older releases and must not fail a fetch.
var optionalKernelFiles = map[string]bool{"dump": true, "kernel-fc.img": true}

// kernelLicensesName is the kernel's third-party license texts (lwIP, ACPICA,
// Mbed TLS and the FreeBSD-derived code), kept next to the kernel files as in
// the macOS distribution and the WSL root filesystem. The manifest cannot name
// it, so it comes from the release's signed inventory.
const kernelLicensesName = "THIRD_PARTY_LICENSES"

// EnsureKernelTools makes sure the kernel toolset (mkfs, boot.img, kernel.img,
// plus kernel-fc.img/dump when published) is present in toolsDir. When any of
// the core artifacts is missing it downloads the full set named by the signed
// release manifest, each file SHA-256 verified. R2 is the single source of
// truth — there is no GitHub fallback.
func EnsureKernelTools(ctx context.Context, toolsDir string) error {
	if Exist(toolsDir) {
		if runtime.GOOS == "darwin" {
			return ValidateNativeTools(toolsDir)
		}
		return executableTools(toolsDir)
	}
	cl, err := release.Default()
	if err != nil {
		return fmt.Errorf("tools: release client: %w", err)
	}
	k, err := KernelComponentFromManifest(ctx, cl, release.ChannelStable)
	if err != nil {
		return err
	}
	return DownloadKernelFromManifest(ctx, cl, toolsDir, k)
}

// ensureFCKernelFromManifest downloads the Firecracker kernel (kernel-fc.img)
// named by the signed stable manifest into dest, SHA-256 verified. It returns an
// error whenever no manifest is reachable, the client cannot be built, or the
// component omits the file.
func ensureFCKernelFromManifest(ctx context.Context, dest string) error {
	cl, err := release.Default()
	if err != nil {
		return fmt.Errorf("tools: release client: %w", err)
	}
	k, err := KernelComponentFromManifest(ctx, cl, release.ChannelStable)
	if err != nil {
		return err
	}
	a, ok := k.Files["kernel-fc.img"]
	if !ok {
		return fmt.Errorf("tools: manifest kernel component has no kernel-fc.img")
	}
	if err := cl.DownloadArtifact(ctx, a, dest); err != nil {
		return fmt.Errorf("tools: download kernel-fc.img: %w", err)
	}
	return nil
}

// KernelComponentFromManifest fetches and verifies the signed channel manifest
// and returns its kernel component. Manifest errors abort the download.
func KernelComponentFromManifest(ctx context.Context, cl *release.Client, channel string) (release.Component, error) {
	m, err := cl.FetchManifest(ctx, channel)
	if err != nil {
		return release.Component{}, err
	}
	k, ok := m.Component(release.ComponentKernel)
	if !ok {
		return release.Component{}, fmt.Errorf("tools: manifest has no kernel component")
	}
	if cli, ok := m.Component(release.ComponentCLI); ok {
		k.Release = cli.Version
	}
	return k, nil
}

// DownloadKernelFromManifest downloads every kernel file named by the (already
// signature-verified) manifest component into toolsDir and records the version.
// Each artifact is SHA-256 verified against the signed manifest.
func DownloadKernelFromManifest(ctx context.Context, cl *release.Client, toolsDir string, k release.Component) error {
	if runtime.GOOS == "darwin" {
		return fmt.Errorf("macOS ARM64 kernel toolsets must be built locally; the published kernel files target Linux/x86_64")
	}
	return installKernelFiles(ctx, cl, toolsDir, k)
}

// installKernelFiles is DownloadKernelFromManifest without the host check.
func installKernelFiles(ctx context.Context, cl *release.Client, toolsDir string, k release.Component) error {
	if err := os.MkdirAll(toolsDir, 0o755); err != nil {
		return fmt.Errorf("tools: create tools dir: %w", err)
	}

	// Resolve the download plan up front so a manifest missing a required file
	// fails before we touch disk.
	var plan []kernelFile
	for key, local := range kernelFileLocalNames {
		if key == "dump" {
			continue // a debugging tool builds never use; see ResolveDump
		}
		a, ok := k.Files[key]
		if !ok {
			if optionalKernelFiles[key] {
				continue
			}
			return fmt.Errorf("tools: kernel manifest missing required file %q", key)
		}
		plan = append(plan, kernelFile{local: local, asset: a})
	}
	licenses, err := kernelLicenses(ctx, cl, k.Release)
	if err != nil {
		return err
	}
	if licenses != nil {
		plan = append(plan, *licenses)
	}

	// Download into a staging dir on the same filesystem, then promote only once
	// every artifact is verified, so a mid-download failure never leaves a
	// half-updated toolset with a stale version marker.
	staging, err := os.MkdirTemp(toolsDir, ".staging-*")
	if err != nil {
		return fmt.Errorf("tools: create staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()

	if err := downloadPlan(ctx, cl, staging, plan); err != nil {
		return err
	}
	if err := executableTools(staging); err != nil {
		return err
	}
	for _, f := range plan {
		dst := filepath.Join(toolsDir, f.local)
		_ = os.Remove(dst) // Windows rename fails when dst already exists.
		if err := os.Rename(filepath.Join(staging, f.local), dst); err != nil {
			return fmt.Errorf("tools: install kernel %s: %w", f.local, err)
		}
	}
	return SaveLocalVersion(toolsDir, k.Version)
}

// kernelLicenses resolves the kernel's license texts published with release,
// or nil for a release that publishes none (they were added in 2026-12) or an
// unknown release. A bad signature or an unreachable inventory is an error, as
// an unreachable kernel.img is: the previous toolset stays and the next fetch
// retries. With nil, a THIRD_PARTY_LICENSES already in the tools dir (from an
// earlier download, the macOS distribution or the WSL root filesystem) is kept:
// the kernel's vendored code changes rarely, and an older text is closer to
// right than none.
func kernelLicenses(ctx context.Context, cl *release.Client, rel string) (*kernelFile, error) {
	if rel == "" {
		return nil, nil
	}
	a, err := cl.InventoryAsset(ctx, rel, "releases/"+rel+"/kernel/"+kernelLicensesName)
	if errors.Is(err, release.ErrNotInInventory) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("tools: kernel license texts: %w", err)
	}
	return &kernelFile{local: kernelLicensesName, asset: a}, nil
}

func executableTools(dir string) error {
	for _, name := range []string{"mkfs", "dump"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); os.IsNotExist(err) && name == "dump" {
			continue
		}
		if err := os.Chmod(p, 0o755); err != nil {
			return fmt.Errorf("tools: executable %s: %w", name, err)
		}
	}
	return nil
}

// kernelFile is one toolset file to download and its local name.
type kernelFile struct {
	local string
	asset release.Asset
}

// downloadPlan fetches every planned file into dir. Files with the same
// SHA-256 (the published kernel.img and kernel-fc.img are one ELF) are
// downloaded once and linked; distinct files download in parallel.
func downloadPlan(ctx context.Context, cl *release.Client, dir string, plan []kernelFile) error {
	first := map[string]string{} // sha256 -> local name downloaded
	var unique []kernelFile
	var dupes []kernelFile
	for _, f := range plan {
		if _, seen := first[f.asset.SHA256]; seen {
			dupes = append(dupes, f)
			continue
		}
		first[f.asset.SHA256] = f.local
		unique = append(unique, f)
	}
	errs := make([]error, len(unique))
	var wg sync.WaitGroup
	for i, f := range unique {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := cl.DownloadArtifact(ctx, f.asset, filepath.Join(dir, f.local)); err != nil {
				errs[i] = fmt.Errorf("tools: download kernel %s: %w", f.local, err)
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, f := range dupes {
		src := filepath.Join(dir, first[f.asset.SHA256])
		dst := filepath.Join(dir, f.local)
		if os.Link(src, dst) == nil {
			continue
		}
		if err := copyRegular(src, dst); err != nil {
			return fmt.Errorf("tools: install kernel %s: %w", f.local, err)
		}
	}
	return nil
}

func copyRegular(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // staging path
	if err != nil {
		return err //nolint:wrapcheck // caller wraps
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644) //nolint:gosec // staging path
	if err != nil {
		return err //nolint:wrapcheck // caller wraps
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err //nolint:wrapcheck // caller wraps
	}
	return out.Close() //nolint:wrapcheck // caller wraps
}
