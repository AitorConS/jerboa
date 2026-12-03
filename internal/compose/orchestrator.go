package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/volume"
)

// ErrNotFound is what a Backend wraps when the volume, network or VM asked
// for does not exist.
var ErrNotFound = errors.New("not found")

// ErrBusy is returned when another up, down or import of the same project is
// in progress.
var ErrBusy = errors.New("another compose up, down or import of this project is in progress")

// ErrExists is returned by Up for a project that already has state.
var ErrExists = errors.New("compose project already has state; run down first")

// Backend is what the orchestrator asks of the daemon. Every name it is given
// has been scoped to the project or declared external by the compose file.
type Backend interface {
	// VolumeExists reports whether a volume exists.
	VolumeExists(ctx context.Context, name string) (bool, error)
	CreateVolume(ctx context.Context, name string, sizeBytes int64) error
	// RemoveVolume succeeds for a volume that does not exist.
	RemoveVolume(ctx context.Context, name string) error
	// Network returns a network, or an error wrapping ErrNotFound.
	Network(ctx context.Context, name string) (api.NetworkInfo, error)
	CreateNetwork(ctx context.Context, name, subnet, driver string) error
	// RemoveNetwork succeeds for a network that does not exist.
	RemoveNetwork(ctx context.Context, name string) error
	// Run starts the VM of service p.Name of project. The daemon keeps the
	// project and service with the VM, and with any VM that replaces it.
	Run(ctx context.Context, project string, p api.RunParams) (api.VMInfo, error)
	// ProjectVMs returns every VM Run started for a service of project, or
	// that replaced one, whatever its ID now is. Name is the service.
	ProjectVMs(ctx context.Context, project string) ([]api.VMInfo, error)
	// Owner returns the project Run started the VM with exactly this ID
	// for, "" for a VM it did not start, or an error wrapping ErrNotFound.
	Owner(ctx context.Context, id string) (string, error)
	// VM returns the VM with exactly this ID, or an error wrapping
	// ErrNotFound. Names and ID prefixes are not looked up.
	VM(ctx context.Context, id string) (api.VMInfo, error)
	StopVM(ctx context.Context, id string, force bool) error
	RemoveVM(ctx context.Context, id string) error
}

// Orchestrator brings compose projects up and down through a Backend and
// records each step in a Store, so a project is known to the daemon from its
// first step on and can be taken down whatever happened to the client.
type Orchestrator struct {
	store   *Store
	backend Backend

	mu   sync.Mutex
	busy map[string]struct{}

	// HealthTimeout bounds how long Up waits for a service with a health
	// check to become healthy; HealthInterval is how often it asks.
	HealthTimeout  time.Duration
	HealthInterval time.Duration
	// RemoveAttempts and RemoveInterval bound how long Down waits for a
	// stopped VM to be removable.
	RemoveAttempts int
	RemoveInterval time.Duration
}

// NewOrchestrator returns an orchestrator over store and backend.
func NewOrchestrator(store *Store, backend Backend) *Orchestrator {
	return &Orchestrator{
		store:          store,
		backend:        backend,
		busy:           map[string]struct{}{},
		HealthTimeout:  60 * time.Second,
		HealthInterval: 500 * time.Millisecond,
		RemoveAttempts: 25,
		RemoveInterval: 200 * time.Millisecond,
	}
}

// claim marks a project busy for the length of one up, down or import, so
// two of them never interleave their steps and the second gets ErrBusy
// instead of waiting behind the first.
func (o *Orchestrator) claim(project string) (release func(), err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.busy[project]; ok {
		return nil, ErrBusy
	}
	o.busy[project] = struct{}{}
	return func() {
		o.mu.Lock()
		delete(o.busy, project)
		o.mu.Unlock()
	}, nil
}

// UpRequest describes a project to bring up.
type UpRequest struct {
	Project string
	Name    string
	// Dir is the compose file's directory, for relative image paths.
	Dir  string
	File File
}

// Up creates the project's volumes and networks and runs its services in
// dependency order. The state is written before the first step and after
// each one, so whatever Up did before failing, or before the daemon died, is
// recorded for Down.
func (o *Orchestrator) Up(ctx context.Context, req UpRequest) (events []api.ComposeEvent, retErr error) {
	if err := ValidateProject(req.Project, req.Name); err != nil {
		return nil, err
	}
	f := req.File
	if err := ScopeResources(&f, req.Project); err != nil {
		return nil, err
	}
	ResolveImages(&f, req.Dir)
	order, err := TopologicalSort(f.Services)
	if err != nil {
		return nil, err
	}
	release, err := o.claim(req.Project)
	if err != nil {
		return nil, err
	}
	defer release()

	if _, err := o.store.Get(req.Project); err == nil {
		return nil, ErrExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	state := State{Project: req.Project, Name: req.Name, Services: map[string]string{}, ServiceNetworks: map[string]string{}, ServiceIPs: map[string]string{}}
	if err := o.store.Put(state); err != nil {
		return nil, err
	}
	defer func() {
		if err := o.store.Put(state); err != nil {
			if retErr == nil {
				retErr = fmt.Errorf("record state: %w", err)
			} else {
				retErr = fmt.Errorf("%w; record state: %w", retErr, err)
			}
		}
	}()
	record := func() error {
		if err := o.store.Put(state); err != nil {
			return fmt.Errorf("record state: %w", err)
		}
		return nil
	}
	emit := func(kind, name, id, msg string) {
		events = append(events, api.ComposeEvent{Kind: kind, Name: name, ID: id, Message: msg})
	}

	for _, volName := range sortedKeys(f.Volumes) {
		volCfg := f.Volumes[volName]
		exists, err := o.backend.VolumeExists(ctx, volName)
		if err != nil {
			return events, fmt.Errorf("volume %q: %w", volName, err)
		}
		if volCfg.External {
			if !exists {
				return events, fmt.Errorf("external volume %q does not exist", volName)
			}
			continue
		}
		if exists {
			// The name is scoped to this project, so the volume is the one
			// an earlier up created and a down without volumes kept: it
			// stays the project's, for a down with volumes to remove.
			state.CreatedVolumes = append(state.CreatedVolumes, volName)
			if err := record(); err != nil {
				return events, err
			}
			emit("volume-reused", volName, "", "")
			continue
		}
		size, err := volume.ParseSize(volCfg.DefaultSize())
		if err != nil {
			return events, fmt.Errorf("volume %q: %w", volName, err)
		}
		if err := o.backend.CreateVolume(ctx, volName, size); err != nil {
			return events, fmt.Errorf("create volume %q: %w", volName, err)
		}
		state.CreatedVolumes = append(state.CreatedVolumes, volName)
		if err := record(); err != nil {
			return events, err
		}
		emit("volume-created", volName, "", "")
	}

	for _, netName := range sortedKeys(f.Networks) {
		netCfg := f.Networks[netName]
		_, getErr := o.backend.Network(ctx, netName)
		if getErr != nil && !errors.Is(getErr, ErrNotFound) {
			return events, fmt.Errorf("network %q: %w", netName, getErr)
		}
		if netCfg.External {
			if getErr != nil {
				return events, fmt.Errorf("external network %q does not exist", netName)
			}
			continue
		}
		if getErr == nil {
			// As for volumes: left by a down that could not remove it.
			state.CreatedNetworks = append(state.CreatedNetworks, netName)
			if err := record(); err != nil {
				return events, err
			}
			emit("network-reused", netName, "", "")
			continue
		}
		driver := netCfg.Driver
		if driver == "" {
			driver = "bridge"
		}
		if err := o.backend.CreateNetwork(ctx, netName, netCfg.Subnet, driver); err != nil {
			return events, fmt.Errorf("create network %q: %w", netName, err)
		}
		state.CreatedNetworks = append(state.CreatedNetworks, netName)
		if err := record(); err != nil {
			return events, err
		}
		emit("network-created", netName, "", "")
	}

	for _, name := range order {
		svc := f.Services[name]
		params, err := ServiceRunParams(name, svc)
		if err != nil {
			return events, fmt.Errorf("service %q: %w", name, err)
		}
		if len(svc.Networks) > 0 {
			netName := svc.Networks[0]
			netInfo, err := o.backend.Network(ctx, netName)
			if err != nil {
				return events, fmt.Errorf("service %q network %q: %w", name, netName, err)
			}
			if svc.IP != "" {
				if err := validateStaticIP(svc.IP, netInfo.Subnet); err != nil {
					return events, fmt.Errorf("service %q: %w", name, err)
				}
			}
			params.NetworkName = netName
			params.BridgeName = netInfo.Bridge
			params.GatewayIP = netInfo.Gateway
			params.SubnetMask = subnetMask(netInfo.Subnet)
			params.IPAddress = svc.IP
			// A declared static IP is reserved and conflict-checked by the
			// daemon, which also allocates dynamic addresses.
			params.StaticIP = svc.IP != ""
		}
		info, err := o.backend.Run(ctx, req.Project, params)
		if err != nil {
			return events, fmt.Errorf("service %q: %w", name, err)
		}
		state.Services[name] = info.ID
		if params.NetworkName != "" {
			state.ServiceNetworks[name] = params.NetworkName
			state.ServiceIPs[name] = params.IPAddress
		}
		if err := record(); err != nil {
			return events, err
		}
		emit("service-started", name, info.ID, "")
		if svc.HealthCheck != "" {
			if err := o.waitHealthy(ctx, info.ID); err != nil {
				emit("warning", name, info.ID, fmt.Sprintf("service %q not healthy: %v", name, err))
			} else {
				emit("service-healthy", name, info.ID, "")
			}
		}
	}
	return events, nil
}

func (o *Orchestrator) waitHealthy(ctx context.Context, id string) error {
	deadline := time.NewTimer(o.HealthTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(o.HealthInterval)
	defer tick.Stop()
	for {
		info, err := o.backend.VM(ctx, id)
		if err != nil {
			return fmt.Errorf("get vm status: %w", err)
		}
		switch info.Health {
		case "healthy":
			return nil
		case "unhealthy":
			return errors.New("health check failed")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for health: %w", ctx.Err())
		case <-deadline.C:
			return fmt.Errorf("timed out after %s", o.HealthTimeout)
		case <-tick.C:
		}
	}
}

// DownRequest describes a project to take down.
type DownRequest struct {
	Project string
	Force   bool
	Volumes bool
}

// Down stops and removes the project's VMs and networks, and with Volumes
// its volumes. A service's VMs are the one recorded and any other the daemon
// started for it (see Backend.ProjectVMs). Each service is forgotten once its
// VMs are gone; what could not
// be removed stays recorded, with the error, for the next Down. The project
// is forgotten only when nothing is left. A project the store does not have
// is an error wrapping os.ErrNotExist.
func (o *Orchestrator) Down(ctx context.Context, req DownRequest) ([]api.ComposeEvent, error) {
	release, err := o.claim(req.Project)
	if err != nil {
		return nil, err
	}
	defer release()
	state, err := o.store.Get(req.Project)
	if err != nil {
		return nil, err
	}
	var events []api.ComposeEvent
	var failures []error
	// The recorded VM of each service, and any other VM the daemon started
	// for it: one that replaced it, or one started just before the daemon
	// died and could record it.
	unrecorded := map[string][]string{}
	owned, err := o.backend.ProjectVMs(ctx, req.Project)
	if err != nil {
		failures = append(failures, fmt.Errorf("list the project's VMs: %w", err))
	}
	for _, v := range owned {
		if recorded, ok := state.Services[v.Name]; !ok || recorded != v.ID {
			unrecorded[v.Name] = append(unrecorded[v.Name], v.ID)
		}
	}
	for _, name := range serviceNames(state.Services, unrecorded) {
		var ids []string
		recorded, isRecorded := state.Services[name]
		if isRecorded {
			ids = append(ids, recorded)
		}
		ids = append(ids, unrecorded[name]...)
		failed := false
		for _, id := range ids {
			if err := o.takeDown(ctx, id, req.Force); err != nil {
				failures = append(failures, fmt.Errorf("service %q: %w", name, err))
				failed = true
				continue
			}
			events = append(events, api.ComposeEvent{Kind: "service-stopped", Name: name, ID: id})
		}
		if failed || !isRecorded {
			continue
		}
		delete(state.Services, name)
		delete(state.ServiceIPs, name)
		delete(state.ServiceNetworks, name)
		if err := o.store.Put(state); err != nil {
			return events, fmt.Errorf("record state: %w", err)
		}
	}
	if req.Volumes {
		remaining := []string{}
		for _, name := range state.CreatedVolumes {
			if err := o.backend.RemoveVolume(ctx, name); err != nil {
				remaining = append(remaining, name)
				failures = append(failures, fmt.Errorf("volume %q: %w", name, err))
			}
		}
		state.CreatedVolumes = remaining
	}
	remaining := []string{}
	for _, name := range state.CreatedNetworks {
		if err := o.backend.RemoveNetwork(ctx, name); err != nil {
			remaining = append(remaining, name)
			failures = append(failures, fmt.Errorf("network %q: %w", name, err))
		}
	}
	state.CreatedNetworks = remaining
	if err := o.store.Put(state); err != nil {
		return events, fmt.Errorf("record state: %w", err)
	}
	if len(failures) > 0 {
		return events, joinFailures(failures)
	}
	if err := o.store.Delete(req.Project); err != nil {
		return events, err
	}
	return events, nil
}

// takeDown stops and removes a VM; one that is already gone is no error.
func (o *Orchestrator) takeDown(ctx context.Context, id string, force bool) error {
	if _, err := o.backend.VM(ctx, id); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if err := o.backend.StopVM(ctx, id, force); err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	if err := o.removeWhenStopped(ctx, id); err != nil {
		return fmt.Errorf("remove: %w", err)
	}
	return nil
}

// serviceNames lists, sorted, the services recorded or found.
func serviceNames(recorded map[string]string, found map[string][]string) []string {
	names := sortedKeys(recorded)
	for name := range found {
		if _, ok := recorded[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// removeWhenStopped removes a VM, retrying briefly while a graceful stop is
// still completing: a stop can return while the VM is still "stopping", and
// removing it then fails "must be stopped first".
func (o *Orchestrator) removeWhenStopped(ctx context.Context, id string) error {
	var err error
	for i := 0; i < o.RemoveAttempts; i++ {
		if err = o.backend.RemoveVM(ctx, id); err == nil || errors.Is(err, ErrNotFound) {
			return nil
		}
		if !strings.Contains(err.Error(), "must be stopped first") {
			return err
		}
		t := time.NewTimer(o.RemoveInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("%w (%w)", err, ctx.Err())
		case <-t.C:
		}
	}
	return err
}

// Get describes a project. A project the store does not have is an error
// wrapping os.ErrNotExist.
func (o *Orchestrator) Get(ctx context.Context, project string) (api.ComposeProject, error) {
	state, err := o.store.Get(project)
	if err != nil {
		return api.ComposeProject{}, err
	}
	return o.describe(ctx, state), nil
}

// List describes every project.
func (o *Orchestrator) List(ctx context.Context) ([]api.ComposeProject, error) {
	states, err := o.store.List()
	if err != nil {
		return nil, err
	}
	out := make([]api.ComposeProject, 0, len(states))
	for _, st := range states {
		out = append(out, o.describe(ctx, st))
	}
	return out, nil
}

func (o *Orchestrator) describe(ctx context.Context, state State) api.ComposeProject {
	p := api.ComposeProject{
		Project:  state.Project,
		Name:     state.Name,
		Services: []api.ComposeService{},
		Volumes:  state.CreatedVolumes,
		Networks: state.CreatedNetworks,
	}
	// A service is shown with its recorded VM unless that one is gone or
	// stopped while another VM the daemon started for the service runs.
	found := map[string][]api.VMInfo{}
	if owned, err := o.backend.ProjectVMs(ctx, state.Project); err == nil {
		for _, v := range owned {
			found[v.Name] = append(found[v.Name], v)
		}
	}
	names := map[string][]string{}
	for name := range found {
		names[name] = nil
	}
	for _, name := range serviceNames(state.Services, names) {
		svc := api.ComposeService{Service: name, ID: state.Services[name], State: "unknown", Network: state.ServiceNetworks[name], IP: state.ServiceIPs[name]}
		var candidates []api.VMInfo
		if svc.ID != "" {
			if info, err := o.backend.VM(ctx, svc.ID); err == nil {
				candidates = append(candidates, info)
			}
		}
		for _, v := range found[name] {
			if v.ID != svc.ID {
				candidates = append(candidates, v)
			}
		}
		if len(candidates) > 0 {
			pick := candidates[0]
			for _, c := range candidates {
				if c.State == "running" {
					pick = c
					break
				}
			}
			svc.ID, svc.State, svc.Health = pick.ID, pick.State, pick.Health
		}
		p.Services = append(p.Services, svc)
	}
	return p
}

// Replaced records that the daemon replaced the VM oldID with newID, as
// `jerboa start` does to boot a stopped VM: the project whose service
// recorded oldID records newID. A VM no project records is no error. The
// project is claimed as for up and down, so ErrBusy is returned while one
// of those runs.
func (o *Orchestrator) Replaced(oldID, newID string) error {
	project, ok, err := o.store.ProjectOf(oldID)
	if err != nil || !ok {
		return err
	}
	return o.replace(project, oldID, newID)
}

func (o *Orchestrator) replace(project, oldID, newID string) error {
	release, err := o.claim(project)
	if err != nil {
		return err
	}
	defer release()
	state, err := o.store.Get(project)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	service := ""
	for name, id := range state.Services {
		if id == oldID {
			service = name
		}
	}
	if service == "" {
		return nil
	}
	state.Services[service] = newID
	if err := o.store.Put(state); err != nil {
		return fmt.Errorf("record the replaced VM of service %q: %w", service, err)
	}
	return nil
}

// Import takes over a project state a client kept. The state must pass
// CheckState, and each VM it names that still exists must be the VM of the
// service it is recorded for. Importing what the store already holds is a
// no-op. Importing anything else over an existing project is refused unless
// replace is set: the client then knows the state to be newer than the
// store's, as when an earlier CLI changed the stack after a downgrade.
func (o *Orchestrator) Import(ctx context.Context, state State, replace bool) (api.ComposeProject, error) {
	if err := CheckState(state); err != nil {
		return api.ComposeProject{}, err
	}
	release, err := o.claim(state.Project)
	if err != nil {
		return api.ComposeProject{}, err
	}
	defer release()
	for _, name := range sortedKeys(state.Services) {
		id := state.Services[name]
		info, err := o.backend.VM(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return api.ComposeProject{}, fmt.Errorf("service %q: %w", name, err)
		}
		if info.Name != name {
			return api.ComposeProject{}, fmt.Errorf("%q is not the ID of the VM of service %q", id, name)
		}
		// A VM the daemon started for another project is that project's,
		// whatever its name.
		owner, err := o.backend.Owner(ctx, id)
		if err != nil {
			return api.ComposeProject{}, fmt.Errorf("service %q: %w", name, err)
		}
		if owner != "" && owner != state.Project {
			return api.ComposeProject{}, fmt.Errorf("%q is the VM of service %q of another compose project", id, name)
		}
	}
	if state.Services == nil {
		state.Services = map[string]string{}
	}
	existing, err := o.store.Get(state.Project)
	switch {
	case err == nil:
		if sameState(existing, state) {
			return o.describe(ctx, existing), nil
		}
		if !replace {
			return api.ComposeProject{}, fmt.Errorf("the daemon already keeps a different state for this project; take it down first")
		}
	case !errors.Is(err, os.ErrNotExist):
		return api.ComposeProject{}, err
	}
	if err := o.store.Put(state); err != nil {
		return api.ComposeProject{}, err
	}
	return o.describe(ctx, state), nil
}

// sameState compares two states, ignoring the display name and the
// difference between an empty and a missing map or list.
func sameState(a, b State) bool {
	norm := func(s State) string {
		s.Name = ""
		for _, m := range []*map[string]string{&s.Services, &s.ServiceNetworks, &s.ServiceIPs} {
			if len(*m) == 0 {
				*m = nil
			}
		}
		if len(s.CreatedVolumes) == 0 {
			s.CreatedVolumes = nil
		}
		if len(s.CreatedNetworks) == 0 {
			s.CreatedNetworks = nil
		}
		data, _ := json.Marshal(s) // a struct of strings, maps and slices always marshals
		return string(data)
	}
	return norm(a) == norm(b)
}

// validateStaticIP checks that a service's static IP is a valid address inside
// the network's subnet (a CIDR like "10.100.0.0/24").
func validateStaticIP(ip, subnet string) error {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return fmt.Errorf("%q is not a valid IP address", ip)
	}
	_, ipNet, err := net.ParseCIDR(subnet)
	if err != nil {
		return fmt.Errorf("network subnet %q is not valid CIDR: %w", subnet, err)
	}
	if !ipNet.Contains(parsed) {
		return fmt.Errorf("%q is outside the network subnet %s", ip, subnet)
	}
	return nil
}

// subnetMask returns the prefix length of a CIDR ("10.100.0.0/24" → "24"),
// defaulting to 24.
func subnetMask(cidr string) string {
	if _, mask, ok := strings.Cut(cidr, "/"); ok {
		return mask
	}
	return "24"
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// joinFailures reports every failure of a down on one line.
func joinFailures(failures []error) error {
	msgs := make([]string, len(failures))
	for i, f := range failures {
		msgs[i] = f.Error()
	}
	return errors.New(strings.Join(msgs, "; "))
}
