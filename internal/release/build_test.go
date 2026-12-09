package release

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildManifest(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
		return p
	}
	cliWin := write("jerboa-windows-amd64.exe", "WINDOWS-CLI")
	cliLin := write("jerboa-linux-amd64", "LINUX-CLI")
	kx86 := write("jerboa-kernel-0.2.0-x86_64.boot", "KERNEL-X86")
	karm := write("jerboa-kernel-0.2.0-aarch64.boot", "KERNEL-ARM")
	spark := write("spark-0.1.0-linux-amd64.tar.gz", "SPARK")
	burrow := write("burrow-0.2.0-linux-x86_64", "BURROW")

	spec := Spec{
		Channel: "stable",
		Base:    "https://releases.jerboa.dev/",
		Components: map[string]SpecComponent{
			"cli": {Version: "v0.4.0", Platforms: map[string]string{
				"windows-amd64": cliWin,
				"linux-amd64":   cliLin,
			}},
			ComponentSpark: {Version: "v0.1.0", Platforms: map[string]string{"linux-amd64": spark}},
			ComponentKernel: {Version: "v0.2.0", Files: map[string]string{
				"x86_64":  kx86,
				"aarch64": karm,
			}},
			ComponentBurrow: {Version: "v0.2.0", Platforms: map[string]string{"linux-amd64": burrow}},
		},
	}

	m, err := BuildManifest(spec)
	require.NoError(t, err)

	// The generated manifest must pass the same validation clients apply.
	raw, err := m.Marshal()
	require.NoError(t, err)
	parsed, err := ParseManifest(raw)
	require.NoError(t, err)

	cli, _ := parsed.Component(ComponentCLI)
	win, err := cli.Asset("windows", "amd64")
	require.NoError(t, err)
	assert.Equal(t, "https://releases.jerboa.dev/cli/v0.4.0/jerboa-windows-amd64.exe", win.URL)
	assert.NotEmpty(t, win.SHA256)
	assert.Equal(t, int64(len("WINDOWS-CLI")), win.Size)

	kern, ok := parsed.Component(ComponentKernel)
	require.True(t, ok)
	assert.Equal(t, "https://releases.jerboa.dev/kernel/v0.2.0/jerboa-kernel-0.2.0-x86_64.boot", kern.Files["x86_64"].URL)
	assert.Equal(t, "https://releases.jerboa.dev/kernel/v0.2.0/jerboa-kernel-0.2.0-aarch64.boot", kern.Files["aarch64"].URL)
	assert.Equal(t, int64(len("KERNEL-ARM")), kern.Files["aarch64"].Size)

	sp, ok := parsed.Component(ComponentSpark)
	require.True(t, ok)
	sa, err := sp.Asset("linux", "amd64")
	require.NoError(t, err)
	assert.Equal(t, "https://releases.jerboa.dev/spark/v0.1.0/spark-0.1.0-linux-amd64.tar.gz", sa.URL)

	bw, ok := parsed.Component(ComponentBurrow)
	require.True(t, ok)
	ba, err := bw.Asset("linux", "amd64")
	require.NoError(t, err)
	assert.Equal(t, "https://releases.jerboa.dev/burrow/v0.2.0/burrow-0.2.0-linux-x86_64", ba.URL)

	_, ok = parsed.Component("distro")
	assert.False(t, ok, "a 0.1.x release ships no WSL distro")
}

// The stable channel still serves the last manifest of the C-kernel line
// (v0.64.0) until the first 0.1.x release is promoted over it, so a client of
// this version must keep parsing it: an inline distro and a kernel of named
// files. Parsing it is what lets `jerboa version` and the promotion's
// downgrade check read it.
func TestParseManifestBeforeRestart(t *testing.T) {
	raw := []byte(`{"channel":"stable","generated":"2026-12-04T15:56:42Z","components":{
		"cli":{"version":"v0.64.0","platforms":{"linux-amd64":{"url":"https://releases.jerboa.dev/cli/v0.64.0/jerboa-linux-amd64","sha256":"ab","size":1}}},
		"daemon":{"version":"v0.64.0","platforms":{"linux-amd64":{"url":"https://releases.jerboa.dev/daemon/v0.64.0/jerboad-linux-amd64","sha256":"ab","size":1}},"min_cli":"v0.60.0","proto":3},
		"distro":{"version":"v0.64.0","url":"https://releases.jerboa.dev/distro/v0.64.0/jerboa-rootfs-amd64.tar.gz","sha256":"ab","size":1,"kernel":"v0.2.6"},
		"kernel":{"version":"v0.2.6","files":{"kernel.img":{"url":"https://releases.jerboa.dev/kernel/v0.2.6/kernel.img","sha256":"ab","size":1}}}
	}}`)
	m, err := ParseManifest(raw)
	require.NoError(t, err)
	cli, ok := m.Component(ComponentCLI)
	require.True(t, ok)
	assert.Equal(t, "v0.64.0", cli.Version)
	kern, ok := m.Component(ComponentKernel)
	require.True(t, ok)
	assert.Contains(t, kern.Files, "kernel.img")
}

func TestBuildManifestMissingFile(t *testing.T) {
	spec := Spec{
		Channel:    "stable",
		Base:       "https://x",
		Components: map[string]SpecComponent{"cli": {Version: "v1", File: "/does/not/exist"}},
	}
	_, err := BuildManifest(spec)
	assert.Error(t, err)
}
