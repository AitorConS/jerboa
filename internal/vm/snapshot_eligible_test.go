//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/snapshot"
)

// Every refusal says why, the most specific reason first, before a VM is
// paused or stopped for nothing.
func TestSnapshotEligibleSaysWhy(t *testing.T) {
	rust := Config{NetworkName: "n", ImageKernel: imageKernelJerboa}
	v3 := fcCapabilities{GIC: "v3"}
	cases := []struct {
		name string
		cfg  Config
		caps fcCapabilities
		want string
	}{
		{"no network", Config{ImageKernel: imageKernelJerboa}, v3, "named Jerboa network"},
		{"volumes", Config{NetworkName: "n", ImageKernel: imageKernelJerboa, Volumes: []VolumeMount{{DiskPath: "/d"}}}, v3, "Jerboa volumes"},
		{"x86 emulation", Config{NetworkName: "n", ImageKernel: imageKernelJerboa, EmulateX86: true}, v3, "x86 emulation"},
		// A VM recorded before the C kernel was removed: refused on every
		// host, whatever its interrupt controller.
		{"C kernel", Config{NetworkName: "n"}, v3, "C kernel, which Jerboa no longer runs"},
		{"C kernel on GICv2", Config{NetworkName: "n"}, fcCapabilities{GIC: "v2"}, "C kernel"},
		// A GICv2 host still says it offers snapshots and refuses one when
		// it is taken; the daemon refuses first, naming the host.
		{"GICv2 host", rust, fcCapabilities{GIC: "v2"}, "GICv2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := snapshotEligible(tc.cfg, tc.caps)
			require.ErrorIs(t, err, ErrSnapshotUnsupported)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// A VM of the Rust kernel is snapshotted on macOS and Linux: on an ARM64
// host with a GICv3 and on x86, where the VMM reports no GIC.
func TestSnapshotEligibleRustKernel(t *testing.T) {
	rust := Config{NetworkName: "n", ImageKernel: imageKernelJerboa}
	require.NoError(t, snapshotEligible(rust, fcCapabilities{GIC: "v3"}))
	require.NoError(t, snapshotEligible(rust, fcCapabilities{}))
}

// Where the qualification has not run (Windows), a snapshot is refused with
// that reason, after the reasons that hold on every host.
func TestSnapshotEligibleNotQualifiedHere(t *testing.T) {
	// Not parallel: snapshotsQualifiedHere is shared by the package.
	saved := snapshotsQualifiedHere
	snapshotsQualifiedHere = false
	t.Cleanup(func() { snapshotsQualifiedHere = saved })
	rust := Config{NetworkName: "n", ImageKernel: imageKernelJerboa}
	err := snapshotEligible(rust, fcCapabilities{})
	require.ErrorIs(t, err, ErrSnapshotUnsupported)
	assert.Contains(t, err.Error(), "not yet qualified on Windows")
	assert.Contains(t, snapshotEligible(Config{ImageKernel: imageKernelJerboa}, fcCapabilities{}).Error(), "named Jerboa network")
}

// Spark says in --capabilities which interrupt controller VMs get, and
// refuses a snapshot on a GICv2 host (a Raspberry Pi 4 or 5, under Linux):
// the daemon refuses it first, naming the host, even for a VM it would
// otherwise snapshot.
func TestSnapshotRestoreRefusedOnAGICv2Host(t *testing.T) {
	for gic, refused := range map[string]bool{`"v2"`: true, `"v3"`: false, `null`: false} {
		t.Run(gic, func(t *testing.T) {
			snaps, err := snapshot.Open(filepath.Join(t.TempDir(), "snapshots"), snapshot.Limits{})
			require.NoError(t, err)
			t.Setenv("CAPS", `{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":4,"gic":`+gic+`}`)
			m := NewFirecrackerManager("spark", filepath.Join(t.TempDir(), "kernel"), WithFCSnapshotStore(snaps),
				WithFCCommandFunc(func(ctx context.Context, _ string, args ...string) *exec.Cmd {
					return exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", `echo "$CAPS"`, "spark"}, args...)...)
				}))
			v, err := m.store.Create(Config{Memory: "256M", CPUs: 1, ImagePath: "/img", ImageKernel: imageKernelJerboa,
				NetworkName: "shared", IPAddress: "172.30.0.5", GatewayIP: "172.30.0.1", SubnetMask: "24"})
			require.NoError(t, err)
			v.State = StateStopped
			close(v.done)

			err = m.SnapshotRestore(context.Background(), v.ID, "snap")
			require.Error(t, err)
			if refused {
				require.ErrorIs(t, err, ErrSnapshotUnsupported)
				assert.Contains(t, err.Error(), "GICv2")
			} else {
				// Past every refusal, the restore gets as far as looking
				// for the snapshot, which this store does not hold.
				require.NotErrorIs(t, err, ErrSnapshotUnsupported)
				require.ErrorIs(t, err, snapshot.ErrNotFound)
			}
		})
	}
}

// Whether Spark captures a VM on this host is asked of the VM's running
// supervisor: a build that does not offer it, or one whose API predates the
// question, refuses the snapshot before anything is paused; a supervisor that
// cannot answer is an error that says so, within a bound.
func TestRequireSnapshotsOffered(t *testing.T) {
	saved := snapshotCapsTimeout
	snapshotCapsTimeout = 300 * time.Millisecond
	t.Cleanup(func() { snapshotCapsTimeout = saved })
	for name, tc := range map[string]struct {
		status  int
		body    string
		hang    bool
		refused bool
		want    string
	}{
		"offered":       {status: http.StatusOK, body: `{"snapshots":true,"pause":true}`},
		"not offered":   {status: http.StatusOK, body: `{"snapshots":false}`, refused: true, want: "does not offer snapshots"},
		"not said":      {status: http.StatusOK, body: `{"pause":true}`, refused: true, want: "does not offer snapshots"},
		"not a bool":    {status: http.StatusOK, body: `{"snapshots":"true"}`, refused: true, want: "does not offer snapshots"},
		"another case":  {status: http.StatusOK, body: `{"Snapshots":true}`, refused: true, want: "does not offer snapshots"},
		"no such API":   {status: http.StatusNotFound, body: `{}`, refused: true, want: "has no /capabilities"},
		"server error":  {status: http.StatusInternalServerError, body: `{}`, want: "HTTP 500"},
		"garbage":       {status: http.StatusOK, body: `not json`, want: "decode the VMM's capabilities"},
		"truncated":     {status: http.StatusOK, body: `{"snapshots":tr`, want: "decode the VMM's capabilities"},
		"never answers": {hang: true, want: "ask the VMM for its capabilities"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "jsn")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			sock := filepath.Join(dir, "s.sock")
			l, err := net.Listen("unix", sock)
			require.NoError(t, err)
			release := make(chan struct{})
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.hang {
					<-release
					return
				}
				if r.URL.Path != "/capabilities" {
					http.NotFound(w, r)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})}
			go func() { _ = srv.Serve(l) }()
			t.Cleanup(func() { close(release); _ = srv.Close() })

			start := time.Now()
			err = requireSnapshotsOffered(context.Background(), sock)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
			if tc.refused {
				require.ErrorIs(t, err, ErrSnapshotUnsupported)
			} else {
				require.NotErrorIs(t, err, ErrSnapshotUnsupported, "a VMM that cannot answer is not a refusal")
			}
			if tc.hang {
				require.Less(t, time.Since(start), 10*snapshotCapsTimeout, "the question is not bounded")
			}
		})
	}
}

// The answer to /capabilities is the VMM's: whatever it holds, parsing it
// neither panics nor offers snapshots unless it says exactly true.
func FuzzParseSnapshotsCapability(f *testing.F) {
	for _, seed := range []string{`{"snapshots":true}`, `{"snapshots":false}`, `{}`, `{"snapshots":"true"}`,
		`{"snapshots":tr`, `not json`, `{"snapshots":true,"snapshots":false}`, `[]`, `null`, ``} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		offered, err := parseSnapshotsCapability(body)
		if err != nil {
			require.False(t, offered)
			return
		}
		if offered {
			var v map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(body, &v))
			require.Equal(t, "true", string(v["snapshots"]))
		}
	})
}
