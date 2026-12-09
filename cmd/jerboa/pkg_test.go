//go:build linux

package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	pkg "github.com/AitorConS/jerboa/internal/package"
)

func createTestPackageArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	pr, pw := io.Pipe()
	gw := gzip.NewWriter(pw)
	tw := tar.NewWriter(gw)

	go func() {
		for name, content := range files {
			hdr := &tar.Header{
				Name: name,
				Mode: 0o644,
				Size: int64(len(content)),
			}
			_ = tw.WriteHeader(hdr)
			_, _ = tw.Write([]byte(content))
		}
		_ = tw.Close()
		_ = gw.Close()
		_ = pw.Close()
	}()

	buf, err := io.ReadAll(pr)
	require.NoError(t, err)
	return buf
}

func startPkgServer(t *testing.T) (*httptest.Server, func(idx pkg.Index, archives map[string][]byte)) {
	t.Helper()
	// A self-hosted runner may have legacy packages in the real user store.
	// Every HTTP fixture must use its own download cache and package metadata.
	originalStore := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = originalStore })
	mux := http.NewServeMux()
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	origURL := pkg.IndexURL
	pkg.IndexURL = ts.URL + "/packages.json"
	t.Cleanup(func() { pkg.IndexURL = origURL })

	configure := func(idx pkg.Index, archives map[string][]byte) {
		for name, versions := range idx.Packages {
			for i := range versions {
				versions[i].Platform = "linux/" + pkg.ArchSlug()
				// A downloadable entry names its archive's digest and size,
				// as the published index does.
				if u, err := url.Parse(versions[i].URL); err == nil && versions[i].SHA256 == "" {
					if data, ok := archives[u.Path]; ok {
						sum := sha256.Sum256(data)
						versions[i].SHA256 = hex.EncodeToString(sum[:])
						versions[i].Size = int64(len(data))
					}
				}
			}
			idx.Packages[name] = versions
		}
		idxData, err := json.Marshal(idx)
		require.NoError(t, err)

		mux.HandleFunc("/packages.json", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(idxData)
		})
		for path, data := range archives {
			mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/gzip")
				_, _ = w.Write(data)
			})
		}
	}

	return ts, configure
}

func TestPkg_Search(t *testing.T) {
	_, configure := startPkgServer(t)

	configure(pkg.Index{
		Packages: map[string][]pkg.Package{
			"hellopkg": {
				{Name: "hellopkg", Version: "1.0.0", Description: "A test package", Runtime: "test"},
			},
		},
	}, nil)

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "pkg", "search", "hello", "--source", "jerboa")
	require.Contains(t, out, "hellopkg")
}

func TestPkg_Search_JSON(t *testing.T) {
	_, configure := startPkgServer(t)

	configure(pkg.Index{
		Packages: map[string][]pkg.Package{
			"hellopkg": {
				{Name: "hellopkg", Version: "1.0.0", Description: "A test package", Runtime: "test"},
			},
		},
	}, nil)

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "--output", "json", "pkg", "search", "hello", "--source", "jerboa")
	require.Contains(t, out, "hellopkg")
}

func TestPkg_Search_NoResults(t *testing.T) {
	_, configure := startPkgServer(t)

	configure(pkg.Index{Packages: map[string][]pkg.Package{}}, nil)

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "pkg", "search", "nonexistent", "--source", "jerboa")
	require.Contains(t, out, "No packages found")
}

func TestPkg_GetAndListAndRemove(t *testing.T) {
	archiveData := createTestPackageArchive(t, map[string]string{
		"bin/app":    "binary content here",
		"lib/lib.so": "shared lib content",
	})

	ts, configure := startPkgServer(t)

	configure(pkg.Index{
		Packages: map[string][]pkg.Package{
			"hellopkg": {
				{
					Name:        "hellopkg",
					Version:     "1.0.0",
					Description: "A test package",
					Runtime:     "test",
					Size:        int64(len(archiveData)),
					URL:         ts.URL + "/hellopkg-1.0.0.tar.gz",
				},
			},
		},
	}, map[string][]byte{
		"/hellopkg-1.0.0.tar.gz": archiveData,
	})

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "pkg", "get", "hellopkg", "--source", "jerboa")
	require.Contains(t, out, "hellopkg")

	out = execRoot(t, socketPath, storePath, "pkg", "list", "--source", "jerboa")
	require.Contains(t, out, "hellopkg")

	out = execRoot(t, socketPath, storePath, "pkg", "remove", "hellopkg", "--source", "jerboa")
	require.Contains(t, out, "Removed all versions")
}

func TestPkg_Get_SpecificVersion(t *testing.T) {
	archiveData := createTestPackageArchive(t, map[string]string{
		"README.md": "hello world",
	})

	ts, configure := startPkgServer(t)

	configure(pkg.Index{
		Packages: map[string][]pkg.Package{
			"verpkg": {
				{
					Name:        "verpkg",
					Version:     "2.0.0",
					Description: "Version two",
					Runtime:     "test",
					Size:        int64(len(archiveData)),
					URL:         ts.URL + "/v2.tar.gz",
				},
				{
					Name:        "verpkg",
					Version:     "1.0.0",
					Description: "Version one",
					Runtime:     "test",
					Size:        int64(len(archiveData)),
					URL:         ts.URL + "/v1.tar.gz",
				},
			},
		},
	}, map[string][]byte{
		"/v2.tar.gz": archiveData,
		"/v1.tar.gz": archiveData,
	})

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "pkg", "get", "verpkg:1.0.0", "--source", "jerboa")
	require.Contains(t, out, "1.0.0")

	out = execRoot(t, socketPath, storePath, "pkg", "remove", "verpkg:1.0.0", "--source", "jerboa")
	require.Contains(t, out, "1.0.0")
}

func TestPkg_RemoveAllVersions(t *testing.T) {
	archiveData := createTestPackageArchive(t, map[string]string{"f.txt": "data"})

	ts, configure := startPkgServer(t)

	configure(pkg.Index{
		Packages: map[string][]pkg.Package{
			"multiver": {
				{
					Name: "multiver", Version: "3.0.0", Runtime: "test",
					Size: int64(len(archiveData)), URL: ts.URL + "/3.0.0.tar.gz",
				},
				{
					Name: "multiver", Version: "2.0.0", Runtime: "test",
					Size: int64(len(archiveData)), URL: ts.URL + "/2.0.0.tar.gz",
				},
			},
		},
	}, map[string][]byte{
		"/3.0.0.tar.gz": archiveData,
		"/2.0.0.tar.gz": archiveData,
	})

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	execRoot(t, socketPath, storePath, "pkg", "get", "multiver:3.0.0", "--source", "jerboa")
	execRoot(t, socketPath, storePath, "pkg", "get", "multiver:2.0.0", "--source", "jerboa")

	out := execRoot(t, socketPath, storePath, "pkg", "list", "--source", "jerboa")
	require.Contains(t, out, "multiver")

	out = execRoot(t, socketPath, storePath, "pkg", "remove", "multiver", "--source", "jerboa")
	require.Contains(t, out, "Removed all versions")
}

func TestPkg_Get_NotFound(t *testing.T) {
	_, configure := startPkgServer(t)

	configure(pkg.Index{Packages: map[string][]pkg.Package{}}, nil)

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	msg := execRootExpectError(t, socketPath, storePath, "pkg", "get", "nonexistent", "--source", "jerboa")
	require.Contains(t, msg, "not found")
}

func TestPkg_List_Empty(t *testing.T) {
	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "pkg", "list", "--source", "jerboa")
	require.Contains(t, out, "No jerboa packages installed")
}

func TestParsePkgRef(t *testing.T) {
	cases := []struct {
		ref     string
		name    string
		version string
	}{
		{"node", "node", ""},
		{"node:20", "node", "20"},
		{"node:20.11.0", "node", "20.11.0"},
		{"my-pkg:v1", "my-pkg", "v1"},
	}
	for _, tc := range cases {
		name, version := parsePkgRef(tc.ref)
		require.Equal(t, tc.name, name, "parsePkgRef(%q) name", tc.ref)
		require.Equal(t, tc.version, version, "parsePkgRef(%q) version", tc.ref)
	}
}

func TestPkgCreateCmd(t *testing.T) {
	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	binaryPath := filepath.Join(t.TempDir(), "myapp")
	require.NoError(t, os.WriteFile(binaryPath, validPackageELF(), 0o755))

	out := execRoot(t, socketPath, storePath, "pkg", "create", "myapp:1.0.0", binaryPath, "--description", "My test app")
	require.Contains(t, out, "myapp:1.0.0")
	require.Contains(t, out, "created")

	out = execRoot(t, socketPath, storePath, "pkg", "list", "--source", "jerboa")
	require.Contains(t, out, "myapp")
}

func TestPkgCreateCmd_DefaultVersion(t *testing.T) {
	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	binaryPath := filepath.Join(t.TempDir(), "myapp2")
	require.NoError(t, os.WriteFile(binaryPath, validPackageELF(), 0o755))

	out := execRoot(t, socketPath, storePath, "pkg", "create", "myapp2", binaryPath)
	require.Contains(t, out, "myapp2:1.0.0")
}

func TestPkgCreateCmd_NotFound(t *testing.T) {
	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	msg := execRootExpectError(t, socketPath, storePath, "pkg", "create", "bad:1.0.0", "/nonexistent/binary")
	require.Contains(t, msg, "binary not found")
}

func TestPkgFromDockerCmd_ShellLauncher(t *testing.T) {
	// Without --file, from-docker derives the program from the image's
	// Entrypoint/Cmd, which needs a working Docker daemon.
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker daemon not available")
	}
	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	// busybox's Cmd is ["sh"]: a shell launcher, which must be rejected with
	// an explanation instead of packaging the shell itself.
	msg := execRootExpectError(t, socketPath, storePath, "pkg", "from-docker", "testpkg:1.0.0", "busybox:latest")
	require.Contains(t, msg, "shell launcher")
}

func TestPkgPushCmd_NoVersion(t *testing.T) {
	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	msg := execRootExpectError(t, socketPath, storePath, "pkg", "push", "node", "http://localhost:5000")
	require.Contains(t, msg, "version is required")
}

func TestPkgPushCmd_NotFound(t *testing.T) {
	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	msg := execRootExpectError(t, socketPath, storePath, "pkg", "push", "node:20", "http://localhost:5000")
	require.Contains(t, msg, "not found locally")
}

func TestPkg_Get_AlreadyDownloaded(t *testing.T) {
	archiveData := createTestPackageArchive(t, map[string]string{
		"app": "binary",
	})

	ts, configure := startPkgServer(t)

	configure(pkg.Index{
		Packages: map[string][]pkg.Package{
			"cachedpkg": {
				{
					Name:    "cachedpkg",
					Version: "1.0.0",
					URL:     ts.URL + "/cachedpkg-1.0.0.tar.gz",
					Size:    int64(len(archiveData)),
				},
			},
		},
	}, map[string][]byte{
		"/cachedpkg-1.0.0.tar.gz": archiveData,
	})

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "pkg", "get", "cachedpkg", "--source", "jerboa")
	require.Contains(t, out, "cachedpkg")

	out = execRoot(t, socketPath, storePath, "pkg", "get", "cachedpkg", "--source", "jerboa")
	require.Contains(t, out, "installed")
}

func TestPkg_Get_LatestVersion(t *testing.T) {
	archiveData := createTestPackageArchive(t, map[string]string{"app": "latest binary"})

	ts, configure := startPkgServer(t)

	configure(pkg.Index{
		Packages: map[string][]pkg.Package{
			"latestpkg": {
				{Name: "latestpkg", Version: "2.0.0", Description: "Latest", Runtime: "go", Size: int64(len(archiveData)), URL: ts.URL + "/latest-2.tar.gz"},
				{Name: "latestpkg", Version: "1.0.0", Description: "Old", Runtime: "go", Size: int64(len(archiveData)), URL: ts.URL + "/latest-1.tar.gz"},
			},
		},
	}, map[string][]byte{
		"/latest-2.tar.gz": archiveData,
		"/latest-1.tar.gz": archiveData,
	})

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "pkg", "get", "latestpkg", "--source", "jerboa")
	require.Contains(t, out, "2.0.0")
}

func TestPkg_Get_VersionNotFound(t *testing.T) {
	_, configure := startPkgServer(t)

	configure(pkg.Index{
		Packages: map[string][]pkg.Package{
			"node": {{Name: "node", Version: "20.0.0"}},
		},
	}, nil)

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	msg := execRootExpectError(t, socketPath, storePath, "pkg", "get", "node:99.0.0", "--source", "jerboa")
	require.Contains(t, msg, "not found")
}

func TestPkg_Remove_SpecificVersion(t *testing.T) {
	archiveData := createTestPackageArchive(t, map[string]string{"f.txt": "data"})

	ts, configure := startPkgServer(t)

	configure(pkg.Index{
		Packages: map[string][]pkg.Package{
			"rmver": {
				{Name: "rmver", Version: "2.0.0", Size: int64(len(archiveData)), URL: ts.URL + "/rmver-2.tar.gz"},
				{Name: "rmver", Version: "1.0.0", Size: int64(len(archiveData)), URL: ts.URL + "/rmver-1.tar.gz"},
			},
		},
	}, map[string][]byte{
		"/rmver-2.tar.gz": archiveData,
		"/rmver-1.tar.gz": archiveData,
	})

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	execRoot(t, socketPath, storePath, "pkg", "get", "rmver:2.0.0", "--source", "jerboa")
	execRoot(t, socketPath, storePath, "pkg", "get", "rmver:1.0.0", "--source", "jerboa")

	out := execRoot(t, socketPath, storePath, "pkg", "list", "--source", "jerboa")
	require.Contains(t, out, "rmver")

	out = execRoot(t, socketPath, storePath, "pkg", "remove", "rmver:1.0.0", "--source", "jerboa")
	require.Contains(t, out, "1.0.0")

	out = execRoot(t, socketPath, storePath, "pkg", "list", "--source", "jerboa")
	require.Contains(t, out, "2.0.0")
}

func TestPkgCreateCmd_WithLibs(t *testing.T) {
	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	binaryPath := filepath.Join(t.TempDir(), "myapp")
	require.NoError(t, os.WriteFile(binaryPath, validPackageELF(), 0o755))

	libPath := filepath.Join(t.TempDir(), "libmyapp.so")
	require.NoError(t, os.WriteFile(libPath, []byte("lib content"), 0o644))

	out := execRoot(t, socketPath, storePath, "pkg", "create", "libpkg:1.0.0", binaryPath, "--libs", libPath, "--description", "With libs", "--runtime", "go")
	require.Contains(t, out, "libpkg:1.0.0")
	require.Contains(t, out, "created")

	out = execRoot(t, socketPath, storePath, "pkg", "list", "--source", "jerboa")
	require.Contains(t, out, "libpkg")
}

func TestPkgCreateCmd_Duplicate(t *testing.T) {
	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	binaryPath := filepath.Join(t.TempDir(), "dupapp")
	require.NoError(t, os.WriteFile(binaryPath, validPackageELF(), 0o755))

	execRoot(t, socketPath, storePath, "pkg", "create", "duppkg:1.0.0", binaryPath)

	msg := execRootExpectError(t, socketPath, storePath, "pkg", "create", "duppkg:1.0.0", binaryPath)
	require.Contains(t, msg, "already exists")
}

func TestPkgListCmd_JSON(t *testing.T) {
	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })

	store, err := pkg.NewStore(pkgStoreDir)
	require.NoError(t, err)
	require.NoError(t, store.SaveMeta(pkg.Package{Name: "jsonpkg", Version: "3.0.0", Description: "JSON test", Runtime: "python", SHA256: "abc123", Size: 1024}))

	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "pkg", "list", "--output-json", "--source", "jerboa")
	require.Contains(t, out, "jsonpkg")
	require.Contains(t, out, "3.0.0")
}

func setupOpsServer(t *testing.T) (*httptest.Server, func(list pkg.OpsPackageList, archives map[string][]byte)) {
	t.Helper()
	mux := http.NewServeMux()
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	origManifestURL := pkg.OpsPackageManifestURL
	pkg.OpsPackageManifestURL = ts.URL + "/manifest.json"
	t.Cleanup(func() { pkg.OpsPackageManifestURL = origManifestURL })

	origBaseURL := pkg.OpsPackageBaseURL
	pkg.OpsPackageBaseURL = ts.URL
	t.Cleanup(func() { pkg.OpsPackageBaseURL = origBaseURL })

	configure := func(list pkg.OpsPackageList, archives map[string][]byte) {
		idxData, err := json.Marshal(list)
		require.NoError(t, err)

		mux.HandleFunc("/manifest.json", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(len(idxData)))
			_, _ = w.Write(idxData)
		})
		for path, data := range archives {
			mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/gzip")
				_, _ = w.Write(data)
			})
		}
	}

	return ts, configure
}

func withOpsStoreDir(t *testing.T) {
	t.Helper()
	origDir := opsPkgStoreDir
	opsPkgStoreDir = t.TempDir()
	t.Cleanup(func() { opsPkgStoreDir = origDir })
}

func createOpsTestArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	pr, pw := io.Pipe()
	gw := gzip.NewWriter(pw)
	tw := tar.NewWriter(gw)

	go func() {
		for name, content := range files {
			mode := int64(0o644)
			if name == "node" {
				mode = 0o755
			}
			hdr := &tar.Header{
				Name: name,
				Mode: mode,
				Size: int64(len(content)),
			}
			_ = tw.WriteHeader(hdr)
			_, _ = tw.Write([]byte(content))
		}
		_ = tw.Close()
		_ = gw.Close()
		_ = pw.Close()
	}()

	buf, err := io.ReadAll(pr)
	require.NoError(t, err)
	return buf
}

func TestPkgListOps_Empty(t *testing.T) {
	withOpsStoreDir(t)
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "pkg", "list", "--source", "ops")
	require.Contains(t, out, "No ops packages installed")
}

func TestPkgGetOps_AndList(t *testing.T) {
	archiveData := createOpsTestArchive(t, map[string]string{
		"node": "fake elf binary",
	})

	ts, configure := setupOpsServer(t)
	_ = ts

	h := sha256.Sum256(archiveData)
	sha := hex.EncodeToString(h[:])

	configure(pkg.OpsPackageList{
		Version: 1,
		Packages: []pkg.OpsPackage{
			{Name: "node", Version: "v16.5.0", Namespace: "eyberg", Language: "node", SHA256: sha},
		},
	}, map[string][]byte{
		"/eyberg/node/v16.5.0.tar.gz": archiveData,
	})

	withOpsStoreDir(t)
	_, socketPath := startDaemon(t)
	vmStorePath := t.TempDir()

	out := execRoot(t, socketPath, vmStorePath, "pkg", "get", "eyberg/node:v16.5.0", "--source", "ops")
	require.Contains(t, out, "node")
	require.Contains(t, out, "installed")

	out = execRoot(t, socketPath, vmStorePath, "pkg", "list", "--source", "ops")
	require.Contains(t, out, "eyberg")
	require.Contains(t, out, "node")
}

func TestPkgSearchOps(t *testing.T) {
	_, configure := setupOpsServer(t)

	configure(pkg.OpsPackageList{
		Version: 1,
		Packages: []pkg.OpsPackage{
			{Name: "node", Version: "v16.5.0", Namespace: "eyberg", Language: "node"},
			{Name: "python", Version: "3.12", Namespace: "eyberg", Language: "python"},
		},
	}, nil)

	withOpsStoreDir(t)
	_, socketPath := startDaemon(t)
	vmStorePath := t.TempDir()

	out := execRoot(t, socketPath, vmStorePath, "pkg", "search", "node", "--source", "ops")
	require.Contains(t, out, "node")
}

// The ops manifest is downloaded unsigned: its fields reach the terminal
// without control sequences, and JSON output still carries them as given.
func TestPkgSearchOps_SanitizesManifest(t *testing.T) {
	_, configure := setupOpsServer(t)
	configure(pkg.OpsPackageList{
		Version: 1,
		Packages: []pkg.OpsPackage{
			{Name: "node\x1b[2J", Version: "v1\a", Namespace: "eyberg", Language: "node", Description: "fast\x1b]52;c;ZXZpbA==\x07 \u009b31m\nruntime\tok"},
		},
	}, nil)

	withOpsStoreDir(t)
	_, socketPath := startDaemon(t)
	vmStorePath := t.TempDir()

	out := execRoot(t, socketPath, vmStorePath, "pkg", "search", "node", "--source", "ops")
	for _, c := range out {
		require.False(t, (c < 0x20 && c != '\n') || c == 0x7f || (c >= 0x80 && c <= 0x9f), "control character %q in %q", c, out)
	}
	require.Contains(t, out, "fast 31m runtime ok")
	require.Equal(t, 2, strings.Count(out, "\n"), "a field must not add lines")

	out = execRoot(t, socketPath, vmStorePath, "pkg", "search", "node", "--source", "ops", "--output-json")
	require.Contains(t, out, `\u001b[2J`)
}

func TestPkgSearchOps_NoResults(t *testing.T) {
	_, configure := setupOpsServer(t)

	configure(pkg.OpsPackageList{
		Version:  1,
		Packages: []pkg.OpsPackage{},
	}, nil)

	withOpsStoreDir(t)
	_, socketPath := startDaemon(t)
	vmStorePath := t.TempDir()

	out := execRoot(t, socketPath, vmStorePath, "pkg", "search", "nonexistent", "--source", "ops")
	require.Contains(t, out, "No ops packages found")
}

func TestPkgRemoveOps(t *testing.T) {
	archiveData := createOpsTestArchive(t, map[string]string{
		"node": "fake elf binary",
	})

	ts, configure := setupOpsServer(t)
	_ = ts

	h := sha256.Sum256(archiveData)
	sha := hex.EncodeToString(h[:])

	configure(pkg.OpsPackageList{
		Version: 1,
		Packages: []pkg.OpsPackage{
			{Name: "node", Version: "v16.5.0", Namespace: "eyberg", Language: "node", SHA256: sha},
		},
	}, map[string][]byte{
		"/eyberg/node/v16.5.0.tar.gz": archiveData,
	})

	withOpsStoreDir(t)
	_, socketPath := startDaemon(t)
	vmStorePath := t.TempDir()

	execRoot(t, socketPath, vmStorePath, "pkg", "get", "eyberg/node:v16.5.0", "--source", "ops")

	out := execRoot(t, socketPath, vmStorePath, "pkg", "remove", "eyberg/node:v16.5.0", "--source", "ops")
	require.Contains(t, out, "Removed")
}

func TestPkgGetOps_AlreadyDownloaded(t *testing.T) {
	archiveData := createOpsTestArchive(t, map[string]string{
		"node": "fake elf binary",
	})

	ts, configure := setupOpsServer(t)
	_ = ts

	h := sha256.Sum256(archiveData)
	sha := hex.EncodeToString(h[:])

	configure(pkg.OpsPackageList{
		Version: 1,
		Packages: []pkg.OpsPackage{
			{Name: "node", Version: "v16.5.0", Namespace: "eyberg", Language: "node", SHA256: sha},
		},
	}, map[string][]byte{
		"/eyberg/node/v16.5.0.tar.gz": archiveData,
	})

	withOpsStoreDir(t)
	_, socketPath := startDaemon(t)
	vmStorePath := t.TempDir()

	execRoot(t, socketPath, vmStorePath, "pkg", "get", "eyberg/node:v16.5.0", "--source", "ops")

	out := execRoot(t, socketPath, vmStorePath, "pkg", "get", "eyberg/node:v16.5.0", "--source", "ops")
	require.Contains(t, out, "already downloaded")
}

func TestPkgGetOps_NotFound(t *testing.T) {
	_, configure := setupOpsServer(t)

	configure(pkg.OpsPackageList{
		Version:  1,
		Packages: []pkg.OpsPackage{},
	}, nil)

	withOpsStoreDir(t)
	_, socketPath := startDaemon(t)
	vmStorePath := t.TempDir()

	msg := execRootExpectError(t, socketPath, vmStorePath, "pkg", "get", "eyberg/nonexistent:v1", "--source", "ops")
	require.Contains(t, msg, "not found")
}

func TestLoadOpsProgramDefaultsAndEnvs(t *testing.T) {
	// The ops package.manifest declares Program/Args (Args[0] is the program's
	// own in-image path) and Env; raw builds without a [program] section and
	// the env merge both read them through these helpers.
	manifest := `{"Program":"postgresql_11.3.0/postgres",` +
		`"Args":["/usr/local/pgsql/bin/postgres","-D","db"],` +
		`"Version":"11.3.0","Env":{"HOME":"/","LANG":"C"}}`
	archiveData := createOpsTestArchive(t, map[string]string{
		"postgres":         "fake elf binary",
		"package.manifest": manifest,
	})

	_, configure := setupOpsServer(t)

	h := sha256.Sum256(archiveData)
	sha := hex.EncodeToString(h[:])

	configure(pkg.OpsPackageList{
		Version: 1,
		Packages: []pkg.OpsPackage{
			{Name: "postgresql", Version: "11.3.0", Namespace: "eyberg", Language: "c", SHA256: sha},
		},
	}, map[string][]byte{
		"/eyberg/postgresql/11.3.0.tar.gz": archiveData,
	})

	withOpsStoreDir(t)

	// Install the package straight through the store: the helpers under test
	// only need the extracted package and the cached index, not a daemon.
	store, err := openOpsStore()
	require.NoError(t, err)
	require.NoError(t, store.Download("eyberg", "postgresql", "11.3.0", sha))
	require.NoError(t, store.Extract("eyberg", "postgresql", "11.3.0"))

	path, args := loadOpsProgramDefaults([]string{"eyberg/postgresql:11.3.0"})
	require.Equal(t, "/usr/local/pgsql/bin/postgres", path)
	require.Equal(t, []string{"-D", "db"}, args)

	// Unparseable and unknown refs are skipped without failing.
	path, args = loadOpsProgramDefaults([]string{"no-namespace", "eyberg/missing:1.0"})
	require.Empty(t, path)
	require.Empty(t, args)

	env := loadOpsPackageEnvs([]string{"eyberg/postgresql:11.3.0"})
	require.Equal(t, "/", env["HOME"])
	require.Equal(t, "C", env["LANG"])
	require.Nil(t, loadOpsPackageEnvs([]string{"eyberg/missing:1.0"}))
}

func validPackageELF() []byte {
	b := make([]byte, 64)
	copy(b, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	b[16] = 2
	b[18] = 62
	b[20] = 1
	b[52] = 64
	if pkg.ArchSlug() == "arm64" {
		b[18] = 183
	}
	return b
}
