//go:build linux || (darwin && arm64)

package apiserver

import (
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/metrics"
	"github.com/AitorConS/jerboa/internal/registry/cas"
	"github.com/AitorConS/jerboa/internal/registry/registrytest"
)

// A push or a pull that fails is counted as attempted and as failed, and one
// the daemon does not serve at all is not counted. The successful ones are
// counted in TestImagePushAndPullThroughTheDaemon.
func TestRegistryCountersFollowPushAndPull(t *testing.T) {
	e := newFaultEnv(t)
	c := metrics.NewCollectors("test")
	e.s.collectors = c
	counts := func() [4]float64 {
		return [4]float64{
			testutil.ToFloat64(c.PushTotal), testutil.ToFloat64(c.PushErrorsTotal),
			testutil.ToFloat64(c.PullTotal), testutil.ToFloat64(c.PullErrorsTotal),
		}
	}
	reg := registrytest.New()
	defer reg.Close()

	// The registry is off: neither method runs, nothing is counted.
	_, rpcErr := e.call("Image.Push", api.ImagePushParams{Reference: reg.Host() + "/alice/web:v1"})
	require.NotNil(t, rpcErr)
	_, rpcErr = e.call("Image.Pull", api.ImagePullParams{Reference: reg.Host() + "/alice/web:v1"})
	require.NotNil(t, rpcErr)
	require.Equal(t, [4]float64{}, counts())

	blobs, err := cas.New(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	e.s.recipes = blobs
	e.s.registry = true

	_, rpcErr = e.call("Image.Push", api.ImagePushParams{Reference: reg.Host() + "/alice/web:v1", Token: "t"})
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "jerboa tag")
	require.Equal(t, [4]float64{1, 1, 0, 0}, counts())

	_, rpcErr = e.call("Image.Pull", api.ImagePullParams{Reference: reg.Host() + "/alice/web:v1"})
	require.NotNil(t, rpcErr, "the registry holds no such image")
	require.Equal(t, [4]float64{1, 1, 1, 1}, counts())
}
