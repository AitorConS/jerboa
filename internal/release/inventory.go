package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrNotInInventory means a release's signed inventory does not list the
// requested file, or the release has no inventory. Releases published before
// a file was added to the inventory are the expected cause.
var ErrNotInInventory = errors.New("release: file not in the release inventory")

// maxInventoryText bounds a file fetched through the inventory. Only license
// texts are fetched this way; the largest is a few hundred KiB.
const maxInventoryText = 8 << 20

var (
	inventoryComment = regexp.MustCompile(`^candidate:[0-9A-Za-z_-]+ version:(\S+)$`)
	// releaseVersion is the form release.yml accepts (and install.sh checks);
	// it becomes a URL path segment.
	releaseVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
	sha256Hex      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// inventoryDoc is the part of releases/<version>/inventory.json the client
// reads. The release pipeline writes more fields; they are ignored.
type inventoryDoc struct {
	Version string `json:"version"`
	Assets  map[string]struct {
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	} `json:"assets"`
}

// ParseInventoryAsset returns the asset the inventory of version records under
// key. The caller has verified the inventory's signature.
func ParseInventoryAsset(data []byte, version, key, base string) (Asset, error) {
	var inv inventoryDoc
	if err := json.Unmarshal(data, &inv); err != nil {
		return Asset{}, fmt.Errorf("release: parse inventory: %w", err)
	}
	// The signature covers the document, not the URL it came from: another
	// release's inventory must not be accepted under this one.
	if inv.Version != version {
		return Asset{}, fmt.Errorf("release: inventory is for %q, want %q", inv.Version, version)
	}
	a, ok := inv.Assets[key]
	if !ok {
		return Asset{}, fmt.Errorf("%w: %s", ErrNotInInventory, key)
	}
	if !sha256Hex.MatchString(a.SHA256) || a.Size <= 0 || a.Size > maxInventoryText {
		return Asset{}, fmt.Errorf("release: inventory entry %s has an invalid sha256 or size", key)
	}
	return Asset{URL: strings.TrimRight(base, "/") + "/" + key, SHA256: a.SHA256, Size: a.Size}, nil
}

// InventoryAsset fetches releases/<version>/inventory.json, verifies its
// signature and that it was signed for version, and returns the download of the
// file it records under key (a path under releases/<version>/). The release
// pipeline signs that inventory when it assembles the candidate and publishes
// it with the release; it covers files the manifest cannot name, because
// released clients reject unknown manifest fields.
func (c *Client) InventoryAsset(ctx context.Context, version, key string) (Asset, error) {
	if !releaseVersion.MatchString(version) {
		return Asset{}, fmt.Errorf("release: invalid release version %q", version)
	}
	prefix := "releases/" + version + "/"
	if !strings.HasPrefix(key, prefix) || strings.Contains(key, "..") {
		return Asset{}, fmt.Errorf("release: %s is not a file of release %s", key, version)
	}
	url := c.base() + "/" + prefix + "inventory.json"
	data, err := c.get(ctx, url)
	if errors.Is(err, ErrChannelNotPublished) {
		return Asset{}, fmt.Errorf("%w: %s has no inventory", ErrNotInInventory, version)
	}
	if err != nil {
		return Asset{}, fmt.Errorf("release: fetch inventory %s: %w", version, err)
	}
	sig, err := c.get(ctx, url+".minisig")
	if err != nil {
		return Asset{}, fmt.Errorf("release: fetch inventory %s signature: %w", version, err)
	}
	comment, err := c.Pub.VerifyComment(data, sig)
	if err != nil {
		return Asset{}, err
	}
	// The same key signs manifests, toolsets and the package index; only a
	// release inventory says "candidate:<run> version:<version>".
	if m := inventoryComment.FindStringSubmatch(comment); m == nil || m[1] != version {
		return Asset{}, fmt.Errorf("release: %s inventory signature is not for release %s", version, version)
	}
	return ParseInventoryAsset(data, version, key, c.base())
}
