//go:build linux || (darwin && arm64) || (windows && amd64)

package apiserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/compose"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/metrics"
	"github.com/AitorConS/jerboa/internal/netconst"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/registry/cas"
	"github.com/AitorConS/jerboa/internal/registry/transfer"
	"github.com/AitorConS/jerboa/internal/tools"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/vmdns"
	"github.com/AitorConS/jerboa/internal/volume"
)

// Server listens on a Unix socket and dispatches JSON-RPC requests to a
// vm.Manager.
type Server struct {
	mgr        vm.Manager
	netStore   *network.Store
	listener   net.Listener
	shutdownFn func()
	version    string
	// hypervisor is what Daemon.Version says this daemon runs and why.
	hypervisor api.DaemonHypervisor
	// kernelDir holds the kernel-version.txt naming the kernel VMs boot;
	// empty when that kernel did not come from a toolset with a marker.
	kernelDir string
	resolver  *vmdns.Resolver
	imgStore  *image.Store
	volStore  *volume.Store
	// compose runs the Compose.* methods; nil disables them.
	compose      *compose.Orchestrator
	mkfsMu       sync.Mutex
	mkfsResolver func(context.Context) (image.MkfsFunc, error)
	mkfsCached   image.MkfsFunc
	// burrow makes images for the Rust kernel; nil when the daemon has no
	// burrow tool.
	burrow image.BurrowFunc
	// recipes holds build inputs and image recipes; nil disables recording.
	recipes    *cas.Store
	toolsetFor func(platform string) (*image.Toolset, error)
	// registryMkfs returns the mkfs of a toolset version, for registry
	// pushes (dry run) and pulls (assembly).
	registryMkfs transfer.MkfsFor
	volFmtMu     sync.Mutex
	volFmtResolv func(context.Context) (volume.Formatter, error)
	volFmtCached volume.Formatter
	volSeedMu    sync.Mutex
	volSeedResol func(context.Context) (volume.Seeder, error)
	volSeedCache volume.Seeder
	authToken    string
	// handshakes bounds the connections that have not authenticated yet, and
	// pending lists them per peer (handshakePeer), oldest first, so no single
	// peer can hold every slot and a full peer gives up its oldest one.
	handshakes chan struct{}
	pendingMu  sync.Mutex
	pending    map[string][]*pendingHandshake
	// peerOf names the peer of a connection; nil means handshakePeer.
	peerOf func(net.Conn) string
	// handshakeTimeout and authFailureDelay default to the constants above.
	handshakeTimeout time.Duration
	authFailureDelay time.Duration
	collectors       *metrics.Collectors
	startingMu       sync.Mutex
	starting         map[string]struct{}
	// nameMu serializes the VM-name uniqueness check with VM creation so two
	// concurrent runs cannot both register the same name.
	nameMu     sync.Mutex
	resourceMu sync.Mutex
	// paths is where the daemon's data lives, for System.DF/Prune/Check.
	paths SystemPaths
}

// createUnique registers a VM, rejecting a name already held by another VM
// (Docker-like semantics). A duplicate name makes name-based addressing
// ambiguous and breaks DNS resolution of that name entirely, so it must be
// refused at run time. The check and the create are done under nameMu so
// concurrent same-name runs cannot race past it. Internal restart/replace paths
// create replacements directly on the store and intentionally bypass this, so a
// legitimate same-name replacement of a stopped VM still works.
func (s *Server) createUnique(ctx context.Context, cfg vm.Config) (*vm.VM, error) {
	if cfg.Name == "" {
		return s.mgr.Create(ctx, cfg)
	}
	s.nameMu.Lock()
	defer s.nameMu.Unlock()
	for _, existing := range s.mgr.List() {
		if existing.Cfg.Name == cfg.Name {
			return nil, fmt.Errorf("vm name %q is already in use", cfg.Name)
		}
	}
	return s.mgr.Create(ctx, cfg)
}

// SetCollectors attaches Prometheus collectors so VM start/stop/kill RPCs
// increment lifecycle counters. Optional: nil-safe when metrics are disabled.
func (s *Server) SetCollectors(c *metrics.Collectors) {
	s.collectors = c
}

// SetHypervisor records the hypervisor this daemon runs, why, and whether the
// host could run Firecracker, for Daemon.Version. Call once before Serve.
func (s *Server) SetHypervisor(h api.DaemonHypervisor) {
	s.hypervisor = h
}

// SetKernelDir names the toolset directory whose kernel-version.txt
// describes the kernel this daemon boots, for Daemon.Version. The marker is
// read on every call so a kernel updated in place is reported as it is. Leave
// it unset when the kernel was given by path and its version is unknown.
func (s *Server) SetKernelDir(dir string) {
	s.kernelDir = dir
}

// SetAuthToken requires every connection to authenticate via an Auth.Hello
// handshake carrying token before any other method is dispatched. An empty
// token (the default) disables authentication. Call once before Serve.
func (s *Server) SetAuthToken(token string) {
	s.authToken = token
}

// SetVolumeStore attaches the daemon's volume store, enabling Volume.Seed to
// resolve and validate store-owned volume disk paths server-side.
func (s *Server) SetVolumeStore(store *volume.Store) {
	s.volStore = store
}

// NewServer creates a Server that will listen on endpoint. The endpoint may
// carry a scheme (unix:// or tcp://); a bare value is treated as a Unix socket
// path. For unix endpoints any stale socket file is removed before binding.
// shutdownFn is called (in a goroutine) when a Daemon.Shutdown RPC is received;
// pass nil to disable remote shutdown.
// version is returned by Daemon.Version RPC; pass "" if unknown.
func NewServer(mgr vm.Manager, netStore *network.Store, endpoint string, shutdownFn func(), version string) (*Server, error) {
	l, err := api.Listen(endpoint)
	if err != nil {
		return nil, err
	}
	return &Server{mgr: mgr, netStore: netStore, listener: l, shutdownFn: shutdownFn, version: version, resolver: vmdns.NewResolver(mgr), handshakes: make(chan struct{}, maxPendingHandshake),
		handshakeTimeout: handshakeTimeout, authFailureDelay: authFailureDelay}, nil
}

// Serve accepts connections and handles them until ctx is canceled.
func (s *Server) Serve(ctx context.Context) error {
	if s.netStore != nil {
		live := make(map[string]bool)
		leases := make(map[string][]string)
		for _, v := range s.mgr.List() {
			live[v.ID] = true
			if v.Cfg.NetworkName != "" && v.Cfg.IPAddress != "" {
				leases[v.Cfg.NetworkName] = append(leases[v.Cfg.NetworkName], v.Cfg.IPAddress)
			}
		}
		if err := s.netStore.RecoverReleases(live); err != nil {
			_ = s.listener.Close()
			return fmt.Errorf("recover network leases: %w", err)
		}
		// A lease file lost to a power cut was rebuilt empty: every address a
		// registered VM holds goes back in before any request can take it.
		s.netStore.ReclaimLeases(leases)
	}
	go func() {
		<-ctx.Done()
		if err := s.listener.Close(); err != nil {
			slog.Warn("api server close listener", "err", err)
		}
	}()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil //nolint:nilerr // ctx cancellation is graceful shutdown — not an error
			}
			return fmt.Errorf("api server accept: %w", err)
		}
		go s.handle(ctx, conn)
	}
}

// Limits on what an unauthenticated peer can make the daemon hold: a client
// that has not completed Auth.Hello gets a small read budget, a deadline, and
// one of a bounded number of handshake slots, so it cannot exhaust memory or
// connections before proving it holds the token. An authenticated request is
// still bounded, generously, so a single malformed message cannot do the same.
const (
	preAuthReadLimit    = 64 << 10
	requestReadLimit    = 64 << 20
	maxPendingHandshake = 64
	maxPendingPerPeer   = 8
	handshakeTimeout    = 5 * time.Second
	// authFailureDelay slows down token guessing: every failed handshake costs
	// the peer this long before the connection is closed.
	authFailureDelay = 500 * time.Millisecond
)

// budgetReader caps how many bytes the JSON decoder may pull from the
// connection for the current request. It wraps only the decoder: streaming
// methods read the connection directly once dispatched.
type budgetReader struct {
	r io.Reader
	n int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	if b.n <= 0 {
		return 0, errRequestTooLarge
	}
	if int64(len(p)) > b.n {
		p = p[:b.n]
	}
	n, err := b.r.Read(p)
	b.n -= int64(n)
	return n, err //nolint:wrapcheck // passthrough reader
}

var errRequestTooLarge = fmt.Errorf("request too large")

func (s *Server) handle(ctx context.Context, conn net.Conn) {
	budget := &budgetReader{r: conn}
	dec := json.NewDecoder(budget)
	enc := json.NewEncoder(conn)
	// currentReqID is the ID of the request being processed; the panic handler
	// uses it to address the error response. Safe without synchronization: the
	// loop below and the deferred recover run in the same goroutine.
	var currentReqID int64
	// A panic in any handler must never crash the daemon: recover here, log the
	// stack, and try to return an error to the client instead of resetting the
	// connection (which surfaces to the CLI as "decode response: EOF"). The
	// deferred conn.Close still runs.
	defer func() {
		if r := recover(); r != nil {
			slog.Error("api server: recovered panic in handler", "panic", r, "stack", string(debug.Stack()))
			_ = enc.Encode(api.Response{JSONRPC: "2.0", ID: currentReqID, Error: &api.RPCError{Code: -32603, Message: fmt.Sprintf("internal error: %v", r)}})
		}
		// A connection that lost its handshake slot to a newer one of its
		// peer is closed already.
		if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			slog.Warn("api server close conn", "err", err)
		}
	}()
	if s.authToken != "" {
		peerOf := s.peerOf
		if peerOf == nil {
			peerOf = handshakePeer
		}
		peer := peerOf(conn)
		h, ok := s.claimHandshake(peer, conn)
		if !ok {
			slog.Warn("api server: too many pending handshakes; dropping connection", "remote", conn.RemoteAddr().String(), "peer", peer)
			_ = enc.Encode(api.Response{JSONRPC: "2.0", Error: &api.RPCError{Code: api.ErrCodeBusy, Message: "daemon busy: too many connections waiting to authenticate; retry shortly"}})
			return
		}
		defer s.releaseHandshake(h)
		if s.handshakeTimeout > 0 {
			_ = conn.SetReadDeadline(time.Now().Add(s.handshakeTimeout))
		}
		// The slot is given up before the client hears it is in, and an
		// evicted connection is not let in.
		if !s.handshake(conn, budget, dec, enc, &currentReqID, func() bool { return s.releaseHandshake(h) }) {
			return
		}
		_ = conn.SetReadDeadline(time.Time{})
	}
	for {
		budget.n = requestReadLimit
		if !dec.More() {
			return
		}
		var req api.Request
		if err := dec.Decode(&req); err != nil {
			return
		}
		currentReqID = req.ID
		result, rpcErr := s.dispatch(ctx, &req, conn, dec)
		if result == attachHandled {
			return
		}
		resp := api.Response{JSONRPC: "2.0", ID: req.ID}
		if rpcErr != nil {
			resp.Error = rpcErr
		} else {
			raw, err := json.Marshal(result)
			if err != nil {
				slog.Warn("api server marshal result", "err", err)
				return
			}
			resp.Result = raw
		}
		if err := enc.Encode(resp); err != nil {
			slog.Warn("api server encode response", "err", err)
			return
		}
	}
}

// pendingHandshake is a connection holding a handshake slot.
type pendingHandshake struct {
	peer string
	conn net.Conn
	// gone is set, under pendingMu, once the slot is released or handed to
	// a newer connection of the same peer (the connection is then closed).
	gone bool
}

// claimHandshake takes a pending-handshake slot for conn of peer. When peer
// already holds its share, its oldest waiting connection is closed and its
// slot goes to conn: a client that authenticates promptly then gets in even
// while another process of the same peer (on Windows, every local process)
// holds idle connections open. Only when the daemon as a whole is full is
// conn refused. An unnamed peer ("") has no share of its own.
func (s *Server) claimHandshake(peer string, conn net.Conn) (*pendingHandshake, bool) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if s.pending == nil {
		s.pending = map[string][]*pendingHandshake{}
	}
	h := &pendingHandshake{peer: peer, conn: conn}
	if queue := s.pending[peer]; peer != "" && len(queue) >= maxPendingPerPeer {
		oldest := queue[0]
		oldest.gone = true
		if oldest.conn != nil {
			_ = oldest.conn.Close()
		}
		s.pending[peer] = append(queue[1:len(queue):len(queue)], h)
		slog.Warn("api server: peer has too many pending handshakes; closing its oldest", "peer", peer)
		return h, true
	}
	if s.handshakes != nil {
		select {
		case s.handshakes <- struct{}{}:
		default:
			return nil, false
		}
	}
	s.pending[peer] = append(s.pending[peer], h)
	return h, true
}

// releaseHandshake gives up h's slot. It reports false when the slot was
// already gone: released before, or handed to a newer connection, in which
// case h's connection has been closed. Safe to call more than once.
func (s *Server) releaseHandshake(h *pendingHandshake) bool {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if h.gone {
		return false
	}
	h.gone = true
	queue := s.pending[h.peer]
	for i, p := range queue {
		if p == h {
			queue = append(queue[:i:i], queue[i+1:]...)
			break
		}
	}
	if len(queue) == 0 {
		delete(s.pending, h.peer)
	} else {
		s.pending[h.peer] = queue
	}
	if s.handshakes != nil {
		<-s.handshakes
	}
	return true
}

// handshake authenticates a connection. Until it succeeds only Auth.Challenge
// and Auth.Hello are accepted, and any failure closes the connection. A client
// proves it holds the token either with an HMAC of a fresh server nonce
// (Auth.Challenge then Auth.Hello{proof}), which never puts the token on the
// wire, or, for older clients, by sending the token itself.
//
// admit runs once the client has proved it holds the token, before it is told
// so; when it returns false the connection is dropped instead.
func (s *Server) handshake(conn net.Conn, budget *budgetReader, dec *json.Decoder, enc *json.Encoder, reqID *int64, admit func() bool) bool {
	var nonce []byte
	for {
		budget.n = preAuthReadLimit
		var req api.Request
		if err := dec.Decode(&req); err != nil {
			return false
		}
		*reqID = req.ID
		switch {
		case req.Method == "Auth.Challenge" && nonce == nil:
			nonce = api.NewAuthNonce()
			raw, _ := json.Marshal(api.ChallengeResult{Nonce: nonce})
			_ = enc.Encode(api.Response{JSONRPC: "2.0", ID: req.ID, Result: raw})
			continue
		case req.Method == "Auth.Hello" && s.checkAuth(req.Params, nonce):
		default:
			slog.Warn("api server: authentication failed", "remote", conn.RemoteAddr().String())
			time.Sleep(s.authFailureDelay)
			_ = enc.Encode(api.Response{JSONRPC: "2.0", ID: req.ID, Error: &api.RPCError{Code: -32001, Message: "authentication required"}})
			return false
		}
		// Refuse a client whose wire protocol differs from ours. A client
		// that omits proto (0) predates negotiation and is left alone.
		if proto := helloProto(req.Params); proto != 0 && proto != api.ProtoVersion {
			_ = enc.Encode(api.Response{JSONRPC: "2.0", ID: req.ID, Error: &api.RPCError{Code: -32002, Message: fmt.Sprintf(
				"protocol version mismatch: daemon speaks v%d, client speaks v%d — update jerboa to match the daemon",
				api.ProtoVersion, proto)}})
			return false
		}
		if !admit() {
			return false
		}
		_ = enc.Encode(api.Response{JSONRPC: "2.0", ID: req.ID, Result: helloResult(s.serverProof(req.Params, nonce))})
		return true
	}
}

// checkAuth reports whether params prove knowledge of the configured auth
// token: an HMAC proof over nonce when the client asked for a challenge, or
// the token itself from a client that did not. Both comparisons are
// constant-time.
func (s *Server) checkAuth(params json.RawMessage, nonce []byte) bool {
	var p api.AuthParams
	if err := json.Unmarshal(params, &p); err != nil {
		return false
	}
	if nonce != nil {
		return p.Token == "" && api.CheckAuthProof(s.authToken, nonce, p.Proof)
	}
	return p.Proof == "" && subtle.ConstantTimeCompare([]byte(p.Token), []byte(s.authToken)) == 1
}

// helloProto extracts the client's advertised wire protocol version from the
// Auth.Hello params, returning 0 when absent or unparseable.
func helloProto(params json.RawMessage) int {
	var p api.AuthParams
	if err := json.Unmarshal(params, &p); err != nil {
		return 0
	}
	return p.Proto
}

// serverProof answers an authenticated client's nonce, proving the daemon
// holds the token too. It is empty for a client that sent none, or that
// authenticated without a challenge.
func (s *Server) serverProof(params json.RawMessage, nonce []byte) string {
	var p api.AuthParams
	if nonce == nil || json.Unmarshal(params, &p) != nil || len(p.ClientNonce) < 16 || len(p.ClientNonce) > 64 {
		return ""
	}
	return api.ServerAuthProof(s.authToken, nonce, p.ClientNonce)
}

// helloResult is the Auth.Hello acknowledgement, carrying the daemon's wire
// protocol version so the client can detect an incompatible (older) daemon,
// and the daemon's proof of the token when the client asked for one.
func helloResult(serverProof string) json.RawMessage {
	raw, _ := json.Marshal(api.HelloResult{Status: "ok", Proto: api.ProtoVersion, ServerProof: serverProof})
	return raw
}

// attachHandled is a sentinel value returned by dispatch when VM.Attach
// has taken over the connection and no response should be sent.
var attachHandled = struct{}{}

func (s *Server) dispatch(ctx context.Context, req *api.Request, conn net.Conn, dec *json.Decoder) (any, *api.RPCError) {
	switch req.Method {
	case "Volume.Import":
		br := bufio.NewReader(io.MultiReader(dec.Buffered(), conn))
		skipLeadingWhitespace(br)
		s.handleVolumeImport(ctx, req.Params, api.NewFrameReader(br), conn, req.ID)
		return attachHandled, nil
	case "Image.Build":
		// Build streams its context after the request. Read the decoder's
		// leftover buffer first, then the raw connection. json.Encoder writes a
		// trailing newline after the request that the decoder leaves buffered,
		// so skip any leading whitespace before the binary frame stream.
		br := bufio.NewReader(io.MultiReader(dec.Buffered(), conn))
		skipLeadingWhitespace(br)
		s.handleBuild(ctx, req.Params, api.NewFrameReader(br), conn, req.ID)
		return attachHandled, nil
	case "Volume.Seed":
		// Like Image.Build, Volume.Seed streams its context tar after the request.
		br := bufio.NewReader(io.MultiReader(dec.Buffered(), conn))
		skipLeadingWhitespace(br)
		s.handleVolumeSeed(ctx, req.Params, api.NewFrameReader(br), conn, req.ID)
		return attachHandled, nil
	case "Image.List":
		return s.handleImageList()
	case "Image.Get":
		return s.handleImageGet(req.Params)
	case "Image.Remove":
		return s.handleImageRemove(req.Params)
	case "Image.Recipe":
		return s.handleImageRecipe(req.Params)
	case "Image.SBOM":
		return s.handleImageSBOM(req.Params)
	case "Image.Tag":
		return s.handleImageTag(req.Params)
	case "Image.Push":
		return s.handleImagePush(ctx, req.Params)
	case "Image.Pull":
		return s.handleImagePull(ctx, req.Params)
	case "VM.Run":
		return s.handleRun(withPeer(ctx, conn), req.Params)
	case "VM.Start":
		return s.handleStart(ctx, req.Params)
	case "VM.Stop":
		return s.handleStop(ctx, req.Params)
	case "VM.Kill":
		return s.handleKill(ctx, req.Params)
	case "VM.Signal":
		return s.handleSignal(ctx, req.Params)
	case "VM.Remove":
		return s.handleRemove(ctx, req.Params)
	case "VM.List":
		return s.handleList(ctx)
	case "VM.Get":
		return s.handleGet(req.Params)
	case "VM.Logs":
		return s.handleLogs(req.Params)
	case "VM.Inspect":
		return s.handleInspect(req.Params)
	case "VM.Attach":
		s.handleAttach(ctx, req.Params, conn, req.ID)
		return attachHandled, nil
	case "Daemon.Shutdown":
		return s.handleDaemonShutdown()
	case "Daemon.Version":
		return s.handleDaemonVersion()
	case "Network.Create":
		return s.handleNetworkCreate(req.Params)
	case "Network.List":
		return s.handleNetworkList()
	case "Network.Get":
		return s.handleNetworkGet(req.Params)
	case "Network.Remove":
		return s.handleNetworkRemove(req.Params)
	case "Volume.Remove":
		return s.handleVolumeRemove(req.Params)
	case "Volume.Convert":
		return s.handleVolumeConvert(ctx, req.Params)
	case "Volume.Create", "Volume.Get", "Volume.List":
		return s.handleVolume(req.Method, req.Params)
	case "Compose.Up", "Compose.Down", "Compose.Get", "Compose.List", "Compose.Import":
		// The caller travels with the request: a service image given as a
		// path is accepted only from a local client that owns the file.
		return s.handleCompose(withPeer(ctx, conn), req.Method, req.Params)
	case "VM.Stats":
		return s.handleStats(req.Params)
	case "DNS.Resolve":
		return s.handleDNSResolve(req.Params)
	case "DNS.List":
		return s.handleDNSList(req.Params)
	case "DNS.ResolveAll":
		return s.handleDNSResolveAll(req.Params)
	case "VM.SnapshotCreate":
		return s.handleSnapshotCreate(ctx, req.Params)
	case "VM.SnapshotRestore":
		return s.handleSnapshotRestore(ctx, req.Params)
	case "Snapshot.List":
		return s.handleSnapshotList()
	case "Snapshot.Inspect":
		return s.handleSnapshotInspect(req.Params)
	case "System.DF":
		return s.handleSystemDF()
	case "System.Prune":
		return s.handleSystemPrune(ctx, req.Params)
	case "System.Check":
		return s.handleSystemCheck(req.Params)
	case "Snapshot.Remove":
		return s.handleSnapshotRemove(req.Params)
	default:
		return nil, &api.RPCError{Code: -32601, Message: "method not found: " + req.Method}
	}
}

// resolveImageRef turns an image reference into a bootable disk path. A value
// that looks like a filesystem path is returned unchanged; otherwise it is
// resolved against the daemon image store.
func (s *Server) resolveImageRef(image string) (string, error) {
	if image == "" {
		return "", fmt.Errorf("image is required")
	}
	// Registry images keep their namespace in the name (aitorcons/web:v1),
	// so a stored reference wins over the path heuristic.
	if s.isStoredImage(image) {
		_, diskPath, err := s.imgStore.Get(image)
		if err != nil {
			return "", fmt.Errorf("image %q: %w", image, err)
		}
		return diskPath, nil
	}
	if looksLikePath(image) {
		return image, nil
	}
	if s.imgStore == nil {
		return "", fmt.Errorf("image store disabled: cannot resolve image reference %q", image)
	}
	_, diskPath, err := s.imgStore.Get(image)
	if err != nil {
		// The store error nests its own "image store get <ref>: <ref> not found"
		// which is internal plumbing; users only need the clean statement.
		return "", fmt.Errorf("image %q not found", image)
	}
	return diskPath, nil
}

// isStoredImage reports whether image names an image in the daemon's store.
func (s *Server) isStoredImage(image string) bool {
	if s.imgStore == nil {
		return false
	}
	_, _, err := s.imgStore.Resolve(image)
	return err == nil
}

// looksLikePath reports whether s is a filesystem path rather than a name:tag
// image reference. name:tag values contain a ':' but no path separators and no
// Windows drive prefix.
func looksLikePath(s string) bool {
	return strings.ContainsAny(s, "/\\") || (len(s) >= 3 && s[1] == ':' && (s[2] == '/' || s[2] == '\\'))
}

// maskFromCIDR returns the prefix length of a CIDR subnet ("10.100.0.0/24" →
// "24"), or "" when the subnet carries no prefix.
func maskFromCIDR(subnet string) string {
	if i := strings.LastIndex(subnet, "/"); i >= 0 {
		return subnet[i+1:]
	}
	return ""
}

func (s *Server) handleRun(ctx context.Context, params json.RawMessage) (result any, runErr *api.RPCError) {
	var p api.RunParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	imagePath := p.ImagePath
	imageDigest := ""
	var resolvedManifest *image.Manifest
	if p.Image != "" {
		if s.imgStore != nil && (!looksLikePath(p.Image) || s.isStoredImage(p.Image)) {
			m, disk, err := s.imgStore.Resolve(p.Image)
			if err != nil {
				return nil, &api.RPCError{Code: -32000, Message: err.Error()}
			}
			if p.ExpectedDigest != "" && m.DiskDigest != p.ExpectedDigest {
				return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("image %s is now %s, not the verified %s", p.Image, m.DiskDigest, p.ExpectedDigest)}
			}
			resolvedManifest = &m
			imagePath = disk
			imageDigest = m.DiskDigest
			p.Image = imageDigest
		} else {
			if p.ExpectedDigest != "" {
				return nil, &api.RPCError{Code: -32602, Message: "expected_digest applies only to an image of the store"}
			}
			resolved, err := s.resolveImageRef(p.Image)
			if err != nil {
				return nil, &api.RPCError{Code: -32000, Message: err.Error()}
			}
			imagePath = resolved
		}
	} else if p.ExpectedDigest != "" {
		return nil, &api.RPCError{Code: -32602, Message: "expected_digest applies only to an image of the store"}
	}
	if (p.Image == "" && imagePath != "") || (looksLikePath(p.Image) && !s.isStoredImage(p.Image)) {
		checked, err := hostImagePathCheck(ctx, imagePath)
		if err != nil {
			return nil, &api.RPCError{Code: -32602, Message: err.Error()}
		}
		imagePath = checked
		if err := rejectELFImage(imagePath); err != nil {
			return nil, &api.RPCError{Code: -32602, Message: err.Error()}
		}
	}

	architecture := ""
	if runtime.GOOS == "darwin" && (p.ImagePath != "" || (looksLikePath(p.Image) && !s.isStoredImage(p.Image))) {
		architecture = "arm64"
		if p.EmulateX86 {
			architecture = "amd64"
		}
	}
	if m := resolvedManifest; m != nil {
		architecture = m.Architecture
		if runtime.GOOS == "darwin" && m.Architecture != "arm64" && !p.EmulateX86 {
			return nil, &api.RPCError{Code: -32000, Message: "native macOS requires an ARM64 image; rebuild with --platform linux/arm64 or explicitly use --emulate-x86"}
		}
	}

	imageLayout := ""
	imageKernel := image.KernelC
	var minDiskSize int64
	if m := resolvedManifest; m != nil {
		// The image's run defaults may come from a registry, and reach the
		// hypervisor's command line: checked here too, for images stored
		// before pulls checked them.
		if err := image.ValidateRunConfig(m.Config); err != nil {
			return nil, &api.RPCError{Code: -32602, Message: fmt.Sprintf("image %s: %v: rebuild it, or remove it with jerboa rmi", p.Image, err)}
		}
		imageLayout = m.Layout
		imageKernel = m.Kernel
		minDiskSize = m.Config.MinDiskSize
		// A manager that does not say which kernels it boots knows only
		// the C kernel's.
		if validator, ok := s.mgr.(interface{ ValidateImageKernel(string) error }); ok {
			if err := validator.ValidateImageKernel(m.Kernel); err != nil {
				return nil, &api.RPCError{Code: -32000, Message: err.Error()}
			}
		} else if m.Kernel != image.KernelC {
			return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("image %s is for the %s kernel, which this daemon cannot boot", p.Image, m.Kernel)}
		}
		if validator, ok := s.mgr.(interface{ ValidateImageLayout(string, bool) error }); ok {
			if err := validator.ValidateImageLayout(m.Layout, p.EmulateX86); err != nil {
				return nil, &api.RPCError{Code: -32000, Message: err.Error()}
			}
		}
	}
	if validator, ok := s.mgr.(interface{ ValidateImagePlatform(string, bool) error }); ok {
		if err := validator.ValidateImagePlatform(architecture, p.EmulateX86); err != nil {
			return nil, &api.RPCError{Code: -32602, Message: err.Error()}
		}
	}
	if rerr := s.resolveNamedVolumes(p.Volumes); rerr != nil {
		return nil, rerr
	}
	if imageKernel == image.KernelJerboa {
		if rerr := s.ensureBurrowVolumes(ctx, p.Volumes); rerr != nil {
			return nil, rerr
		}
	} else if rerr := s.ensureVolumesFormatted(ctx, p.Volumes); rerr != nil {
		return nil, rerr
	}

	// --network none: no network at all, even for an image with baked
	// ports. It is what a run without --network already is where VMs have
	// no network of their own; macOS gives every VM a userspace network and
	// cannot leave it out yet.
	var notices []string
	noNetwork := p.NetworkName == netconst.NoNetwork
	if noNetwork {
		if !portsJoinDefaultNetwork {
			return nil, &api.RPCError{Code: -32602, Message: "--network none is not supported on macOS and Windows: every VM there has its own userspace network"}
		}
		if len(p.PortMaps) > 0 {
			return nil, &api.RPCError{Code: -32602, Message: "--network none publishes no ports: drop -p, or name a network"}
		}
		if p.IPAddress != "" {
			return nil, &api.RPCError{Code: -32602, Message: "--network none gives the VM no address: drop --ip, or name a network"}
		}
		p.NetworkName = ""
	}

	// Ports baked into the image ([run] in unikernel.toml) publish when the
	// client asked for none. An image cannot choose their bind address.
	var bakedPorts []vm.PortMap
	if m := resolvedManifest; m != nil && len(p.PortMaps) == 0 && len(m.Config.Ports) > 0 {
		bakedPorts = s.imagePorts(m)
		if noNetwork && len(bakedPorts) > 0 {
			notices = append(notices, fmt.Sprintf("the image's ports (%s) are not published: the VM runs with --network none", strings.Join(m.Config.Ports, ", ")))
			bakedPorts = nil
		}
	}
	// A published port is forwarded to the guest's address on a network.
	// Where a VM has no network of its own (Linux and WSL; on macOS every VM
	// gets its own userspace network), one that publishes ports without
	// naming a network joins the default network, created on first use.
	// VMs that publish nothing stay without a network, as they always have:
	// giving each of them outbound access and a neighbor on a shared bridge
	// is not something a run without --network should do silently.
	joinedDefault := false
	if p.NetworkName == "" && !noNetwork && portsJoinDefaultNetwork && (len(p.PortMaps) > 0 || len(bakedPorts) > 0) {
		p.NetworkName = netconst.DefaultNetwork
		joinedDefault = true
	}
	// The default network, named or implied, is created on first use. One
	// this run created goes again if the run fails and no VM uses it, so a
	// refused run leaves nothing behind.
	if p.NetworkName == netconst.DefaultNetwork {
		created, rerr := s.ensureDefaultNetwork()
		if rerr != nil {
			return nil, rerr
		}
		if created {
			defer func() {
				if runErr != nil {
					s.dropUnusedDefaultNetwork()
				}
			}()
		}
	}

	// The daemon owns each reservation until creation succeeds, rolling it back on failure.
	assignedIP := ""
	if p.NetworkName != "" {
		// Only networks the daemon created can be joined. Their bridge,
		// gateway and mask always come from the store: the daemon applies them
		// to the host with network privileges, so a client must not be able to
		// name another interface (eth0, docker0, a bridge of another network)
		// or choose host routes.
		n, nerr := s.netStore.Get(p.NetworkName)
		if nerr != nil {
			return nil, &api.RPCError{Code: -32000, Message: nerr.Error()}
		}
		if p.IPAddress == "" {
			ip, aerr := s.netStore.AllocateIP(p.NetworkName)
			if aerr != nil {
				return nil, &api.RPCError{Code: -32000, Message: "allocate ip: " + aerr.Error()}
			}
			p.IPAddress = ip.String()
			assignedIP = p.IPAddress
		} else if rerr := s.netStore.ReserveIP(p.NetworkName, p.IPAddress); rerr != nil {
			return nil, &api.RPCError{Code: -32000, Message: "reserve ip: " + rerr.Error()}
		} else {
			assignedIP = p.IPAddress
		}
		p.GatewayIP = n.Gateway
		p.BridgeName = n.Bridge
		p.SubnetMask = maskFromCIDR(n.Subnet)
	} else {
		p.GatewayIP, p.BridgeName, p.SubnetMask = "", "", ""
	}

	// Inherit defaults baked into the image manifest ([run] in unikernel.toml)
	// for any run parameter the client left unset. Explicit run flags always win.
	memory, cpus := p.Memory, p.CPUs
	portMaps := portMapsFromSpec(p.PortMaps)
	if m := resolvedManifest; m != nil {
		if memory == "" {
			memory = m.Config.Memory
		}
		if cpus == 0 {
			cpus = m.Config.CPUs
		}
	}
	// Baked ports publish through the network the VM joined above (on macOS,
	// through its own).
	if len(portMaps) == 0 {
		portMaps = bakedPorts
	}
	// Final fallback when neither a flag nor a manifest default supplied a value
	// (e.g. file-path runs, which have no manifest). The VM manager requires a
	// non-empty memory and a positive CPU count.
	if memory == "" {
		memory = "256M"
	}
	if cpus == 0 {
		cpus = 1
	}

	cfg := vm.Config{
		EmulateX86:     p.EmulateX86,
		Architecture:   architecture,
		ImagePath:      imagePath,
		ImageDigest:    imageDigest,
		ImageLayout:    imageLayout,
		ImageKernel:    imageKernel,
		MinDiskSize:    minDiskSize,
		ImageRef:       p.Image,
		Memory:         memory,
		CPUs:           cpus,
		NetworkName:    p.NetworkName,
		NetworkAliases: append([]string(nil), p.NetworkAliases...),
		PortMaps:       portMaps,
		Env:            p.Env,
		Name:           p.Name,
		Volumes:        volumeMountsFromSpec(p.Volumes),
		Attach:         p.Attach,
		IPAddress:      p.IPAddress,
		GatewayIP:      p.GatewayIP,
		BridgeName:     p.BridgeName,
		SubnetMask:     p.SubnetMask,
		CPUShares:      p.CPUShares,
		MemoryMax:      p.MemoryMax,
		DiskIOPS:       p.DiskIOPS,
		DiskBPS:        p.DiskBPS,
		DiskIOEngine:   p.DiskIOEngine,
		VolumeCache:    p.VolumeCache,
		Compose:        composeOwnerOf(ctx),
	}
	if p.HealthCheck != nil {
		cfg.HealthCheck = &vm.HealthCheckConfig{
			Type:     p.HealthCheck.Type,
			Port:     p.HealthCheck.Port,
			Path:     p.HealthCheck.Path,
			Interval: time.Duration(p.HealthCheck.Interval) * time.Second,
			Timeout:  time.Duration(p.HealthCheck.Timeout) * time.Second,
			Retries:  p.HealthCheck.Retries,
		}
	}
	if p.Restart != nil {
		cfg.Restart = vm.RestartConfig{
			Policy:     vm.RestartPolicy(p.Restart.Policy),
			MaxRetries: p.Restart.MaxRetries,
		}
	}
	v, err := s.createUnique(ctx, cfg)
	if err != nil {
		// The VM was never registered, so nothing references any IP the daemon
		// assigned above (allocated or reserved); return it to the pool.
		if assignedIP != "" {
			if relErr := s.netStore.ReleaseIP(p.NetworkName, assignedIP); relErr != nil {
				slog.Debug("run: release ip after create failure", "network", p.NetworkName, "ip", assignedIP, "err", relErr)
			}
		}
		s.recordVMError()
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	if err := s.mgr.Start(ctx, v.ID); err != nil {
		if removeErr := s.mgr.RemoveVM(ctx, v); removeErr != nil {
			return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("%v; cleanup VM %s: %v", err, v.ID, removeErr)}
		}
		if assignedIP != "" {
			if releaseErr := s.netStore.ReleaseIP(p.NetworkName, assignedIP); releaseErr != nil {
				return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("%v; release IP: %v", err, releaseErr)}
			}
		}
		s.recordVMError()
		msg := err.Error()
		if joinedDefault {
			// The user named no network: say where the one that failed came from.
			msg += fmt.Sprintf(" (the VM publishes ports, so it joined the %q network)", netconst.DefaultNetwork)
		}
		return nil, &api.RPCError{Code: -32000, Message: msg}
	}
	if s.collectors != nil {
		s.collectors.VMStartsTotal.Inc()
	}
	if p.AutoRemove {
		var session *vm.AttachSession
		if p.Attach {
			session = v.AttachSession()
		}
		go s.autoRemoveSession(ctx, v, session)
	}
	info := toInfo(v)
	info.Notices = notices
	return info, nil
}

func (s *Server) autoRemove(ctx context.Context, v *vm.VM) {
	var session *vm.AttachSession
	if v.Cfg.Attach {
		session = v.AttachSession()
	}
	s.autoRemoveSession(ctx, v, session)
}

func (s *Server) autoRemoveSession(ctx context.Context, v *vm.VM, session *vm.AttachSession) {
	if session == nil {
		<-v.Done()
	} else {
		<-session.Done
		// The Run response and Attach request are separate RPCs. Keep a
		// short-lived guest registered until Attach has delivered its final
		// result, with a bound for clients that never attach.
		select {
		case <-session.Finished():
		case <-time.After(30 * time.Second):
		}
	}
	// The VM's done channel closes while the operation that stopped it may
	// still own the VM: a Firecracker Stop holds its lifecycle claim until
	// it has seen the VMM exit, through the same channel. A removal that
	// finds the VM busy is tried again once that operation lets go, instead
	// of leaving a --rm VM registered for good.
	backoff := autoRemoveRetryMin
	deadline := time.Now().Add(autoRemoveRetryFor)
	for {
		err := s.removeAutoRemoved(ctx, v, deadline)
		if err == nil {
			return
		}
		if !errors.Is(err, vm.ErrVMBusy) || time.Now().Add(backoff).After(deadline) {
			slog.Warn("auto-remove vm", "vm_id", v.ID, "err", err)
			return
		}
		select {
		case <-ctx.Done():
			slog.Warn("auto-remove vm: daemon stopping", "vm_id", v.ID, "err", err)
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, autoRemoveRetryMax)
	}
}

// removeAutoRemoved removes v, the registration that asked for automatic
// removal, and nothing else: once it is gone or replaced, its ID may
// resolve to another VM (by name or prefix), which is left alone. It gives
// up without removing when ctx ended, or the retries' deadline passed,
// while it waited for resourceMu.
func (s *Server) removeAutoRemoved(ctx context.Context, v *vm.VM, deadline time.Time) error {
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("auto-remove %s: %w", v.ID, err)
	}
	if time.Now().After(deadline) {
		return fmt.Errorf("auto-remove %s: gave up after %s", v.ID, autoRemoveRetryFor)
	}
	// Stop retrying once v is gone; removeVMLocked would refuse it anyway.
	if cur, err := s.mgr.Get(v.ID); err != nil || cur != v {
		return fmt.Errorf("auto-remove %s: %w", v.ID, vm.ErrVMReplaced)
	}
	return s.removeVMLocked(ctx, v)
}

// Bounds of the retries of an automatic removal that finds the VM busy with
// another lifecycle operation. Variables so tests can shorten them.
var (
	autoRemoveRetryMin = 50 * time.Millisecond
	autoRemoveRetryMax = time.Second
	autoRemoveRetryFor = time.Minute
)

// removeVM serializes deletion with run/start so a released address cannot be
// reused while its old VM is still registered. Restart replacements retain the
// same address and deliberately remove their predecessor through the manager.
func (s *Server) removeVM(ctx context.Context, id string) error {
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	v, err := s.mgr.Get(id)
	if err != nil {
		return err
	}
	return s.removeVMLocked(ctx, v)
}

// removeVMLocked removes v, and only v, for a caller that already holds
// resourceMu. The caller resolved v; the removal never resolves its ID
// again, because a Firecracker restart, which does not take resourceMu, can
// drop v meanwhile and leave a replacement that the ID or name would find.
func (s *Server) removeVMLocked(ctx context.Context, v *vm.VM) error {
	release := s.netStore != nil && v.Cfg.NetworkName != "" && v.Cfg.IPAddress != ""
	if release {
		for _, other := range s.mgr.List() {
			if other.ID != v.ID && other.Cfg.NetworkName == v.Cfg.NetworkName && other.Cfg.IPAddress == v.Cfg.IPAddress {
				release = false
			}
		}
		if _, err := s.netStore.Get(v.Cfg.NetworkName); err != nil {
			// The store wraps the error, which os.IsNotExist does not see through.
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			release = false
		}
	}
	if release {
		if err := s.netStore.PrepareRelease(v.Cfg.NetworkName, v.ID, v.Cfg.IPAddress); err != nil {
			return err
		}
	}
	if err := s.mgr.RemoveVM(ctx, v); err != nil {
		return err
	}
	if !release {
		return nil
	}
	if err := s.netStore.ReleaseIP(v.Cfg.NetworkName, v.Cfg.IPAddress); err != nil {
		return fmt.Errorf("VM removed, but release of %s on network %s failed: %w", v.Cfg.IPAddress, v.Cfg.NetworkName, err)
	}
	return nil
}

// recordVMError increments the VM error counter, if metrics are enabled.
func (s *Server) recordVMError() {
	if s.collectors != nil {
		s.collectors.VMErrorsTotal.Inc()
	}
}

// claimStart marks a VM as having a start in flight. It returns false when
// another VM.Start already holds the claim, so concurrent starts for the same
// VM cannot both pass the stopped-state check and create duplicate
// replacements. Callers must releaseStart the same id when done.
func (s *Server) claimStart(id string) bool {
	s.startingMu.Lock()
	defer s.startingMu.Unlock()
	if _, busy := s.starting[id]; busy {
		return false
	}
	if s.starting == nil {
		s.starting = make(map[string]struct{})
	}
	s.starting[id] = struct{}{}
	return true
}

func (s *Server) releaseStart(id string) {
	s.startingMu.Lock()
	delete(s.starting, id)
	s.startingMu.Unlock()
}

// handleStart boots a stopped VM again. The original hypervisor process is
// gone, so — like the restart-policy path in the VM monitor — it creates a
// replacement VM with the same config, starts it, and removes the stopped
// registry entry. The response carries the replacement's (new) ID. A VM still
// in "created" (registered but never started) is started in place.
func (s *Server) handleStart(ctx context.Context, params json.RawMessage) (any, *api.RPCError) {
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	var p api.IDParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	old, err := s.mgr.Get(p.ID)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	// Serialize on the resolved ID (p.ID may be a name or prefix) across the
	// whole check→create→start→remove sequence; a second concurrent start
	// would otherwise also see StateStopped and boot a duplicate replacement
	// sharing the VM's static IP.
	if !s.claimStart(old.ID) {
		return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("vm %s: start already in progress", old.ID)}
	}
	defer s.releaseStart(old.ID)
	// Re-resolve under the claim: a start that completed between the lookup
	// above and the claim has replaced and removed this VM.
	old, err = s.mgr.Get(old.ID)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	switch st := old.GetState(); st {
	case vm.StateCreated:
		if err := s.mgr.Start(ctx, old.ID); err != nil {
			s.recordVMError()
			return nil, &api.RPCError{Code: -32000, Message: err.Error()}
		}
		if s.collectors != nil {
			s.collectors.VMStartsTotal.Inc()
		}
		return toInfo(old), nil
	case vm.StateStopped:
		// fall through to the replace-and-start path below
	default:
		return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("vm %s is %s; only stopped VMs can be started", old.ID, st)}
	}
	v, err := s.mgr.Create(ctx, old.Cfg)
	if err != nil {
		s.recordVMError()
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	// A compose project that records the stopped VM records its replacement
	// before it boots, so the project never loses track of a running VM.
	// The replacement keeps the VM's compose owner too, so down finds it
	// even if the daemon dies before the project records it.
	if s.compose != nil {
		if err := s.compose.Replaced(old.ID, v.ID); err != nil {
			if rerr := s.mgr.RemoveVM(ctx, v); rerr != nil {
				slog.Warn("vm start: failed to remove unrecorded replacement", "vm_id", v.ID, "err", rerr)
			}
			if errors.Is(err, compose.ErrBusy) {
				return nil, &api.RPCError{Code: api.CodeComposeBusy, Message: fmt.Sprintf("vm %s: its compose project is busy: %v", old.ID, err)}
			}
			return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("vm %s: %v", old.ID, err)}
		}
	}
	if err := s.mgr.Start(ctx, v.ID); err != nil {
		s.recordVMError()
		if s.compose != nil {
			if rerr := s.compose.Replaced(v.ID, old.ID); rerr != nil {
				slog.Warn("vm start: failed to give the compose project back its stopped VM", "vm_id", old.ID, "err", rerr)
			}
		}
		if rerr := s.mgr.RemoveVM(ctx, v); rerr != nil {
			slog.Warn("vm start: failed to remove unstartable replacement", "vm_id", v.ID, "err", rerr)
		}
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	if err := s.mgr.RemoveVM(ctx, old); err != nil {
		slog.Warn("vm start: failed to remove stopped predecessor", "vm_id", old.ID, "err", err)
	}
	if s.collectors != nil {
		s.collectors.VMStartsTotal.Inc()
	}
	return toInfo(v), nil
}

func (s *Server) handleStop(ctx context.Context, params json.RawMessage) (any, *api.RPCError) {
	var p api.StopParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	var err error
	if p.Force {
		err = s.mgr.Kill(ctx, p.ID)
	} else {
		err = s.mgr.Stop(ctx, p.ID)
	}
	if err != nil {
		s.recordVMError()
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	if s.collectors != nil {
		s.collectors.VMStopsTotal.Inc()
	}
	return map[string]string{"status": "ok"}, nil
}

func (s *Server) handleKill(ctx context.Context, params json.RawMessage) (any, *api.RPCError) {
	var p api.IDParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	if err := s.mgr.Kill(ctx, p.ID); err != nil {
		s.recordVMError()
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	if s.collectors != nil {
		s.collectors.VMStopsTotal.Inc()
	}
	return map[string]string{"status": "ok"}, nil
}

func (s *Server) handleSignal(ctx context.Context, params json.RawMessage) (any, *api.RPCError) {
	var p api.SignalParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	sig, err := parseSig(p.Signal)
	if err != nil {
		return nil, &api.RPCError{Code: -32602, Message: err.Error()}
	}
	if err := s.mgr.Signal(ctx, p.ID, sig); err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return map[string]string{"status": "ok"}, nil
}

func (s *Server) handleRemove(ctx context.Context, params json.RawMessage) (any, *api.RPCError) {
	var p api.IDParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	if err := s.removeVM(ctx, p.ID); err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return map[string]string{"status": "ok"}, nil
}

func (s *Server) handleList(_ context.Context) (any, *api.RPCError) {
	vms := s.mgr.List()
	infos := make([]api.VMInfo, len(vms))
	for i, v := range vms {
		infos[i] = toInfo(v)
	}
	return infos, nil
}

func (s *Server) handleGet(params json.RawMessage) (any, *api.RPCError) {
	var p api.IDParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	v, err := s.mgr.Get(p.ID)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return toInfo(v), nil
}

func (s *Server) handleLogs(params json.RawMessage) (any, *api.RPCError) {
	var p api.IDParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	v, err := s.mgr.Get(p.ID)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return api.LogsResponse{ID: v.ID, Logs: string(v.Logs())}, nil
}

func (s *Server) handleDaemonShutdown() (any, *api.RPCError) {
	if s.shutdownFn != nil {
		go s.shutdownFn()
	}
	return map[string]string{"status": "ok"}, nil
}

func (s *Server) handleDaemonVersion() (any, *api.RPCError) {
	// Strings only: clients before DaemonInfo decode this into a string map.
	out := map[string]string{"version": s.version}
	if s.hypervisor.Name != "" {
		out["hypervisor"] = s.hypervisor.Name
		out["hypervisor_reason"] = s.hypervisor.Reason
	}
	if s.hypervisor.FirecrackerAvailable {
		out["firecracker_available"] = "true"
	}
	if s.kernelDir != "" {
		if v := tools.LocalVersion(s.kernelDir); v != tools.UnknownVersion {
			out["kernel"] = v
		}
	}
	return out, nil
}

func (s *Server) handleInspect(params json.RawMessage) (any, *api.RPCError) {
	var p api.IDParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	v, err := s.mgr.Get(p.ID)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return toDetail(v), nil
}

func (s *Server) handleStats(params json.RawMessage) (any, *api.RPCError) {
	var p api.IDParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	v, err := s.mgr.Get(p.ID)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	stats := v.Stats()
	return api.VMStatsResponse{
		ID:         stats.ID,
		State:      stats.State,
		CPUPct:     stats.CPUPct,
		MemBytes:   stats.MemBytes,
		DiskBytes:  stats.DiskBytes,
		NetRxBytes: stats.NetRxBytes,
		NetTxBytes: stats.NetTxBytes,
		Timestamp:  stats.Timestamp.Format(time.RFC3339),
		Source:     stats.Source,
	}, nil
}

// imageDisplay returns the image reference the VM was created from (e.g.
// "flaskapp:latest") for display, falling back to the raw disk path when the
// VM was started without a registered image reference.
func imageDisplay(cfg vm.Config) string {
	if cfg.ImageRef != "" {
		return cfg.ImageRef
	}
	return cfg.ImagePath
}

func toInfo(v *vm.VM) api.VMInfo {
	return api.VMInfo{
		ID:     v.ID,
		State:  string(v.GetState()),
		Image:  imageDisplay(v.Cfg),
		Name:   v.Cfg.Name,
		Health: string(v.GetHealthStatus()),
	}
}

func toDetail(v *vm.VM) api.VMDetail {
	d := api.VMDetail{
		ID:              v.ID,
		State:           string(v.GetState()),
		Image:           imageDisplay(v.Cfg),
		Name:            v.Cfg.Name,
		Memory:          v.Cfg.Memory,
		CPUs:            v.Cfg.CPUs,
		Ports:           portMapsToSpec(v.Cfg.PortMaps),
		Env:             v.Cfg.Env,
		Volumes:         volumeMountsToSpec(v.Cfg.Volumes),
		IPAddress:       v.Cfg.IPAddress,
		GatewayIP:       v.Cfg.GatewayIP,
		CreatedAt:       v.CreatedAt.Format(time.RFC3339),
		DaemonRecovered: v.DaemonRecovered,
		Health:          string(v.GetHealthStatus()),
		RestartCount:    v.GetRestartCount(),
		RestartPolicy:   string(v.Cfg.Restart.Policy),
		DiskIOPS:        v.Cfg.DiskIOPS,
		DiskBPS:         v.Cfg.DiskBPS,
		DiskIOEngine:    v.Cfg.DiskIOEngine,
		VolumeCache:     v.Cfg.VolumeCache,
		Warnings:        v.Warnings(),
	}
	startedAt, stoppedAt := v.GetTimes()
	if startedAt != nil {
		s := startedAt.Format(time.RFC3339)
		d.StartedAt = &s
	}
	if stoppedAt != nil {
		s := stoppedAt.Format(time.RFC3339)
		d.StoppedAt = &s
	}
	return d
}

// portMapsFromSpec converts API wire types to vm domain types.
// bakedPortMaps parses an image's default ports. They always publish on
// localhost, whatever bind address the manifest names: the image author, not
// the user running it, chose them. Publishing elsewhere takes the user's -p.
func bakedPortMaps(ports []string) ([]api.PortMapSpec, error) {
	specs, err := api.ParsePortMaps(ports)
	if err != nil {
		return nil, fmt.Errorf("image ports: %w", err)
	}
	for i := range specs {
		specs[i].BindAddr = "127.0.0.1"
	}
	return specs, nil
}

func portMapsFromSpec(specs []api.PortMapSpec) []vm.PortMap {
	out := make([]vm.PortMap, len(specs))
	for i, s := range specs {
		out[i] = vm.PortMap{
			HostPort:  s.HostPort,
			GuestPort: s.GuestPort,
			Protocol:  vm.PortProtocol(s.Protocol),
			BindAddr:  s.BindAddr,
		}
	}
	return out
}

// ensureVolumesFormatted formats each attached volume as a labeled TFS
// filesystem before the VM starts, unless it is already formatted (idempotent,
// so existing data is preserved). Read-only volumes are never formatted — they
// must already hold a filesystem. Returns an RPC error on failure.
func (s *Server) ensureVolumesFormatted(ctx context.Context, specs []api.VolumeMountSpec) *api.RPCError {
	if len(specs) == 0 {
		return nil
	}
	var formatter volume.Formatter
	for _, sp := range specs {
		if sp.DiskPath == "" || sp.GuestPath == "" {
			continue // bare block device with no mount point; nothing to format
		}
		if sp.ReadOnly {
			// Read-only volumes are never formatted at attach time (they must
			// already hold a filesystem). A freshly created, still-raw volume
			// mounted read-only therefore fails deep in the guest with a cryptic
			// "tfs magic mismatch". Detect the empty/unformatted case here and
			// fail the run with an actionable message instead.
			formatted, err := volume.IsFormatted(sp.DiskPath)
			if err != nil {
				return &api.RPCError{Code: -32000, Message: "volume probe: " + err.Error()}
			}
			if !formatted {
				return &api.RPCError{Code: -32000, Message: fmt.Sprintf(
					"read-only volume mounted at %s is empty (no filesystem): a read-only volume is never formatted at attach time, so seed it first (e.g. jerboa volume create --seed-pkg / jerboa volume seed) before mounting it :ro",
					sp.GuestPath)}
			}
			continue
		}
		formatted, err := volume.IsFormatted(sp.DiskPath)
		if err != nil {
			return &api.RPCError{Code: -32000, Message: "volume probe: " + err.Error()}
		}
		if formatted {
			continue
		}
		if formatter == nil {
			f, err := s.resolveVolumeFormatter(ctx)
			if err != nil {
				return &api.RPCError{Code: -32000, Message: "resolve volume formatter: " + err.Error()}
			}
			formatter = f
		}
		label := sp.Label
		if label == "" {
			label = volume.SanitizeLabel(filepath.Base(filepath.Dir(sp.DiskPath)))
		}
		if err := s.volumeUnused(sp.DiskPath); err != nil {
			return &api.RPCError{Code: -32000, Message: err.Error()}
		}
		if err := volume.EnsureFormatted(ctx, sp.DiskPath, label, 0, formatter); err != nil {
			return &api.RPCError{Code: -32000, Message: err.Error()}
		}
	}
	return nil
}

// ensureBurrowVolumes readies the volumes of a VM of the jerboa kernel,
// which mounts only its own file system: a new volume is formatted with
// Burrow, one that holds Burrow is used as it is, and anything else is
// refused before the VM starts, with what to do, rather than mounted by
// nobody in the guest. A read-only volume is never formatted.
func (s *Server) ensureBurrowVolumes(ctx context.Context, specs []api.VolumeMountSpec) *api.RPCError {
	for _, sp := range specs {
		if sp.DiskPath == "" || sp.GuestPath == "" {
			continue // a bare block device: the program reads it as it is
		}
		held, err := volume.Probe(sp.DiskPath)
		if err != nil {
			return &api.RPCError{Code: -32000, Message: "volume probe: " + err.Error()}
		}
		switch {
		case held == volume.Burrow:
			continue
		case held == volume.TFS:
			return &api.RPCError{Code: -32000, Message: fmt.Sprintf(
				"the volume mounted at %s holds %s, which the jerboa kernel does not mount: convert it with jerboa volume convert, or run an image built for the C kernel",
				sp.GuestPath, held)}
		case held != volume.Blank:
			return &api.RPCError{Code: -32000, Message: fmt.Sprintf(
				"the volume mounted at %s holds %s: the jerboa kernel mounts only Burrow, and the volume is not formatted over",
				sp.GuestPath, held)}
		case sp.ReadOnly:
			return &api.RPCError{Code: -32000, Message: fmt.Sprintf(
				"read-only volume mounted at %s is empty (no filesystem): a read-only volume is never formatted at attach time, so mount it writable once first",
				sp.GuestPath)}
		}
		if s.burrow == nil {
			return &api.RPCError{Code: -32000, Message: "this daemon cannot format volumes for the jerboa kernel: start jerboad with --burrow PATH, or put burrow on its PATH"}
		}
		label := sp.Label
		if label == "" {
			label = volume.SanitizeLabel(filepath.Base(filepath.Dir(sp.DiskPath)))
		}
		if err := s.volumeUnused(sp.DiskPath); err != nil {
			return &api.RPCError{Code: -32000, Message: err.Error()}
		}
		if err := volume.FormatBurrow(ctx, sp.DiskPath, label, s.burrowMkfs); err != nil {
			return &api.RPCError{Code: -32000, Message: err.Error()}
		}
	}
	return nil
}

// burrowMkfs writes an empty Burrow file system with the burrow tool. The
// file system's UUID is chosen here: burrow draws its default from
// /dev/urandom, which Windows does not have.
func (s *Server) burrowMkfs(ctx context.Context, img string, size int64, label string) error {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return fmt.Errorf("volume uuid: %w", err)
	}
	return runBurrow(s.burrow(ctx, "mkfs", img, "--size", strconv.FormatInt(size, 10), "--label", label, "--uuid", hex.EncodeToString(id[:])))
}

// runBurrowSaidMax bounds what runBurrow keeps of the tool's output for an
// error: the tool says why it failed in its first lines.
const runBurrowSaidMax = 4 << 10

// runBurrow runs a burrow command; when it fails, the error carries what
// the tool said.
func runBurrow(cmd *exec.Cmd) error {
	said := &cappedBuffer{max: runBurrowSaidMax}
	cmd.Stdout, cmd.Stderr = said, said
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(said.String()); msg != "" {
			return fmt.Errorf("burrow %s: %s: %w", cmd.Args[1], msg, err)
		}
		return fmt.Errorf("burrow %s: %w", cmd.Args[1], err)
	}
	return nil
}

// cappedBuffer keeps the first max bytes written to it and drops the rest.
type cappedBuffer struct {
	bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); room > 0 {
		b.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// volumeMountsFromSpec converts API wire types to vm domain types.
func volumeMountsFromSpec(specs []api.VolumeMountSpec) []vm.VolumeMount {
	out := make([]vm.VolumeMount, len(specs))
	for i, s := range specs {
		out[i] = vm.VolumeMount{
			DiskPath:  s.DiskPath,
			GuestPath: s.GuestPath,
			ReadOnly:  s.ReadOnly,
			Label:     s.Label,
		}
	}
	return out
}

// volumeMountsToSpec converts vm domain types to API wire types.
func volumeMountsToSpec(vols []vm.VolumeMount) []api.VolumeMountSpec {
	if len(vols) == 0 {
		return nil
	}
	out := make([]api.VolumeMountSpec, len(vols))
	for i, v := range vols {
		out[i] = api.VolumeMountSpec{
			DiskPath:  v.DiskPath,
			GuestPath: v.GuestPath,
			ReadOnly:  v.ReadOnly,
			Label:     v.Label,
		}
	}
	return out
}

// portMapsToSpec converts vm domain types to API wire types.
func portMapsToSpec(pms []vm.PortMap) []api.PortMapSpec {
	if len(pms) == 0 {
		return nil
	}
	out := make([]api.PortMapSpec, len(pms))
	for i, pm := range pms {
		out[i] = api.PortMapSpec{
			HostPort:  pm.HostPort,
			GuestPort: pm.GuestPort,
			Protocol:  string(pm.Protocol),
			BindAddr:  pm.BindAddr,
		}
	}
	return out
}

// parseSig converts a signal name ("SIGTERM", "15") to an os.Signal. Names
// and numbers are the host's: SIGUSR1 is 10 on Linux and 30 on macOS, where
// 10 is SIGBUS.
func parseSig(s string) (syscall.Signal, error) {
	sigMap := map[string]syscall.Signal{
		"SIGTERM": syscall.SIGTERM,
		"SIGINT":  syscall.SIGINT,
		"SIGKILL": syscall.SIGKILL,
		"SIGHUP":  syscall.SIGHUP,
		"SIGQUIT": syscall.SIGQUIT,
		"SIGUSR1": sigUSR1,
		"SIGUSR2": sigUSR2,
	}
	if sig, ok := sigMap[s]; ok {
		return sig, nil
	}
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return 0, fmt.Errorf("unknown signal %q", s)
	}
	return syscall.Signal(n), nil
}

func (s *Server) handleAttach(ctx context.Context, params json.RawMessage, conn net.Conn, reqID int64) {
	var p api.AttachParams
	if err := json.Unmarshal(params, &p); err != nil {
		s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()})
		return
	}
	v, err := s.mgr.Get(p.ID)
	if err != nil {
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: err.Error()})
		return
	}

	session := v.AttachSession()
	reader := session.Reader
	if reader == nil {
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: "vm not started in attach mode"})
		return
	}
	defer session.Finish()

	// Send success response before streaming raw console data.
	resp := api.Response{JSONRPC: "2.0", ID: reqID}
	if p.Framed {
		resp.Result = json.RawMessage(`{"framed":true}`)
	}
	if err := json.NewEncoder(conn).Encode(resp); err != nil {
		return
	}

	var output io.Writer = conn
	var frames io.WriteCloser
	if p.Framed {
		frames = api.NewFrameWriter(conn)
		output = frames
	}
	buf := make([]byte, 4096)
	for {
		n, readErr := reader.Read(buf)
		if n > 0 {
			if _, writeErr := output.Write(buf[:n]); writeErr != nil {
				return
			}
		}
		if readErr != nil {
			if !p.Framed {
				return
			}
			if err := frames.Close(); err != nil {
				return
			}
			terminal := api.AttachResult{Done: true}
			if readErr != io.EOF {
				terminal.Error = readErr.Error()
			}
			_ = json.NewEncoder(conn).Encode(terminal)
			return
		}
		select {
		case <-ctx.Done():
			return
		default:
		}
	}
}

// portsJoinDefaultNetwork is whether a VM that publishes ports without naming
// a network joins netconst.DefaultNetwork. On macOS and Windows every VM has
// Spark's userspace network, which publishes ports by itself. A variable so
// tests elsewhere can exercise the Linux behavior.
var portsJoinDefaultNetwork = runtime.GOOS == "linux"

// ensureDefaultNetwork creates the default network when it does not exist,
// and reports whether it did. It is created like any other network (jerboa
// network create default), so it is listed, inspected and removed like one,
// and a removed one is created again by the next run that needs it.
func (s *Server) ensureDefaultNetwork() (bool, *api.RPCError) {
	if s.netStore == nil {
		return false, &api.RPCError{Code: -32000, Message: "publishing ports needs a network, and this daemon has no network store"}
	}
	n, created, err := s.netStore.Ensure(netconst.DefaultNetwork, "bridge")
	if err != nil {
		return false, &api.RPCError{Code: -32000, Message: fmt.Sprintf(
			"publishing ports without --network uses the %q network, which cannot be used: %v. Pass --network <name>, or, if the network is damaged, remove it with 'jerboa network rm %s' and the next run creates it again",
			netconst.DefaultNetwork, err, netconst.DefaultNetwork)}
	}
	if created {
		slog.Info("created the default network for VMs that publish ports without one", "network", n.Name, "subnet", n.Subnet, "bridge", n.Bridge)
	}
	return created, nil
}

// dropUnusedDefaultNetwork removes the default network when no VM refers to
// it, after a run that created it failed. Runs are serialized by
// resourceMu, so no other run can be joining it meanwhile.
func (s *Server) dropUnusedDefaultNetwork() {
	for _, v := range s.mgr.List() {
		if v.Cfg.NetworkName == netconst.DefaultNetwork {
			return
		}
	}
	if err := s.netStore.Remove(netconst.DefaultNetwork); err != nil {
		slog.Warn("run failed: could not remove the default network it created", "network", netconst.DefaultNetwork, "err", err)
	}
}

// imagePorts returns the ports baked into an image's manifest. An entry that
// does not parse is left out with a warning naming it, so one bad entry
// neither publishes nor hides the others.
func (s *Server) imagePorts(m *image.Manifest) []vm.PortMap {
	var out []vm.PortMap
	for _, entry := range m.Config.Ports {
		specs, err := bakedPortMaps([]string{entry})
		if err != nil {
			slog.Warn("image port ignored: it does not parse", "image", m.Name+":"+m.Tag, "entry", entry, "err", err)
			continue
		}
		out = append(out, portMapsFromSpec(specs)...)
	}
	return out
}

func (s *Server) handleNetworkCreate(params json.RawMessage) (any, *api.RPCError) {
	var p api.NetworkCreateParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	n, err := s.netStore.Create(p.Name, p.Subnet, p.Driver)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return networkToInfo(n), nil
}

func (s *Server) handleNetworkList() (any, *api.RPCError) {
	nets, err := s.netStore.List()
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	infos := make([]api.NetworkInfo, len(nets))
	for i, n := range nets {
		infos[i] = networkToInfo(n)
	}
	return infos, nil
}

func (s *Server) handleNetworkGet(params json.RawMessage) (any, *api.RPCError) {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	n, err := s.netStore.Get(p.Name)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return networkToInfo(n), nil
}

func (s *Server) handleNetworkRemove(params json.RawMessage) (any, *api.RPCError) {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	// Refuse to remove a network that running VMs still use: Store.Remove now
	// tears down the Linux bridge, and doing that under a live VM would sever its
	// connectivity. Stopped VMs have already had their taps deleted, so only
	// running ones block removal.
	inUse := 0
	for _, v := range s.mgr.List() {
		if st := v.GetState(); v.Cfg.NetworkName == p.Name && (st == vm.StateRunning || st == vm.StateRestoring) {
			inUse++
		}
	}
	if inUse > 0 {
		return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("network %q is in use by %d running VM(s); stop them first", p.Name, inUse)}
	}
	if err := s.netStore.Remove(p.Name); err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return map[string]string{"status": "ok"}, nil
}

func networkToInfo(n *network.Network) api.NetworkInfo {
	driver := n.Driver
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		// The daemon's own switch, not a host bridge.
		driver = "userspace"
	}
	return api.NetworkInfo{
		Name:      n.Name,
		Driver:    driver,
		Subnet:    n.Subnet,
		Gateway:   n.Gateway,
		Bridge:    n.Bridge,
		CreatedAt: n.CreatedAt.Format(time.RFC3339),
	}
}

func (s *Server) handleDNSResolve(params json.RawMessage) (any, *api.RPCError) {
	var p api.DNSResolveParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	rec, err := s.resolver.Resolve(p.Name, p.Network)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return api.DNSRecord{Name: rec.Name, Network: rec.Network, IP: rec.IP, VMID: rec.VMID}, nil
}

func (s *Server) handleDNSList(params json.RawMessage) (any, *api.RPCError) {
	var p struct {
		Network string `json:"network,omitempty"`
	}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
		}
	}
	recs := s.resolver.List(p.Network)
	out := make([]api.DNSRecord, len(recs))
	for i, rec := range recs {
		out[i] = api.DNSRecord{Name: rec.Name, Network: rec.Network, IP: rec.IP, VMID: rec.VMID}
	}
	return out, nil
}

func (s *Server) handleDNSResolveAll(params json.RawMessage) (any, *api.RPCError) {
	var p api.DNSResolveParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	recs, err := s.resolver.ResolveAll(p.Name, p.Network)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	out := make([]api.DNSRecord, len(recs))
	for i, rec := range recs {
		out[i] = api.DNSRecord{Name: rec.Name, Network: rec.Network, IP: rec.IP, VMID: rec.VMID}
	}
	return out, nil
}

func (s *Server) writeError(conn net.Conn, id int64, rpcErr *api.RPCError) {
	resp := api.Response{JSONRPC: "2.0", ID: id, Error: rpcErr}
	_ = json.NewEncoder(conn).Encode(resp)
}
