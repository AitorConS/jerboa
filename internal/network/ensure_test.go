//go:build linux || (darwin && arm64)

package network

import (
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/AitorConS/jerboa/internal/durable"
	"github.com/AitorConS/jerboa/internal/durable/durabletest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ensure backs the default network, which the daemon creates the first time
// a VM publishes ports without naming a network. Many runs can ask for it at
// once, a crash can cut its creation short, and an operator can create,
// damage or remove it by hand: every run that asks must get the same,
// working network, and no other network may lose its subnet to it.

func TestEnsure_CreatesOnceThenReturnsTheSameNetwork(t *testing.T) {
	s := openNet(t, t.TempDir())
	first, created, err := s.Ensure("default", "bridge")
	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(t, "default", first.Name)
	assert.Equal(t, "bridge", first.Driver)
	assert.Equal(t, deriveBridgeName("default"), first.Bridge)

	again, created, err := s.Ensure("default", "bridge")
	require.NoError(t, err)
	assert.False(t, created, "an existing network is not created again")
	assert.Equal(t, first.Subnet, again.Subnet)
	assert.Equal(t, first.Gateway, again.Gateway)
	assert.Equal(t, []string{"default"}, netNames(t, s))
}

func TestEnsure_ConcurrentCallersShareOneNetwork(t *testing.T) {
	s := openNet(t, t.TempDir())
	const callers = 32
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		subnets = map[string]int{}
		creates int
	)
	start := make(chan struct{})
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			n, created, err := s.Ensure("default", "bridge")
			assert.NoError(t, err)
			if err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			subnets[n.Subnet]++
			if created {
				creates++
			}
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, 1, creates, "exactly one caller creates the network")
	assert.Len(t, subnets, 1, "every caller gets the same network")
	assert.Equal(t, []string{"default"}, netNames(t, s))
}

func TestEnsure_RacingCreatesNeverShareASubnet(t *testing.T) {
	s := openNet(t, t.TempDir())
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _, err := s.Ensure("default", "bridge")
			assert.NoError(t, err)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, err := s.Create("net"+string(rune('a'+i)), "", "bridge")
			assert.NoError(t, err)
		}()
	}
	close(start)
	wg.Wait()

	list, err := s.List()
	require.NoError(t, err)
	require.Len(t, list, 9)
	for i, a := range list {
		_, an, err := net.ParseCIDR(a.Subnet)
		require.NoError(t, err)
		for _, b := range list[i+1:] {
			_, bn, err := net.ParseCIDR(b.Subnet)
			require.NoError(t, err)
			assert.False(t, subnetsOverlap(an, bn), "%s (%s) and %s (%s) overlap", a.Name, a.Subnet, b.Name, b.Subnet)
		}
	}
}

func TestEnsure_AvoidsSubnetsOfOtherNetworksAndTheHost(t *testing.T) {
	s := openNet(t, t.TempDir())
	// An operator network wider than a /24 covers the first candidates, and
	// the host routes the next one.
	_, err := s.Create("ops", "10.100.0.0/23", "bridge")
	require.NoError(t, err)
	withHostRoute(t, "10.100.2.0/24")

	n, created, err := s.Ensure("default", "bridge")
	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(t, "10.100.3.0/24", n.Subnet)
	assert.Equal(t, "10.100.3.1", n.Gateway)
}

func TestEnsure_ReusesANetworkCreatedByHand(t *testing.T) {
	s := openNet(t, t.TempDir())
	made, err := s.Create("default", "10.70.0.0/24", "bridge")
	require.NoError(t, err)

	n, created, err := s.Ensure("default", "bridge")
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, made.Subnet, n.Subnet, "the operator's subnet is kept")
}

func TestEnsure_RemovedNetworkIsCreatedAgain(t *testing.T) {
	s := openNet(t, t.TempDir())
	_, _, err := s.Ensure("default", "bridge")
	require.NoError(t, err)
	require.NoError(t, s.Remove("default"))

	_, created, err := s.Ensure("default", "bridge")
	require.NoError(t, err)
	assert.True(t, created)
	ip, err := s.AllocateIP("default")
	require.NoError(t, err)
	assert.Equal(t, "10.100.0.2", ip.String(), "a recreated network starts with no leases")
}

func TestEnsure_UnreadableMetadataIsReportedNotReplaced(t *testing.T) {
	for name, content := range map[string][]byte{
		"garbage":   {0xff, 0x00, 0x13},
		"truncated": []byte(`{"id":"default","name":"def`),
		"empty":     {},
		"null":      []byte("null"),
		"other":     []byte(`{"id":"ops","name":"ops","subnet":"10.9.0.0/24"}`),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			s := openNet(t, root)
			_, _, err := s.Ensure("default", "bridge")
			require.NoError(t, err)
			meta := filepath.Join(root, "default", metaFile)
			require.NoError(t, os.WriteFile(meta, content, 0o600))

			_, _, err = s.Ensure("default", "bridge")
			require.ErrorContains(t, err, "corrupt meta")
			got, rerr := os.ReadFile(meta)
			require.NoError(t, rerr)
			assert.Equal(t, content, got, "a network that may still hold leases must not be overwritten")

			// The way out the daemon's error names: remove it, and the next
			// run creates it again.
			require.NoError(t, s.Remove("default"))
			_, created, err := s.Ensure("default", "bridge")
			require.NoError(t, err)
			assert.True(t, created)
		})
	}
}

func TestEnsure_DirectoryLeftByACrashIsReclaimed(t *testing.T) {
	root := t.TempDir()
	s := openNet(t, root)
	require.NoError(t, os.Mkdir(filepath.Join(root, "default"), 0o700))

	n, created, err := s.Ensure("default", "bridge")
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, "10.100.0.1", n.Gateway)
}

func TestEnsure_RejectsInvalidNames(t *testing.T) {
	s := openNet(t, t.TempDir())
	for _, name := range []string{"", "../escape", "a/b", "with space"} {
		_, _, err := s.Ensure(name, "bridge")
		require.Error(t, err, "%q", name)
	}
	assert.Empty(t, netNames(t, s))
}

func TestFaults_EnsureIsAllOrNothing(t *testing.T) {
	writes := durabletest.Count(t, nil, func() {
		_, _, err := openNet(t, t.TempDir()).Ensure("default", "bridge")
		require.NoError(t, err)
	})
	require.Equal(t, 2, writes, "a network is its metadata and its lease state")

	for nth := range writes {
		for _, f := range durabletest.Failures() {
			if nth == 1 && (f.Step == durable.StepSync || f.Step == durable.StepSyncDir) {
				continue // lease state is not flushed, so those steps never run
			}
			t.Run(f.Name+"/write"+string(rune('0'+nth)), func(t *testing.T) {
				root := t.TempDir()
				s := openNet(t, root)
				_, err := s.Create("keep", "10.100.0.0/24", "bridge")
				require.NoError(t, err)

				inj := durabletest.Inject(t, f, nth, nil)
				_, created, err := s.Ensure("default", "bridge")
				require.True(t, inj.Fired())
				durable.SetFault(nil)
				if err != nil {
					assert.False(t, created)
				}

				// After a restart, the next run that needs the network gets
				// a working one, whatever the failure left behind.
				s = openNet(t, root)
				require.NoError(t, s.RecoverReleases(nil), "the daemon must start after a failed creation")
				if err != nil && !f.Crash() {
					assert.Equal(t, []string{"keep"}, netNames(t, s), "a failed creation leaves nothing")
				}
				n, _, err := s.Ensure("default", "bridge")
				require.NoError(t, err, "a half-created network blocks the default network")
				assert.Equal(t, "10.100.1.0/24", n.Subnet)
				ip, err := s.AllocateIP("default")
				require.NoError(t, err)
				assert.Equal(t, "10.100.1.2", ip.String())
				assert.ElementsMatch(t, []string{"keep", "default"}, netNames(t, s))
			})
		}
	}
}

func TestNetworkNameNoneIsReserved(t *testing.T) {
	s := openNet(t, t.TempDir())
	for _, name := range []string{"none", "None", "NONE"} {
		_, err := s.Create(name, "", "bridge")
		require.ErrorContains(t, err, "reserved", name)
		_, _, err = s.Ensure(name, "bridge")
		require.ErrorContains(t, err, "reserved", name)
	}
	assert.Empty(t, netNames(t, s))
	_, err := s.Create("nonesuch", "", "bridge")
	require.NoError(t, err, "only the exact name is reserved")
}
