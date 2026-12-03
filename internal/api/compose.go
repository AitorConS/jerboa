package api

import (
	"context"
	"errors"
)

// CodeComposeBusy is returned when another compose up, down or import of the
// same project is in progress.
const CodeComposeBusy = -32005

// IsComposeBusy reports whether err says the compose project is busy.
func IsComposeBusy(err error) bool {
	var rpc *RPCError
	return errors.As(err, &rpc) && rpc != nil && rpc.Code == CodeComposeBusy
}

// ComposeState is what compose up created for a project: the VM of each
// service and the networks and volumes the project owns. The daemon keeps one
// per project; earlier clients kept it in a file of their own, which is the
// same JSON.
type ComposeState struct {
	// Project identifies the project. Its digest scopes the names of the
	// networks and volumes the project owns.
	Project string `json:"project"`
	// Name is what the project is shown as, such as its compose file's path.
	Name            string            `json:"name,omitempty"`
	Services        map[string]string `json:"services"`
	ServiceNetworks map[string]string `json:"service_networks,omitempty"`
	ServiceIPs      map[string]string `json:"service_ips,omitempty"`
	CreatedVolumes  []string          `json:"created_volumes,omitempty"`
	CreatedNetworks []string          `json:"created_networks,omitempty"`
}

// ComposeUpParams asks the daemon to bring a compose project up.
type ComposeUpParams struct {
	// Project identifies the project; see ComposeState.Project.
	Project string `json:"project"`
	// Name is what the project is shown as.
	Name string `json:"name,omitempty"`
	// Dir is the compose file's directory as the daemon sees it. Relative
	// image paths are resolved against it; without it they are refused.
	Dir string `json:"dir,omitempty"`
	// File is the compose file's content (YAML).
	File string `json:"file"`
}

// ComposeProjectParams names a compose project.
type ComposeProjectParams struct {
	Project string `json:"project"`
}

// ComposeDownParams asks the daemon to take a compose project down.
type ComposeDownParams struct {
	Project string `json:"project"`
	// Force kills the service VMs instead of stopping them.
	Force bool `json:"force,omitempty"`
	// Volumes also removes the volumes the project created.
	Volumes bool `json:"volumes,omitempty"`
}

// ComposeImportParams hands the daemon a project state a client kept, so the
// daemon takes over the stack it describes.
type ComposeImportParams struct {
	State ComposeState `json:"state"`
	// Replace takes the state over a different one the daemon keeps for the
	// project: the client knows its own to be newer.
	Replace bool `json:"replace,omitempty"`
}

// ComposeService is one service of a compose project and the state of its VM.
type ComposeService struct {
	Service string `json:"service"`
	ID      string `json:"id"`
	// State is the VM's state, or "unknown" when the daemon has no such VM.
	State   string `json:"state"`
	Health  string `json:"health,omitempty"`
	Network string `json:"network,omitempty"`
	IP      string `json:"ip,omitempty"`
}

// ComposeProject describes a compose project the daemon keeps.
type ComposeProject struct {
	Project  string           `json:"project"`
	Name     string           `json:"name,omitempty"`
	Services []ComposeService `json:"services"`
	Volumes  []string         `json:"volumes,omitempty"`
	Networks []string         `json:"networks,omitempty"`
}

// ComposeEvent is one step compose up or down took, for the client to show.
type ComposeEvent struct {
	// Kind is volume-created, volume-reused, network-created,
	// network-reused, service-started, service-healthy, service-stopped or
	// warning.
	Kind    string `json:"kind"`
	Name    string `json:"name,omitempty"`
	ID      string `json:"id,omitempty"`
	Message string `json:"message,omitempty"`
}

// ComposeResult is the answer to Compose.Up and Compose.Down. A call that
// failed before it changed anything is an RPC error; one that failed after
// some steps answers with the steps it took and Error set, so the client can
// show both. A result with Error set is a failed call.
type ComposeResult struct {
	Events []ComposeEvent `json:"events"`
	Error  string         `json:"error,omitempty"`
}

// ComposeUp brings a compose project up. The daemon records the project as it
// goes, so after a failure ComposeGet shows what was started and ComposeDown
// takes it down. Check the result's Error as well as the error returned.
func (c *Client) ComposeUp(ctx context.Context, p ComposeUpParams) (ComposeResult, error) {
	var r ComposeResult
	err := c.call(ctx, "Compose.Up", p, &r)
	return r, err
}

// ComposeDown stops and removes a project's VMs and networks, and with
// Volumes its volumes. A project the daemon does not keep is a not-found
// error (IsNotFound). Check the result's Error as well: what could not be
// removed stays recorded for the next ComposeDown.
func (c *Client) ComposeDown(ctx context.Context, p ComposeDownParams) (ComposeResult, error) {
	var r ComposeResult
	err := c.call(ctx, "Compose.Down", p, &r)
	return r, err
}

// ComposeGet describes one project. A project the daemon does not keep is a
// not-found error (IsNotFound).
func (c *Client) ComposeGet(ctx context.Context, project string) (ComposeProject, error) {
	var r ComposeProject
	err := c.call(ctx, "Compose.Get", ComposeProjectParams{Project: project}, &r)
	return r, err
}

// ComposeList describes every project the daemon keeps.
func (c *Client) ComposeList(ctx context.Context) ([]ComposeProject, error) {
	var r []ComposeProject
	err := c.call(ctx, "Compose.List", nil, &r)
	return r, err
}

// ComposeImport hands the daemon a project state kept by a client. Importing
// a state the daemon already holds unchanged succeeds again; a different one
// replaces the daemon's only with replace set.
func (c *Client) ComposeImport(ctx context.Context, state ComposeState, replace bool) (ComposeProject, error) {
	var r ComposeProject
	err := c.call(ctx, "Compose.Import", ComposeImportParams{State: state, Replace: replace}, &r)
	return r, err
}
