package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const inventoryKey = "releases/v1.2.0/kernel/THIRD_PARTY_LICENSES"

func inventoryFor(t *testing.T, version string, assets map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"version": version, "run_id": "9", "pipeline": 2, "assets": assets})
	require.NoError(t, err)
	return data
}

func licenseEntry(text string) map[string]any {
	sum := sha256.Sum256([]byte(text))
	return map[string]any{"sha256": hex.EncodeToString(sum[:]), "size": len(text)}
}

// inventoryOrigin serves releases/v1.2.0/inventory.json and its signature.
func inventoryOrigin(t *testing.T, s *testSigner, inv, sig []byte) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/v1.2.0/inventory.json":
			if inv == nil {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(inv)
		case "/releases/v1.2.0/inventory.json.minisig":
			_, _ = w.Write(sig)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	cl, err := NewClient(srv.URL, s.publicKey())
	require.NoError(t, err)
	cl.HTTP = srv.Client()
	return cl
}

func TestInventoryAssetResolvesASignedEntry(t *testing.T) {
	s := newTestSigner(t)
	inv := inventoryFor(t, "v1.2.0", map[string]any{inventoryKey: licenseEntry("texts\n")})
	cl := inventoryOrigin(t, s, inv, s.sign(inv, "candidate:9 version:v1.2.0"))
	a, err := cl.InventoryAsset(context.Background(), "v1.2.0", inventoryKey)
	require.NoError(t, err)
	assert.Equal(t, cl.BaseURL+"/"+inventoryKey, a.URL)
	assert.Equal(t, licenseEntry("texts\n")["sha256"], a.SHA256)
	assert.Equal(t, int64(6), a.Size)
}

func TestInventoryAssetOfAnOlderRelease(t *testing.T) {
	s := newTestSigner(t)
	inv := inventoryFor(t, "v1.2.0", map[string]any{"releases/v1.2.0/install.sh": licenseEntry("sh")})
	for name, cl := range map[string]*Client{
		"entry missing":     inventoryOrigin(t, s, inv, s.sign(inv, "candidate:9 version:v1.2.0")),
		"inventory missing": inventoryOrigin(t, s, nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := cl.InventoryAsset(context.Background(), "v1.2.0", inventoryKey)
			assert.ErrorIs(t, err, ErrNotInInventory)
		})
	}
}

func TestInventoryAssetRefusesWhatTheReleaseDidNotSign(t *testing.T) {
	s := newTestSigner(t)
	good := inventoryFor(t, "v1.2.0", map[string]any{inventoryKey: licenseEntry("texts\n")})
	other := inventoryFor(t, "v1.1.0", map[string]any{inventoryKey: licenseEntry("texts\n")})
	for name, c := range map[string]struct{ inv, sig []byte }{
		"another key":                 {good, newTestSigner(t).sign(good, "candidate:9 version:v1.2.0")},
		"tampered inventory":          {append(append([]byte{}, good...), ' '), s.sign(good, "candidate:9 version:v1.2.0")},
		"signed for another release":  {good, s.sign(good, "candidate:9 version:v1.1.0")},
		"a manifest signature":        {good, s.sign(good, "timestamp:1700000000")},
		"another release's inventory": {other, s.sign(other, "candidate:9 version:v1.2.0")},
		"bad digest":                  {inventoryFor(t, "v1.2.0", map[string]any{inventoryKey: map[string]any{"sha256": "ab", "size": 3}}), nil},
		"no size":                     {inventoryFor(t, "v1.2.0", map[string]any{inventoryKey: map[string]any{"sha256": licenseEntry("x")["sha256"]}}), nil},
		"huge size":                   {inventoryFor(t, "v1.2.0", map[string]any{inventoryKey: map[string]any{"sha256": licenseEntry("x")["sha256"], "size": 1 << 40}}), nil},
	} {
		t.Run(name, func(t *testing.T) {
			sig := c.sig
			if sig == nil {
				sig = s.sign(c.inv, "candidate:9 version:v1.2.0")
			}
			_, err := inventoryOrigin(t, s, c.inv, sig).InventoryAsset(context.Background(), "v1.2.0", inventoryKey)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrNotInInventory)
		})
	}
}

func TestInventoryAssetRefusesPathsOutsideTheRelease(t *testing.T) {
	cl := &Client{}
	for _, c := range []struct{ version, key string }{
		{"v1.2.0", "kernel/v0.2.1/kernel.img"},
		{"v1.2.0", "releases/v1.2.0/../v1.1.0/LICENSE"},
		{"v1.2.0", "releases/v1.2.1/LICENSE"},
		{"1.2.0", "releases/1.2.0/LICENSE"},
		{"v1.2.0-a/b", "releases/v1.2.0-a/b/LICENSE"},
	} {
		_, err := cl.InventoryAsset(context.Background(), c.version, c.key)
		assert.Error(t, err, "%s %s", c.version, c.key)
	}
}
