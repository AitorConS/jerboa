package compose_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/compose"
	"github.com/AitorConS/jerboa/internal/durable"
	"github.com/AitorConS/jerboa/internal/durable/durabletest"
	"github.com/stretchr/testify/require"
)

// fakeBackend is a daemon with volumes, networks and VMs in memory.
type fakeBackend struct {
	mu       sync.Mutex
	volumes  map[string]int64
	networks map[string]api.NetworkInfo
	vms      map[string]api.VMInfo
	// owner is the project each VM was run for.
	owner    map[string]string
	params   map[string]api.RunParams
	runOrder []string
	nextID   int
	stops    []string
	forced   bool

	// failRun fails the run of these services; failStop the stop of these
	// VMs; failNetworkRemove the removal of every network.
	failRun           map[string]error
	failStop          map[string]error
	failNetworkRemove error
	failProjectVMs    error
	// runGate, when set, is waited on by every Run.
	runGate chan struct{}
	runHit  chan struct{}
	health  string
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		volumes:  map[string]int64{},
		networks: map[string]api.NetworkInfo{},
		vms:      map[string]api.VMInfo{},
		owner:    map[string]string{},
		params:   map[string]api.RunParams{},
		failRun:  map[string]error{},
		failStop: map[string]error{},
	}
}

func (b *fakeBackend) VolumeExists(_ context.Context, name string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.volumes[name]
	return ok, nil
}

func (b *fakeBackend) CreateVolume(_ context.Context, name string, size int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.volumes[name] = size
	return nil
}

func (b *fakeBackend) RemoveVolume(_ context.Context, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.volumes, name)
	return nil
}

func (b *fakeBackend) Network(_ context.Context, name string) (api.NetworkInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, ok := b.networks[name]
	if !ok {
		return api.NetworkInfo{}, fmt.Errorf("network %s: %w", name, compose.ErrNotFound)
	}
	return n, nil
}

func (b *fakeBackend) CreateNetwork(_ context.Context, name, subnet, driver string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if subnet == "" {
		subnet = "10.99.0.0/24"
	}
	b.networks[name] = api.NetworkInfo{Name: name, Subnet: subnet, Driver: driver, Gateway: "10.99.0.1", Bridge: "br-" + name[len(name)-4:]}
	return nil
}

func (b *fakeBackend) RemoveNetwork(_ context.Context, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failNetworkRemove != nil {
		return b.failNetworkRemove
	}
	delete(b.networks, name)
	return nil
}

func (b *fakeBackend) Run(_ context.Context, project string, p api.RunParams) (api.VMInfo, error) {
	if b.runHit != nil {
		b.runHit <- struct{}{}
	}
	if b.runGate != nil {
		<-b.runGate
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.failRun[p.Name]; err != nil {
		return api.VMInfo{}, err
	}
	b.nextID++
	id := fmt.Sprintf("%064x", b.nextID)
	info := api.VMInfo{ID: id, Name: p.Name, State: "running", Health: b.health}
	b.vms[id] = info
	b.owner[id] = project
	b.params[p.Name] = p
	b.runOrder = append(b.runOrder, p.Name)
	return info, nil
}

func (b *fakeBackend) VM(_ context.Context, id string) (api.VMInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.vms[id]
	if !ok {
		return api.VMInfo{}, fmt.Errorf("vm %s: %w", id, compose.ErrNotFound)
	}
	return v, nil
}

func (b *fakeBackend) ProjectVMs(_ context.Context, project string) ([]api.VMInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failProjectVMs != nil {
		return nil, b.failProjectVMs
	}
	var out []api.VMInfo
	for id, p := range b.owner {
		if v, ok := b.vms[id]; ok && p == project {
			out = append(out, v)
		}
	}
	return out, nil
}

// replace does what jerboa start does to a stopped VM: it boots a new VM
// with the same config, and so the same owner, and returns its ID. The old
// VM is left for the caller to remove.
func (b *fakeBackend) replace(id string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextID++
	newID := fmt.Sprintf("%064x", b.nextID)
	v := b.vms[id]
	v.ID, v.State = newID, "running"
	b.vms[newID] = v
	b.owner[newID] = b.owner[id]
	return newID
}

func (b *fakeBackend) Owner(_ context.Context, id string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.vms[id]; !ok {
		return "", fmt.Errorf("vm %s: %w", id, compose.ErrNotFound)
	}
	return b.owner[id], nil
}

func (b *fakeBackend) StopVM(_ context.Context, id string, force bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.failStop[id]; err != nil {
		return err
	}
	b.stops = append(b.stops, id)
	b.forced = b.forced || force
	v := b.vms[id]
	v.State = "stopped"
	b.vms[id] = v
	return nil
}

func (b *fakeBackend) RemoveVM(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.vms[id].State != "stopped" {
		return errors.New("vm must be stopped first")
	}
	delete(b.vms, id)
	delete(b.owner, id)
	return nil
}

// leftovers lists what the backend still holds.
func (b *fakeBackend) leftovers() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for n := range b.volumes {
		out = append(out, "volume "+n)
	}
	for n := range b.networks {
		out = append(out, "network "+n)
	}
	for id, v := range b.vms {
		out = append(out, "vm "+v.Name+" "+id)
	}
	sort.Strings(out)
	return out
}

const stackYAML = `
version: "1"
services:
  db:
    image: postgres:16
    volumes: ["data:/var/lib/postgresql"]
    networks: [back]
    ip: 10.99.0.10
  api:
    image: api:latest
    depends_on: [db]
    networks: [back]
    ports: ["8080:80"]
  web:
    image: web:latest
    depends_on: [api]
    networks: [back]
networks:
  back: {}
volumes:
  data:
    size: 64M
`

const project = "/srv/app/.jerboa-compose-0123.json"

func parse(t *testing.T, y string) compose.File {
	t.Helper()
	f, err := compose.Parse([]byte(y))
	require.NoError(t, err)
	return f
}

func newOrchestrator(t *testing.T) (*compose.Orchestrator, *compose.Store, *fakeBackend, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := compose.OpenStore(dir)
	require.NoError(t, err)
	b := newFakeBackend()
	o := compose.NewOrchestrator(store, b)
	o.HealthTimeout, o.HealthInterval = 50*time.Millisecond, time.Millisecond
	o.RemoveInterval = time.Millisecond
	return o, store, b, dir
}

func up(t *testing.T, o *compose.Orchestrator) ([]api.ComposeEvent, error) {
	t.Helper()
	return o.Up(context.Background(), compose.UpRequest{Project: project, Name: "/srv/app/compose.yaml", File: parse(t, stackYAML)})
}

func TestUpRecordsTheStack(t *testing.T) {
	o, store, b, _ := newOrchestrator(t)
	events, err := up(t, o)
	require.NoError(t, err)

	prefix := compose.ScopePrefix(project)
	require.Equal(t, []string{"db", "api", "web"}, b.runOrder, "services start in dependency order")
	require.Contains(t, b.volumes, prefix+"data")
	require.Contains(t, b.networks, prefix+"back")
	db := b.params["db"]
	require.Equal(t, []api.VolumeMountSpec{{Name: prefix + "data", GuestPath: "/var/lib/postgresql"}}, db.Volumes)
	require.Equal(t, prefix+"back", db.NetworkName)
	require.Equal(t, "10.99.0.10", db.IPAddress)
	require.True(t, db.StaticIP)
	require.Equal(t, "24", db.SubnetMask)
	require.Equal(t, "postgres:16", db.Image)
	require.Equal(t, compose.DefaultMemory, db.Memory)

	st, err := store.Get(project)
	require.NoError(t, err)
	require.Equal(t, "/srv/app/compose.yaml", st.Name)
	require.Len(t, st.Services, 3)
	require.Equal(t, []string{prefix + "data"}, st.CreatedVolumes)
	require.Equal(t, []string{prefix + "back"}, st.CreatedNetworks)

	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	require.Equal(t, []string{"volume-created", "network-created", "service-started", "service-started", "service-started"}, kinds)

	p, err := o.Get(context.Background(), project)
	require.NoError(t, err)
	require.Len(t, p.Services, 3)
	require.Equal(t, "api", p.Services[0].Service)
	require.Equal(t, "running", p.Services[0].State)

	_, err = up(t, o)
	require.ErrorIs(t, err, compose.ErrExists)
}

func TestDownRemovesTheStack(t *testing.T) {
	o, _, b, dir := newOrchestrator(t)
	_, err := up(t, o)
	require.NoError(t, err)

	events, err := o.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
	require.NoError(t, err)
	require.Len(t, events, 3)
	require.Empty(t, b.leftovers())
	require.Empty(t, storeFiles(t, dir))

	_, err = o.Down(context.Background(), compose.DownRequest{Project: project})
	require.ErrorIs(t, err, os.ErrNotExist, "a second down finds nothing to do")
	_, err = o.Get(context.Background(), project)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestDownKeepsVolumesUnlessAsked(t *testing.T) {
	o, _, b, _ := newOrchestrator(t)
	_, err := up(t, o)
	require.NoError(t, err)
	_, err = o.Down(context.Background(), compose.DownRequest{Project: project, Force: true})
	require.NoError(t, err)
	require.True(t, b.forced)
	require.Equal(t, []string{"volume " + compose.ScopePrefix(project) + "data"}, b.leftovers())

	// The next up takes the kept volume back, so a later down --volumes
	// removes it.
	events, err := up(t, o)
	require.NoError(t, err)
	require.Equal(t, "volume-reused", events[0].Kind)
	_, err = o.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
	require.NoError(t, err)
	require.Empty(t, b.leftovers())
}

// A service that fails to start leaves what was started recorded, and down
// takes all of it away.
func TestUpFailureIsRecoverable(t *testing.T) {
	o, store, b, _ := newOrchestrator(t)
	b.failRun["web"] = errors.New("image web:latest not found")
	_, err := up(t, o)
	require.ErrorContains(t, err, `service "web"`)

	st, err := store.Get(project)
	require.NoError(t, err)
	require.Len(t, st.Services, 2)
	require.Contains(t, st.Services, "db")
	require.Contains(t, st.Services, "api")
	require.NotContains(t, st.ServiceNetworks, "web", "a service that did not start has no network recorded")

	_, err = up(t, o)
	require.ErrorIs(t, err, compose.ErrExists, "a half-up project must be taken down before it comes up again")

	_, err = o.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
	require.NoError(t, err)
	require.Empty(t, b.leftovers())
}

// What down cannot remove stays recorded, with the error, for the next down.
func TestDownFailureKeepsWhatIsLeft(t *testing.T) {
	o, store, b, _ := newOrchestrator(t)
	_, err := up(t, o)
	require.NoError(t, err)
	st, err := store.Get(project)
	require.NoError(t, err)
	b.failStop[st.Services["api"]] = errors.New("stop timed out")
	b.failNetworkRemove = errors.New("network in use")

	_, err = o.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
	require.ErrorContains(t, err, "stop timed out")
	require.ErrorContains(t, err, "network in use")

	left, err := store.Get(project)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"api": st.Services["api"]}, left.Services)
	require.Equal(t, st.CreatedNetworks, left.CreatedNetworks)
	require.Empty(t, left.CreatedVolumes)

	delete(b.failStop, st.Services["api"])
	b.failNetworkRemove = nil
	_, err = o.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
	require.NoError(t, err)
	require.Empty(t, b.leftovers())
}

// A VM removed behind compose's back (jerboa rm) does not stop down.
func TestDownToleratesVanishedVMs(t *testing.T) {
	o, store, b, _ := newOrchestrator(t)
	_, err := up(t, o)
	require.NoError(t, err)
	st, err := store.Get(project)
	require.NoError(t, err)
	b.mu.Lock()
	delete(b.vms, st.Services["db"])
	b.mu.Unlock()

	p, err := o.Get(context.Background(), project)
	require.NoError(t, err)
	require.Equal(t, "unknown", p.Services[1].State)

	_, err = o.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
	require.NoError(t, err)
	require.Empty(t, b.leftovers())
}

// An up and a down of the same project never interleave: the second gets
// ErrBusy at once. Other projects are not held up.
func TestConcurrentOperationsOnAProject(t *testing.T) {
	o, _, b, _ := newOrchestrator(t)
	b.runGate = make(chan struct{})
	b.runHit = make(chan struct{}, 8)
	done := make(chan error, 1)
	f := parse(t, stackYAML)
	go func() {
		_, err := o.Up(context.Background(), compose.UpRequest{Project: project, File: f})
		done <- err
	}()
	<-b.runHit

	_, err := o.Down(context.Background(), compose.DownRequest{Project: project})
	require.ErrorIs(t, err, compose.ErrBusy)
	_, err = o.Up(context.Background(), compose.UpRequest{Project: project, File: parse(t, stackYAML)})
	require.ErrorIs(t, err, compose.ErrBusy)
	_, err = o.Import(context.Background(), testState(project, map[string]string{}), false)
	require.ErrorIs(t, err, compose.ErrBusy)
	_, err = o.Down(context.Background(), compose.DownRequest{Project: "other"})
	require.ErrorIs(t, err, os.ErrNotExist, "another project is not busy")

	// Reading a busy project shows how far up has got.
	p, err := o.Get(context.Background(), project)
	require.NoError(t, err)
	require.Empty(t, p.Services)
	require.Len(t, p.Networks, 1)

	close(b.runGate)
	require.NoError(t, <-done)
	_, err = o.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
	require.NoError(t, err)
}

// Whichever state write fails, and however, what the store holds afterwards
// (once reopened, as after a daemon restart) is enough for down to take away
// everything it records, and at most the one step in flight is not recorded.
func TestUpStateWriteFailures(t *testing.T) {
	// up writes the state 7 times before its final write: the empty state,
	// the volume, the network and each of the three services.
	for nth := 0; nth < 7; nth++ {
		for _, f := range durabletest.Failures() {
			t.Run(fmt.Sprintf("write%d/%s", nth, f.Name), func(t *testing.T) {
				o, _, b, dir := newOrchestrator(t)
				inj := durabletest.Inject(t, f, nth, nil)
				_, upErr := up(t, o)
				require.True(t, inj.Fired())
				if !f.Crash() && f.Step != durable.StepSyncDir {
					require.Error(t, upErr)
				}

				// The daemon restarts: the store is opened afresh.
				store, err := compose.OpenStore(dir)
				require.NoError(t, err)
				for _, name := range storeFiles(t, dir) {
					require.False(t, durable.IsTemp(name), "leftover %s", name)
				}
				recovered := compose.NewOrchestrator(store, b)
				recovered.RemoveInterval = time.Millisecond
				before := len(b.leftovers())
				_, downErr := recovered.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
				if errors.Is(downErr, os.ErrNotExist) {
					require.LessOrEqual(t, before, 1, "only the step in flight may go unrecorded: %v", b.leftovers())
					return
				}
				require.NoError(t, downErr)
				require.LessOrEqual(t, len(b.leftovers()), 1, "only the step in flight may go unrecorded: %v", b.leftovers())
			})
		}
	}
}

func TestImport(t *testing.T) {
	o, store, b, _ := newOrchestrator(t)
	prefix := compose.ScopePrefix(project)
	vm, err := b.Run(context.Background(), "", api.RunParams{Name: "web"}) // started by an earlier CLI: no owner
	require.NoError(t, err)
	st := compose.State{Project: project, Services: map[string]string{"web": vm.ID, "gone": strings.Repeat("f", 64)}, CreatedNetworks: []string{prefix + "back"}}

	p, err := o.Import(context.Background(), st, false)
	require.NoError(t, err)
	require.Len(t, p.Services, 2)
	got, err := store.Get(project)
	require.NoError(t, err)
	require.Equal(t, st.Services, got.Services)

	// Importing it again (a client that died before removing its file) is
	// fine; importing something else over it is not.
	_, err = o.Import(context.Background(), st, false)
	require.NoError(t, err)
	other := st
	other.Services = map[string]string{"web": vm.ID}
	_, err = o.Import(context.Background(), other, false)
	require.ErrorContains(t, err, "already keeps a different state")
	got, err = store.Get(project)
	require.NoError(t, err)
	require.Equal(t, st.Services, got.Services, "a refused import changes nothing")

	// A client that knows its state to be newer (an earlier CLI changed the
	// stack after a downgrade) replaces the daemon's, after the same checks.
	victim, err := b.Run(context.Background(), "", api.RunParams{Name: "someone-else"})
	require.NoError(t, err)
	foreign := st
	foreign.Services = map[string]string{"web": victim.ID}
	_, err = o.Import(context.Background(), foreign, true)
	require.ErrorContains(t, err, "is not the ID of the VM of service")
	p, err = o.Import(context.Background(), other, true)
	require.NoError(t, err)
	require.Len(t, p.Services, 1)
	got, err = store.Get(project)
	require.NoError(t, err)
	require.Equal(t, other.Services, got.Services)
	require.NoError(t, b.StopVM(context.Background(), victim.ID, false))
	require.NoError(t, b.RemoveVM(context.Background(), victim.ID))

	_, err = o.Down(context.Background(), compose.DownRequest{Project: project})
	require.NoError(t, err)
	require.Empty(t, b.leftovers())
}

func TestImportRefusesForeignStates(t *testing.T) {
	o, store, b, _ := newOrchestrator(t)
	victim, err := b.Run(context.Background(), "", api.RunParams{Name: "someone-else"})
	require.NoError(t, err)
	otherProjects, err := b.Run(context.Background(), "/elsewhere/.jerboa-compose-1.json", api.RunParams{Name: "web"})
	require.NoError(t, err)
	cases := map[string]compose.State{
		"VM of another name":    {Project: project, Services: map[string]string{"web": victim.ID}},
		"VM of another project": {Project: project, Services: map[string]string{"web": otherProjects.ID}},
		"unscoped volume":       {Project: project, Services: map[string]string{}, CreatedVolumes: []string{"pgdata"}},
		"other project volume":  {Project: project, Services: map[string]string{}, CreatedVolumes: []string{compose.ScopePrefix("other") + "data"}},
		"no project":            {Services: map[string]string{}},
		"control characters":    {Project: "p\x1b[2J", Services: map[string]string{}},
	}
	for name, st := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := o.Import(context.Background(), st, true)
			require.Error(t, err)
			_, err = store.Get(st.Project)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestUpWaitsForHealth(t *testing.T) {
	o, _, b, _ := newOrchestrator(t)
	b.health = "unhealthy"
	f := parse(t, "services:\n  web:\n    image: web:latest\n    health_check: tcp:80\n")
	events, err := o.Up(context.Background(), compose.UpRequest{Project: project, File: f})
	require.NoError(t, err, "an unhealthy service is a warning, as before")
	require.Equal(t, "warning", events[len(events)-1].Kind)

	o2, _, b2, _ := newOrchestrator(t)
	b2.health = "healthy"
	events, err = o2.Up(context.Background(), compose.UpRequest{Project: project, File: f})
	require.NoError(t, err)
	require.Equal(t, "service-healthy", events[len(events)-1].Kind)
}

func TestUpRefusesMissingExternals(t *testing.T) {
	o, store, _, _ := newOrchestrator(t)
	f := parse(t, "services:\n  web:\n    image: web:latest\n    volumes: [\"shared:/data\"]\nvolumes:\n  shared:\n    external: true\n")
	_, err := o.Up(context.Background(), compose.UpRequest{Project: project, File: f})
	require.ErrorContains(t, err, `external volume "shared" does not exist`)
	st, err := store.Get(project)
	require.NoError(t, err, "the project is recorded, empty, for down")
	require.Empty(t, st.Services)
}

func TestUpRefusesStaticIPOutsideSubnet(t *testing.T) {
	o, _, b, _ := newOrchestrator(t)
	f := parse(t, "services:\n  web:\n    image: web:latest\n    networks: [n]\n    ip: 192.168.1.5\nnetworks:\n  n: {}\n")
	_, err := o.Up(context.Background(), compose.UpRequest{Project: project, File: f})
	require.ErrorContains(t, err, "outside the network subnet")
	require.Empty(t, b.runOrder)
}

func TestResolveImages(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "app.img"), []byte("disk"), 0o600))
	f := parse(t, "services:\n  a:\n    image: ./app.img\n  b:\n    image: app.img\n  c:\n    image: nginx:latest\n  d:\n    image: /abs/disk.img\n")
	compose.ResolveImages(&f, dir)
	require.Equal(t, filepath.Join(dir, "app.img"), f.Services["a"].Image)
	require.Equal(t, filepath.Join(dir, "app.img"), f.Services["b"].Image, "a bare name of a file beside the compose file is that file")
	require.Equal(t, "nginx:latest", f.Services["c"].Image)
	require.Equal(t, "/abs/disk.img", f.Services["d"].Image)

	p, err := compose.ServiceRunParams("a", f.Services["a"])
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "app.img"), p.ImagePath)
	require.Empty(t, p.Image)
	p, err = compose.ServiceRunParams("c", f.Services["c"])
	require.NoError(t, err)
	require.Equal(t, "nginx:latest", p.Image)
	require.Empty(t, p.ImagePath)

	g := parse(t, "services:\n  a:\n    image: ./app.img\n")
	compose.ResolveImages(&g, "")
	require.Equal(t, "./app.img", g.Services["a"].Image, "without a directory a relative path stays relative, for the daemon to refuse")
}

func TestValidateProject(t *testing.T) {
	require.NoError(t, compose.ValidateProject(`C:\Users\me\app\.jerboa-compose-01.json`, "app"))
	require.Error(t, compose.ValidateProject("", ""))
	require.Error(t, compose.ValidateProject(strings.Repeat("x", 5000), ""))
	require.Error(t, compose.ValidateProject("p", "name\nwith newline"))
	require.Error(t, compose.ValidateProject("p\xff", ""))
}

func serviceIDs(t *testing.T, o *compose.Orchestrator) map[string]string {
	t.Helper()
	p, err := o.Get(context.Background(), project)
	require.NoError(t, err)
	ids := map[string]string{}
	for _, svc := range p.Services {
		ids[svc.Service] = svc.ID
	}
	return ids
}

// When the daemon replaces a service's VM (jerboa start on a stopped one),
// the project records the new VM and down takes it away.
func TestReplacedVMIsFollowed(t *testing.T) {
	o, store, b, _ := newOrchestrator(t)
	_, err := up(t, o)
	require.NoError(t, err)
	st, err := store.Get(project)
	require.NoError(t, err)
	old := st.Services["db"]
	require.NoError(t, b.StopVM(context.Background(), old, false))
	newID := b.replace(old)
	require.NoError(t, o.Replaced(old, newID))
	require.NoError(t, b.RemoveVM(context.Background(), old))

	st, err = store.Get(project)
	require.NoError(t, err)
	require.Equal(t, newID, st.Services["db"])
	require.Equal(t, newID, serviceIDs(t, o)["db"])

	require.NoError(t, o.Replaced("not-a-compose-vm", "other"), "a VM no project records is not an error")
	_, err = o.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
	require.NoError(t, err)
	require.Empty(t, b.leftovers())
}

// A replacement the project did not record (the daemon died first) is
// found by its owner: ps shows it while it runs, and down takes it away with
// the stopped VM it replaced.
func TestDownFindsUnrecordedVMs(t *testing.T) {
	o, store, b, _ := newOrchestrator(t)
	_, err := up(t, o)
	require.NoError(t, err)
	st, err := store.Get(project)
	require.NoError(t, err)
	old := st.Services["api"]
	require.NoError(t, b.StopVM(context.Background(), old, false))
	newID := b.replace(old)
	require.Equal(t, newID, serviceIDs(t, o)["api"])

	// A VM of another project is not touched.
	other, err := b.Run(context.Background(), "/elsewhere/.jerboa-compose-1.json", api.RunParams{Name: "api"})
	require.NoError(t, err)

	events, err := o.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
	require.NoError(t, err)
	require.Equal(t, []string{"vm api " + other.ID}, b.leftovers())
	var stopped []string
	for _, e := range events {
		stopped = append(stopped, e.ID)
	}
	require.Contains(t, stopped, old)
	require.Contains(t, stopped, newID)
}

// If the daemon cannot list the project's VMs, down still takes down what
// it records but keeps the project, so the next down looks again.
func TestDownKeepsTheProjectWhenVMsCannotBeListed(t *testing.T) {
	o, store, b, _ := newOrchestrator(t)
	_, err := up(t, o)
	require.NoError(t, err)
	b.failProjectVMs = errors.New("registry unavailable")
	_, err = o.Down(context.Background(), compose.DownRequest{Project: project})
	require.ErrorContains(t, err, "registry unavailable")
	st, err := store.Get(project)
	require.NoError(t, err)
	require.Empty(t, st.Services)

	b.failProjectVMs = nil
	_, err = o.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
	require.NoError(t, err)
	require.Empty(t, b.leftovers())
}

// A replacement is not recorded while an up, down or import of its project
// runs: the daemon then refuses the start rather than lose track of it.
func TestReplacedWhileTheProjectIsBusy(t *testing.T) {
	o, store, b, _ := newOrchestrator(t)
	b.runGate = make(chan struct{}, 1)
	b.runGate <- struct{}{} // the first service runs, the second waits
	b.runHit = make(chan struct{}, 8)
	done := make(chan error, 1)
	f := parse(t, stackYAML)
	go func() {
		_, err := o.Up(context.Background(), compose.UpRequest{Project: project, File: f})
		done <- err
	}()
	<-b.runHit
	<-b.runHit
	st, err := store.Get(project)
	require.NoError(t, err)
	db := st.Services["db"]
	require.NotEmpty(t, db)
	require.ErrorIs(t, o.Replaced(db, "new"), compose.ErrBusy)

	close(b.runGate)
	require.NoError(t, <-done)
	st, err = store.Get(project)
	require.NoError(t, err)
	require.Equal(t, db, st.Services["db"])
}

// Whichever way recording a replacement fails, the store (reopened, as
// after a daemon restart) records the old VM or the new one, and down
// takes away both and everything else.
func TestReplacedStateWriteFailures(t *testing.T) {
	for _, f := range durabletest.Failures() {
		t.Run(f.Name, func(t *testing.T) {
			o, store, b, dir := newOrchestrator(t)
			_, err := up(t, o)
			require.NoError(t, err)
			st, err := store.Get(project)
			require.NoError(t, err)
			old := st.Services["web"]
			require.NoError(t, b.StopVM(context.Background(), old, false))
			newID := b.replace(old)

			inj := durabletest.Inject(t, f, 0, nil)
			replacedErr := o.Replaced(old, newID)
			require.True(t, inj.Fired())
			if !f.Crash() && f.Step != durable.StepSyncDir {
				require.Error(t, replacedErr)
			}

			reopened, err := compose.OpenStore(dir)
			require.NoError(t, err)
			for _, name := range storeFiles(t, dir) {
				require.False(t, durable.IsTemp(name), "leftover %s", name)
			}
			got, err := reopened.Get(project)
			require.NoError(t, err)
			require.Contains(t, []string{old, newID}, got.Services["web"])

			recovered := compose.NewOrchestrator(reopened, b)
			recovered.RemoveInterval = time.Millisecond
			_, err = recovered.Down(context.Background(), compose.DownRequest{Project: project, Volumes: true})
			require.NoError(t, err)
			require.Empty(t, b.leftovers())
		})
	}
}

// The store knows which project records a VM, from its files at first use
// and from each write after; a failed write makes it read them again.
func TestStoreProjectOf(t *testing.T) {
	dir := t.TempDir()
	store, err := compose.OpenStore(dir)
	require.NoError(t, err)
	require.NoError(t, store.Put(testState("/a/.p", map[string]string{"web": "vm-a"})))

	reopened, err := compose.OpenStore(dir)
	require.NoError(t, err)
	got, ok, err := reopened.ProjectOf("vm-a")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "/a/.p", got)

	require.NoError(t, reopened.Put(testState("/a/.p", map[string]string{"web": "vm-b"})))
	_, ok, err = reopened.ProjectOf("vm-a")
	require.NoError(t, err)
	require.False(t, ok, "a VM the project no longer records is no project's")
	got, ok, err = reopened.ProjectOf("vm-b")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "/a/.p", got)

	require.NoError(t, reopened.Delete("/a/.p"))
	_, ok, err = reopened.ProjectOf("vm-b")
	require.NoError(t, err)
	require.False(t, ok)

	// A write that fails, whether or not it reached the disk, is read back
	// from the files.
	for _, f := range durabletest.Failures() {
		t.Run(f.Name, func(t *testing.T) {
			require.NoError(t, reopened.Put(testState("/b/.p", map[string]string{"web": "vm-old"})))
			_, ok, err := reopened.ProjectOf("vm-old")
			require.NoError(t, err)
			require.True(t, ok)
			durabletest.Inject(t, f, 0, nil)
			_ = reopened.Put(testState("/b/.p", map[string]string{"web": "vm-new"}))
			st, err := reopened.Get("/b/.p")
			require.NoError(t, err)
			onDisk := st.Services["web"]
			for _, id := range []string{"vm-old", "vm-new"} {
				_, ok, err := reopened.ProjectOf(id)
				require.NoError(t, err)
				require.Equal(t, id == onDisk, ok, "%s with %s on disk", id, onDisk)
			}
		})
	}
}

func TestServiceRunParams(t *testing.T) {
	p, err := compose.ServiceRunParams("web", compose.Service{
		Image:       "web:latest",
		Memory:      "512M",
		CPUs:        2,
		Environment: []string{"FOO=bar"},
		Ports:       []string{"127.0.0.1:18080:8080/udp", "8080:80"},
		Aliases:     []string{"www"},
		HealthCheck: "http:8080:healthz",
		Restart:     "always:3",
	})
	require.NoError(t, err)
	require.Equal(t, "web", p.Name)
	require.Equal(t, "512M", p.Memory)
	require.Equal(t, 2, p.CPUs)
	require.Equal(t, []string{"FOO=bar"}, p.Env)
	require.Equal(t, api.PortMapSpec{HostPort: 18080, GuestPort: 8080, Protocol: "udp", BindAddr: "127.0.0.1"}, p.PortMaps[0])
	require.Equal(t, api.PortMapSpec{HostPort: 8080, GuestPort: 80, Protocol: "tcp"}, p.PortMaps[1])
	require.Equal(t, []string{"www"}, p.NetworkAliases)
	require.Equal(t, &api.HealthCheckSpec{Type: "http", Port: 8080, Path: "/healthz"}, p.HealthCheck)
	require.Equal(t, &api.RestartSpec{Policy: "always", MaxRetries: 3}, p.Restart)

	for name, svc := range map[string]compose.Service{
		"health_check": {Image: "x:1", HealthCheck: "udp:53"},
		"restart":      {Image: "x:1", Restart: "sometimes"},
		"ports":        {Image: "x:1", Ports: []string{"bad"}},
		"volumes":      {Image: "x:1", Volumes: []string{"nopath"}},
	} {
		_, err := compose.ServiceRunParams("web", svc)
		require.ErrorContains(t, err, name)
	}
}

// A relative path that does not exist yet is still a path of the compose
// file's directory, so the daemon reports the missing file, not a missing
// image of the store.
func TestResolveImagesMissingRelativePath(t *testing.T) {
	dir := t.TempDir()
	f := parse(t, "services:\n  a:\n    image: ./sub/other.img\n")
	compose.ResolveImages(&f, dir)
	require.Equal(t, filepath.Join(dir, "sub", "other.img"), f.Services["a"].Image)
}
