//go:build linux || (darwin && arm64) || (windows && amd64)

// Package vmdns resolves the names of this daemon's VMs (ID, name, aliases)
// to their addresses on jerboa networks, from the VM manager's in-memory
// state. The daemon's guest DNS server and its DNS.* RPCs answer from it.
package vmdns

import (
	"fmt"
	"slices"
	"strings"

	"github.com/AitorConS/jerboa/internal/naming"
	"github.com/AitorConS/jerboa/internal/vm"
)

// VMSource provides access to VMs for DNS-like name resolution.
type VMSource interface {
	List() []*vm.VM
}

// Record describes a resolvable VM name inside a network scope.
type Record struct {
	Aliases []string `json:"aliases,omitempty"`
	Name    string   `json:"name"`
	Network string   `json:"network"`
	IP      string   `json:"ip"`
	VMID    string   `json:"vm_id"`
}

// Resolver resolves VM names to IP addresses using in-memory VM state.
type Resolver struct {
	vms VMSource
}

// NewResolver creates a Resolver backed by a VM source.
func NewResolver(vms VMSource) *Resolver {
	return &Resolver{vms: vms}
}

// Resolve returns a DNS record for name and optional network.
// Accepted names are VM ID, VM name and aliases (including dotted aliases).
// Literal matches within the network precede the host.network fallback.
// When network is empty, dotted queries infer the network from their suffix.
func (r *Resolver) Resolve(name, network string) (Record, error) {
	if strings.TrimSpace(name) == "" {
		return Record{}, fmt.Errorf("name must not be empty")
	}
	matches, host, network := r.lookup(name, network)
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 && network == "" {
		return Record{}, fmt.Errorf("record %q is ambiguous across networks; specify network", host)
	}
	if network != "" {
		return Record{}, fmt.Errorf("record %q not found in network %q", host, network)
	}
	return Record{}, fmt.Errorf("record %q not found", host)
}

// ResolveAll returns all DNS records matching a name within a network scope.
// For services with multiple replicas, this returns all healthy replica IPs,
// enabling round-robin DNS load balancing.
func (r *Resolver) ResolveAll(name, network string) ([]Record, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("name must not be empty")
	}
	matches, host, network := r.lookup(name, network)
	if len(matches) == 0 {
		if network != "" {
			return nil, fmt.Errorf("record %q not found in network %q", host, network)
		}
		return nil, fmt.Errorf("record %q not found", host)
	}
	return matches, nil
}

// lookup gives literal names/aliases priority in the caller's network. Only
// absent literal matches fall back to host.network, where network is the
// caller's own, by its full name or the one its compose file gives it; an
// explicit network never changes scope. Unscoped dotted queries retain suffix-based network selection.
//
// Names, VM IDs, aliases and the network suffix match regardless of letter
// case, as DNS names do: a guest resolver may change the case of a question
// (0x20 randomization), and a case variant of a name the network owns must
// not be taken for a name nobody owns and sent to the upstream resolver. The
// network filter itself stays exact, so case never joins two networks.
func (r *Resolver) lookup(name, network string) ([]Record, string, string) {
	host, scope := splitScopedName(name)
	if network == "" {
		network = scope
	}
	records := r.records(network)
	match := func(query string) []Record {
		var matches []Record
		for _, rec := range records {
			if strings.EqualFold(rec.Name, query) || strings.EqualFold(rec.VMID, query) ||
				slices.ContainsFunc(rec.Aliases, func(a string) bool { return strings.EqualFold(a, query) }) {
				matches = append(matches, rec)
			}
		}
		return matches
	}
	if matches := match(name); len(matches) > 0 {
		return matches, name, network
	}
	// A guest names a network as its compose file does ("db.backend"), while
	// the network itself carries the project-scoped name.
	if scope != "" && (strings.EqualFold(scope, network) || strings.EqualFold(scope, naming.ComposeLocalName(network))) {
		return match(host), host, network
	}
	return nil, name, network
}

// List returns all resolvable records, optionally filtered by network.
func (r *Resolver) List(network string) []Record {
	return r.records(network)
}

// NetworkForIP scopes guest DNS to the network holding the source address.
// A starting guest may query DNS before readiness is observed by the manager;
// its reserved address already belongs to that network. Service records still
// require StateRunning so this does not publish a service before it is ready.
func (r *Resolver) NetworkForIP(ip string) string {
	if strings.TrimSpace(ip) == "" {
		return ""
	}
	for _, v := range r.vms.List() {
		if v == nil {
			continue
		}
		state := v.GetState()
		if (state == vm.StateStarting || state == vm.StateRunning) && v.Cfg.IPAddress == ip {
			return v.Cfg.NetworkName
		}
	}
	return ""
}

func (r *Resolver) records(network string) []Record {
	vms := r.vms.List()
	out := make([]Record, 0, len(vms))
	for _, v := range vms {
		rec, ok := vmToRecord(v)
		if !ok {
			continue
		}
		if network != "" && rec.Network != network {
			continue
		}
		out = append(out, rec)
	}
	return out
}

func vmToRecord(v *vm.VM) (Record, bool) {
	if v == nil {
		return Record{}, false
	}
	if v.GetState() != vm.StateRunning {
		return Record{}, false
	}
	if v.Cfg.NetworkName == "" || v.Cfg.IPAddress == "" {
		return Record{}, false
	}
	name := v.Cfg.Name
	if name == "" {
		name = v.ID
	}
	return Record{
		Name:    name,
		Aliases: append([]string(nil), v.Cfg.NetworkAliases...),
		Network: v.Cfg.NetworkName,
		IP:      v.Cfg.IPAddress,
		VMID:    v.ID,
	}, true
}

func splitScopedName(name string) (host, network string) {
	parts := strings.Split(name, ".")
	if len(parts) < 2 {
		return name, ""
	}
	host = strings.Join(parts[:len(parts)-1], ".")
	network = parts[len(parts)-1]
	return host, network
}
