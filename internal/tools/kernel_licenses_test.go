package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/AitorConS/jerboa/internal/release"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const licensesText = "lwIP, ACPICA and Mbed TLS license texts\n"

// licensedOrigin is a kernel origin that also publishes the release's signed
// inventory and the kernel license texts it records.
func licensedOrigin(t *testing.T, rel string) (*kernelOrigin, *release.Client, *minisignKey) {
	t.Helper()
	o := newKernelOrigin(t, "v0.3.0")
	key := newMinisignKey(t)
	sum := sha256.Sum256([]byte(licensesText))
	inv, err := json.Marshal(map[string]any{"version": rel, "run_id": "1", "assets": map[string]any{
		"releases/" + rel + "/kernel/THIRD_PARTY_LICENSES": map[string]any{
			"sha256": hex.EncodeToString(sum[:]), "size": len(licensesText)}}})
	require.NoError(t, err)
	o.bodies["inventory.json"] = string(inv)
	o.bodies["inventory.json.minisig"] = string(key.signComment(inv, "candidate:1 version:"+rel))
	o.bodies[kernelLicensesName] = licensesText
	pub, err := release.ParsePublicKey(key.public())
	require.NoError(t, err)
	return o, &release.Client{BaseURL: o.srv.URL, Pub: pub, HTTP: o.srv.Client()}, key
}

// kernelOf is the origin's kernel component as a stable manifest of rel names it.
func kernelOf(o *kernelOrigin, rel string) release.Component {
	k := o.component("v0.3.0")
	for _, name := range []string{"inventory.json", "inventory.json.minisig", kernelLicensesName} {
		delete(k.Files, name)
	}
	k.Release = rel
	return k
}

func TestKernelDownloadInstallsTheLicenseTexts(t *testing.T) {
	o, cl, _ := licensedOrigin(t, "v1.2.0")
	dir := t.TempDir()
	require.NoError(t, installKernelFiles(context.Background(), cl, dir, kernelOf(o, "v1.2.0")))
	got, err := os.ReadFile(filepath.Join(dir, kernelLicensesName))
	require.NoError(t, err)
	assert.Equal(t, licensesText, string(got))
	requireToolset(t, dir, "v0.3.0")
}

func TestKernelDownloadOfAnOlderReleaseHasNoLicenseTexts(t *testing.T) {
	o, cl, _ := licensedOrigin(t, "v1.2.0")
	delete(o.bodies, "inventory.json")
	dir := t.TempDir()
	require.NoError(t, installKernelFiles(context.Background(), cl, dir, kernelOf(o, "v1.2.0")))
	assert.NoFileExists(t, filepath.Join(dir, kernelLicensesName))
	requireToolset(t, dir, "v0.3.0")
}

// A license file that does not match the signed inventory, or an inventory
// that is not signed for this release, fails the whole install: nothing is
// replaced, as for any other toolset file.
func TestKernelDownloadRefusesUnverifiedLicenseTexts(t *testing.T) {
	for name, spoil := range map[string]func(o *kernelOrigin, key *minisignKey){
		"tampered text": func(o *kernelOrigin, _ *minisignKey) { o.bodies[kernelLicensesName] = "other texts!!\n" },
		"bad signature": func(o *kernelOrigin, _ *minisignKey) {
			o.bodies["inventory.json.minisig"] = string(newMinisignKey(t).signComment([]byte(o.bodies["inventory.json"]), "candidate:1 version:v1.2.0"))
		},
		"another release's signature": func(o *kernelOrigin, key *minisignKey) {
			o.bodies["inventory.json.minisig"] = string(key.signComment([]byte(o.bodies["inventory.json"]), "candidate:1 version:v1.1.0"))
		},
		"a toolset signature": func(o *kernelOrigin, key *minisignKey) {
			o.bodies["inventory.json.minisig"] = string(key.signComment([]byte(o.bodies["inventory.json"]), "t"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			o, cl, key := licensedOrigin(t, "v1.2.0")
			spoil(o, key)
			dir := installed(t, "v0.2.0")
			require.Error(t, installKernelFiles(context.Background(), cl, dir, kernelOf(o, "v1.2.0")))
			requireToolset(t, dir, "v0.2.0")
			assert.NoFileExists(t, filepath.Join(dir, kernelLicensesName))
		})
	}
}

// An unreachable inventory is not an absent one: the install fails like any
// other unreachable toolset file and leaves the previous toolset in place.
func TestKernelDownloadFailsWhenTheInventoryIsUnreachable(t *testing.T) {
	o, cl, _ := licensedOrigin(t, "v1.2.0")
	o.serve["inventory.json"] = func(w http.ResponseWriter, _ string) { w.WriteHeader(http.StatusBadGateway) }
	dir := installed(t, "v0.2.0")
	err := installKernelFiles(context.Background(), cl, dir, kernelOf(o, "v1.2.0"))
	require.ErrorContains(t, err, "kernel license texts")
	requireToolset(t, dir, "v0.2.0")
}

// A release without the texts keeps the ones already next to the kernel.
func TestKernelDownloadOfAnOlderReleaseKeepsExistingTexts(t *testing.T) {
	o, cl, _ := licensedOrigin(t, "v1.2.0")
	delete(o.bodies, "inventory.json")
	dir := installed(t, "v0.2.0")
	require.NoError(t, os.WriteFile(filepath.Join(dir, kernelLicensesName), []byte("earlier texts\n"), 0o644))
	require.NoError(t, installKernelFiles(context.Background(), cl, dir, kernelOf(o, "v1.2.0")))
	requireToolset(t, dir, "v0.3.0")
	got, err := os.ReadFile(filepath.Join(dir, kernelLicensesName))
	require.NoError(t, err)
	assert.Equal(t, "earlier texts\n", string(got))
}
