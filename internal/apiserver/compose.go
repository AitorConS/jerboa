//go:build linux || (darwin && arm64) || (windows && amd64)

package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/compose"
	"github.com/AitorConS/jerboa/internal/vm"
)

// SetComposeStore attaches the daemon's compose project store, enabling the
// Compose.* methods.
func (s *Server) SetComposeStore(store *compose.Store) {
	s.compose = compose.NewOrchestrator(store, composeBackend{s: s})
}

func composeRPCError(err error) *api.RPCError {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return &api.RPCError{Code: api.CodeNotFound, Message: err.Error()}
	case errors.Is(err, compose.ErrBusy):
		return &api.RPCError{Code: api.CodeComposeBusy, Message: err.Error()}
	}
	return &api.RPCError{Code: -32000, Message: err.Error()}
}

func (s *Server) handleCompose(ctx context.Context, method string, raw json.RawMessage) (any, *api.RPCError) {
	if s.compose == nil {
		// Not "method not found": clients read that as a daemon too old to
		// have the method, and this one has it but could not open its store.
		return nil, &api.RPCError{Code: -32000, Message: "the daemon's compose store is unavailable; see the jerboad log"}
	}
	invalid := func(err error) *api.RPCError {
		return &api.RPCError{Code: -32602, Message: "invalid compose parameters: " + err.Error()}
	}
	switch method {
	case "Compose.Up":
		var p api.ComposeUpParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalid(err)
		}
		if err := compose.ValidateProject(p.Project, p.Name); err != nil {
			return nil, invalid(err)
		}
		// Relative images resolve against Dir, which must not depend on
		// the daemon's own working directory.
		if p.Dir != "" && !filepath.IsAbs(p.Dir) {
			return nil, invalid(fmt.Errorf("dir %q must be absolute", p.Dir))
		}
		if len(p.File) > compose.MaxFileSize {
			return nil, invalid(fmt.Errorf("compose file larger than %d bytes", compose.MaxFileSize))
		}
		f, err := compose.Parse([]byte(p.File))
		if err != nil {
			return nil, invalid(err)
		}
		events, err := s.compose.Up(ctx, compose.UpRequest{Project: p.Project, Name: p.Name, Dir: p.Dir, File: f})
		return composeResult(events, err)
	case "Compose.Down":
		var p api.ComposeDownParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalid(err)
		}
		if err := compose.ValidateProject(p.Project, ""); err != nil {
			return nil, invalid(err)
		}
		events, err := s.compose.Down(ctx, compose.DownRequest{Project: p.Project, Force: p.Force, Volumes: p.Volumes})
		return composeResult(events, err)
	case "Compose.Get":
		var p api.ComposeProjectParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalid(err)
		}
		if err := compose.ValidateProject(p.Project, ""); err != nil {
			return nil, invalid(err)
		}
		project, err := s.compose.Get(ctx, p.Project)
		if err != nil {
			return nil, composeRPCError(err)
		}
		return project, nil
	case "Compose.List":
		projects, err := s.compose.List(ctx)
		if err != nil {
			return nil, composeRPCError(err)
		}
		return projects, nil
	case "Compose.Import":
		var p api.ComposeImportParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalid(err)
		}
		project, err := s.compose.Import(ctx, p.State, p.Replace)
		if err != nil {
			return nil, composeRPCError(err)
		}
		return project, nil
	}
	return nil, &api.RPCError{Code: -32601, Message: "method not found: " + method}
}

// composeResult answers an up or a down: an RPC error when it failed before
// taking any step, otherwise the steps it took and, if it then failed, why.
func composeResult(events []api.ComposeEvent, err error) (any, *api.RPCError) {
	if err != nil && len(events) == 0 {
		return nil, composeRPCError(err)
	}
	r := api.ComposeResult{Events: events}
	if r.Events == nil {
		r.Events = []api.ComposeEvent{}
	}
	if err != nil {
		r.Error = err.Error()
	}
	return r, nil
}

// composeBackend runs compose steps through the same handlers as the
// matching RPCs, so a compose project gets every check a client calling them
// one by one would: image path ownership (the context carries the caller),
// volume and network in-use checks, IP reservation.
type composeBackend struct{ s *Server }

// handlerErr turns a handler's error into an error, keeping it nil when it is.
func handlerErr(e *api.RPCError) error {
	if e == nil {
		return nil
	}
	return e
}

func (b composeBackend) VolumeExists(_ context.Context, name string) (bool, error) {
	if b.s.volStore == nil {
		return false, errors.New("volume store disabled")
	}
	_, err := b.s.volStore.Get(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err //nolint:wrapcheck // the orchestrator adds the volume name
	}
	return true, nil
}

func (b composeBackend) CreateVolume(_ context.Context, name string, size int64) error {
	_, e := b.s.handleVolume("Volume.Create", mustJSON(api.VolumeCreateParams{Name: name, SizeBytes: size}))
	return handlerErr(e)
}

func (b composeBackend) RemoveVolume(_ context.Context, name string) error {
	_, e := b.s.handleVolumeRemove(mustJSON(api.VolumeRemoveParams{Name: name}))
	if e != nil && e.Code == api.CodeNotFound {
		return nil
	}
	return handlerErr(e)
}

func (b composeBackend) Network(_ context.Context, name string) (api.NetworkInfo, error) {
	if b.s.netStore == nil {
		return api.NetworkInfo{}, errors.New("network store disabled")
	}
	n, err := b.s.netStore.Get(name)
	if errors.Is(err, os.ErrNotExist) {
		return api.NetworkInfo{}, fmt.Errorf("network %q: %w", name, compose.ErrNotFound)
	}
	if err != nil {
		return api.NetworkInfo{}, err //nolint:wrapcheck // the store names the network
	}
	return networkToInfo(n), nil
}

func (b composeBackend) CreateNetwork(_ context.Context, name, subnet, driver string) error {
	if b.s.netStore == nil {
		return errors.New("network store disabled")
	}
	_, e := b.s.handleNetworkCreate(mustJSON(api.NetworkCreateParams{Name: name, Subnet: subnet, Driver: driver}))
	return handlerErr(e)
}

func (b composeBackend) RemoveNetwork(ctx context.Context, name string) error {
	if _, err := b.Network(ctx, name); errors.Is(err, compose.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	_, e := b.s.handleNetworkRemove(mustJSON(struct {
		Name string `json:"name"`
	}{Name: name}))
	return handlerErr(e)
}

// composeOwnerKey carries, from compose to handleRun, the project and
// service a VM is started for. Only the daemon sets it: a client cannot
// make a VM part of a project.
type composeOwnerKey struct{}

// composeOwnerOf returns the compose project and service ctx starts a VM
// for, or nil.
func composeOwnerOf(ctx context.Context) *vm.ComposeOwner {
	if owner, ok := ctx.Value(composeOwnerKey{}).(vm.ComposeOwner); ok {
		return &owner
	}
	return nil
}

func (b composeBackend) Run(ctx context.Context, project string, p api.RunParams) (api.VMInfo, error) {
	ctx = context.WithValue(ctx, composeOwnerKey{}, vm.ComposeOwner{Project: project, Service: p.Name})
	result, e := b.s.handleRun(ctx, mustJSON(p))
	if e != nil {
		return api.VMInfo{}, e
	}
	info, ok := result.(api.VMInfo)
	if !ok {
		return api.VMInfo{}, fmt.Errorf("run returned %T", result)
	}
	return info, nil
}

func (b composeBackend) VM(_ context.Context, id string) (api.VMInfo, error) {
	// Get also resolves names and ID prefixes; only the VM with exactly this
	// ID is the one compose recorded.
	v, err := b.s.mgr.Get(id)
	if err != nil || v.ID != id {
		return api.VMInfo{}, fmt.Errorf("vm %s: %w", id, compose.ErrNotFound)
	}
	return toInfo(v), nil
}

func (b composeBackend) ProjectVMs(_ context.Context, project string) ([]api.VMInfo, error) {
	var out []api.VMInfo
	for _, v := range b.s.mgr.List() {
		if v.Cfg.Compose != nil && v.Cfg.Compose.Project == project {
			info := toInfo(v)
			info.Name = v.Cfg.Compose.Service
			out = append(out, info)
		}
	}
	return out, nil
}

func (b composeBackend) Owner(_ context.Context, id string) (string, error) {
	v, err := b.s.mgr.Get(id)
	if err != nil || v.ID != id {
		return "", fmt.Errorf("vm %s: %w", id, compose.ErrNotFound)
	}
	if v.Cfg.Compose == nil {
		return "", nil
	}
	return v.Cfg.Compose.Project, nil
}

func (b composeBackend) StopVM(ctx context.Context, id string, force bool) error {
	_, e := b.s.handleStop(ctx, mustJSON(api.StopParams{ID: id, Force: force}))
	return handlerErr(e)
}

func (b composeBackend) RemoveVM(ctx context.Context, id string) error {
	return b.s.removeVM(ctx, id)
}

// mustJSON encodes the parameters of a handler call. They are structs of
// strings, numbers and slices, which always encode.
func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("apiserver: encode %T: %v", v, err))
	}
	return raw
}
