//go:build linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/config"
)

func TestServe_StartsAndShutsDown(t *testing.T) {
	t.Setenv("JERBOA_AUTH_TOKEN", "") // This fixture serves without authentication.
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "jerboad-test.sock")
	sparkBin, jerboaKernel := fakeSparkHost(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		err := serve(ctx, socketPath, "", "", t.TempDir(), "file", "", "", "text", "", sparkBin, "", jerboaKernel, "", t.TempDir())
		if err != nil && !strings.Contains(err.Error(), "context canceled") {
			t.Logf("serve returned: %v", err)
		}
	}()

	require.Eventually(t, func() bool {
		client, err := api.Dial(socketPath)
		if err != nil {
			return false
		}
		_ = client.Close()
		return true
	}, 5*time.Second, 50*time.Millisecond, "daemon did not start")

	cancel()
}

func TestFailClosedTCPWithoutToken(t *testing.T) {
	t.Setenv("JERBOA_AUTH_TOKEN", "")
	cmd := newRootCmd()
	cmd.SetArgs([]string{"--host", "tcp://127.0.0.1:0"})
	err := cmd.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "refusing to serve")
}

func TestNewRootCmd_HasInsecureFlag(t *testing.T) {
	require.NotNil(t, newRootCmd().Flag("insecure"))
}

func TestDefaultEndpoint(t *testing.T) {
	ep := config.DefaultEndpoint()
	require.Equal(t, "unix:///var/run/jerboad.sock", ep)
}

func TestDefaultStorePath(t *testing.T) {
	p := defaultStorePath()
	require.Contains(t, p, ".jerboa")
}

func TestNewRootCmd_Flags(t *testing.T) {
	cmd := newRootCmd()
	require.NotNil(t, cmd.Flag("host"))
	require.NotNil(t, cmd.Flag("socket"))
	require.NotNil(t, cmd.Flag("store"))
	require.NotNil(t, cmd.Flag("vm-store"))
	require.NotNil(t, cmd.Flag("metrics-addr"))
	require.NotNil(t, cmd.Flag("ui-addr"))
	require.NotNil(t, cmd.Flag("log-format"))
	require.NotNil(t, cmd.Flag("trace-addr"))
	// Cluster support was removed, and its flags with it.
	require.Nil(t, cmd.Flag("cluster-addr"))
	require.Nil(t, cmd.Flag("join"))
	require.NotNil(t, cmd.Flag("spark-bin"))
	require.NotNil(t, cmd.Flag("spark-security"))
	require.NotNil(t, cmd.Flag("jerboa-kernel"))
	// Spark is the only hypervisor: the choice of one, and the flags of the
	// others, are gone.
	for _, removed := range []string{"hypervisor", "qemu", "fc-bin", "fc-kernel", "fc-metrics-dir", "port-publish"} {
		require.Nil(t, cmd.Flag(removed), removed)
	}
}

func TestServe_VersionQuery(t *testing.T) {
	t.Setenv("JERBOA_AUTH_TOKEN", "") // This fixture serves without authentication.
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "jerboad-ver.sock")
	sparkBin, jerboaKernel := fakeSparkHost(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		_ = serve(ctx, socketPath, "", "", t.TempDir(), "file", "", "", "text", "", sparkBin, "", jerboaKernel, "", t.TempDir())
	}()

	require.Eventually(t, func() bool {
		client, err := api.Dial(socketPath)
		if err != nil {
			return false
		}
		ver, err := client.DaemonVersion(context.Background())
		_ = client.Close()
		return err == nil && ver != ""
	}, 5*time.Second, 50*time.Millisecond, "daemon did not start")

	cancel()
}

func TestNewRootCmd_Execute_Help(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"--help"})
	cmd.SetOut(os.Stdout)
	cmd.SetErr(os.Stderr)
	err := cmd.Execute()
	require.NoError(t, err)
}
