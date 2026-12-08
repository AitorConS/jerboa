package image

import (
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A tag file name stays one name inside the tags directory whatever the
// reference holds, reads back to that reference, and on Windows carries no
// colon (which would name an alternate data stream there).
func FuzzTagFileName(f *testing.F) {
	for _, seed := range []string{"web:latest", "registry.example:5000/team/web:v1", "../../x", `a\b:c`, "a%3Ab", ":", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, ref string) {
		name := tagFileName(ref)
		back, err := url.PathUnescape(name)
		if err != nil || back != ref {
			t.Fatalf("tagFileName(%q) = %q reads back as %q, %v", ref, name, back, err)
		}
		if strings.ContainsAny(name, `/\`) {
			t.Fatalf("tagFileName(%q) = %q leaves the tags directory", ref, name)
		}
		if runtime.GOOS == "windows" && strings.Contains(name, ":") {
			t.Fatalf("tagFileName(%q) = %q holds a colon on Windows", ref, name)
		}
		dir := filepath.Join("img", "tags")
		if got := filepath.Dir(tagManifestPath("img", ref)); got != dir {
			t.Fatalf("tagManifestPath(%q) lands in %q, want %q", ref, got, dir)
		}
	})
}
