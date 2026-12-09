// Package registrytest is an in-memory registry speaking the protocol of
// docs/registry-protocol.md, for tests of the client side. It accepts any
// non-empty bearer token for writes and serves its CDN layout under /cdn.
package registrytest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/AitorConS/jerboa/internal/registry/imageindex"
	"github.com/AitorConS/jerboa/internal/registry/pack"
)

// Server is a running fake registry.
type Server struct {
	*httptest.Server
	mu        sync.Mutex
	objects   map[string][]byte
	locations map[string]pack.Location
	repos     map[string]map[string]string
	pulls     map[string]int
	// Requests counts requests by "METHOD /first/segments".
	Requests map[string]int
	// Features is what GET /v2/ advertises; New sets every feature.
	Features []string
	// Publisher is the workflow the registry records as the identity of the
	// attestations it takes, as from a trusted publisher's OIDC token; empty
	// refuses them, as for pushes with other credentials.
	Publisher string
}

// DefaultPublisher is the Publisher New sets.
const DefaultPublisher = "acme/images/.github/workflows/publish.yml"

// New starts a fake registry.
func New() *Server {
	s := &Server{objects: map[string][]byte{}, locations: map[string]pack.Location{}, repos: map[string]map[string]string{}, pulls: map[string]int{}, Requests: map[string]int{}, Features: []string{"index", "attestations"}, Publisher: DefaultPublisher}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Host is the registry host for naming.ImageReference.
func (s *Server) Host() string { return strings.TrimPrefix(s.URL, "http://") }

// Object returns a stored object by key, for assertions.
func (s *Server) Object(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[key]
	return b, ok
}

// Repo returns the fields PATCH /v2/<ns>/<repo> set on a repository.
func (s *Server) Repo(namespace, repository string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repos[namespace+"/"+repository]
}

// Pulls returns how many pulls clients reported for a repository.
func (s *Server) Pulls(namespace, repository string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pulls[namespace+"/"+repository]
}

// SetObject replaces a stored object, to serve what a hostile registry would.
func (s *Server) SetObject(key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = data
}

// Corrupt flips one byte of a stored object.
func (s *Server) Corrupt(key string, at int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key][at] ^= 0xff
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	s.mu.Lock()
	key := r.Method + " /" + strings.Join(parts[:min(len(parts), 1)], "/")
	if len(parts) >= 4 && parts[0] == "v2" {
		key = r.Method + " /v2/" + parts[3]
	}
	s.Requests[key]++
	s.mu.Unlock()

	switch {
	case r.URL.Path == "/v2/" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"api": 1, "cdn": s.URL + "/cdn", "github_client_id": "test", "features": s.Features})
	case parts[0] == "cdn":
		s.serveCDN(w, r, strings.Join(parts[1:], "/"))
	case parts[0] == "v2" && len(parts) == 3 && r.Method == http.MethodPatch:
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			fail(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing token")
			return
		}
		// description and readme are strings; categories, a list of slugs, is
		// kept comma-joined so Repo stays a map of strings.
		var changes map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&changes); err != nil || len(changes) == 0 {
			fail(w, http.StatusBadRequest, "BAD_REQUEST", "nothing to change")
			return
		}
		values := map[string]string{}
		for k, raw := range changes {
			var v string
			if k == "categories" {
				var list []string
				if err := json.Unmarshal(raw, &list); err != nil {
					fail(w, http.StatusBadRequest, "BAD_REQUEST", "categories must be a list")
					return
				}
				v = strings.Join(list, ",")
			} else if err := json.Unmarshal(raw, &v); err != nil {
				fail(w, http.StatusBadRequest, "BAD_REQUEST", k+" must be a string")
				return
			}
			values[k] = v
		}
		s.mu.Lock()
		key := parts[1] + "/" + parts[2]
		if s.repos[key] == nil {
			s.repos[key] = map[string]string{}
		}
		for k, v := range values {
			s.repos[key][k] = v
		}
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"namespace": parts[1], "name": parts[2]})
	case parts[0] == "v2" && len(parts) == 3 && r.Method == http.MethodDelete:
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			fail(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing token")
			return
		}
		s.mu.Lock()
		prefix := "tags/" + parts[1] + "/" + parts[2] + "/"
		refs := "refs/" + parts[1] + "/" + parts[2] + "/"
		found := s.repos[parts[1]+"/"+parts[2]] != nil
		delete(s.repos, parts[1]+"/"+parts[2])
		for key := range s.objects {
			if strings.HasPrefix(key, prefix) {
				delete(s.objects, key)
				found = true
			}
			if strings.HasPrefix(key, refs) {
				delete(s.objects, key)
			}
		}
		s.mu.Unlock()
		if !found {
			fail(w, http.StatusNotFound, "NOT_FOUND", "no such repository")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case parts[0] == "v2" && len(parts) == 4 && parts[3] == "pulls" && r.Method == http.MethodPost:
		s.mu.Lock()
		s.pulls[parts[1]+"/"+parts[2]]++
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case parts[0] == "v2" && len(parts) >= 4:
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			fail(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing token")
			return
		}
		s.serveWrite(w, r, parts[1], parts[2], parts[3], strings.Join(parts[4:], "/"))
	default:
		fail(w, http.StatusNotFound, "NOT_FOUND", r.URL.Path)
	}
}

func (s *Server) serveCDN(w http.ResponseWriter, r *http.Request, key string) {
	s.mu.Lock()
	data, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if rg := r.Header.Get("Range"); rg != "" {
		var a, b int
		if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &a, &b); err != nil || a > b || b >= len(data) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", "bytes "+strconv.Itoa(a)+"-"+strconv.Itoa(b)+"/"+strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[a : b+1])
		return
	}
	_, _ = w.Write(data)
}

func (s *Server) serveWrite(w http.ResponseWriter, r *http.Request, ns, repo, kind, arg string) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case kind == "blobs" && arg == "missing":
		var req struct {
			Digests []string `json:"digests"`
		}
		_ = json.Unmarshal(body, &req)
		missing := []string{}
		for _, d := range req.Digests {
			if _, ok := s.locations[d]; !ok {
				missing = append(missing, d)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string][]string{"missing": missing})
	case kind == "packs" && r.Method == http.MethodPut:
		p, err := pack.DecodeUpload(body)
		if err != nil || p.Digest != "sha256:"+arg {
			fail(w, http.StatusBadRequest, "PACK_INVALID", fmt.Sprint(err))
			return
		}
		s.objects["packs/"+arg] = p.Data
		for _, e := range p.Entries {
			if _, ok := s.locations[e.Digest]; !ok {
				s.locations[e.Digest] = pack.Location{Pack: p.Digest, Offset: e.Offset, Length: e.Length}
			}
		}
		w.WriteHeader(http.StatusCreated)
	case kind == "recipes" && r.Method == http.MethodPut:
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != arg {
			fail(w, http.StatusBadRequest, "RECIPE_INVALID", "digest mismatch")
			return
		}
		if err := checkRecipe(body); err != nil {
			fail(w, http.StatusBadRequest, "RECIPE_INVALID", err.Error())
			return
		}
		var rec struct {
			Blobs []struct {
				Digest string `json:"digest"`
			} `json:"blobs"`
		}
		_ = json.Unmarshal(body, &rec)
		locs := map[string]pack.Location{}
		for _, b := range rec.Blobs {
			l, ok := s.locations[b.Digest]
			if !ok {
				fail(w, http.StatusConflict, "BLOB_UNKNOWN", b.Digest)
				return
			}
			locs[b.Digest] = l
		}
		doc, _ := json.Marshal(map[string]any{"blobs": locs})
		s.objects["recipes/"+arg+".json"] = body
		s.objects["locations/"+arg+".json"] = doc
		w.WriteHeader(http.StatusCreated)
	case kind == "indexes" && r.Method == http.MethodPut:
		sum := sha256.Sum256(body)
		ix, err := imageindex.Parse(body)
		if hex.EncodeToString(sum[:]) != arg || err != nil {
			fail(w, http.StatusBadRequest, "INDEX_INVALID", fmt.Sprint(err))
			return
		}
		for _, e := range ix.Manifests {
			if _, ok := s.objects["recipes/"+strings.TrimPrefix(e.Digest, "sha256:")+".json"]; !ok {
				fail(w, http.StatusConflict, "RECIPE_UNKNOWN", e.Digest)
				return
			}
		}
		s.objects["indexes/"+arg+".json"] = body
		w.WriteHeader(http.StatusCreated)
	case kind == "tags" && r.Method == http.MethodPut:
		var req struct {
			Recipe string `json:"recipe"`
			Index  string `json:"index"`
		}
		_ = json.Unmarshal(body, &req)
		recipes := []string{req.Recipe}
		if req.Index != "" {
			data, ok := s.objects["indexes/"+strings.TrimPrefix(req.Index, "sha256:")+".json"]
			if !ok {
				fail(w, http.StatusConflict, "INDEX_UNKNOWN", req.Index)
				return
			}
			ix, _ := imageindex.Parse(data)
			req.Recipe, recipes = ix.Default(), nil
			for _, e := range ix.Manifests {
				recipes = append(recipes, e.Digest)
			}
		}
		if _, ok := s.objects["recipes/"+strings.TrimPrefix(req.Recipe, "sha256:")+".json"]; !ok {
			fail(w, http.StatusConflict, "RECIPE_UNKNOWN", req.Recipe)
			return
		}
		doc, _ := json.Marshal(req)
		if req.Index == "" {
			doc, _ = json.Marshal(map[string]string{"recipe": req.Recipe})
		}
		s.objects["tags/"+ns+"/"+repo+"/"+arg] = doc
		for _, d := range recipes {
			s.objects["refs/"+ns+"/"+repo+"/"+strings.TrimPrefix(d, "sha256:")] = []byte("{}")
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"tag": arg, "recipe": req.Recipe})
	case kind == "attestations" && r.Method == http.MethodPut:
		s.putAttestation(w, ns, repo, arg, body)
	default:
		fail(w, http.StatusNotFound, "NOT_FOUND", r.URL.Path)
	}
}

// putAttestation stores a Sigstore bundle of subjectHex, which must be a
// recipe or index of the repository and the subject of the bundle's
// statement, and lists it in the CDN's index of the subject's attestations.
func (s *Server) putAttestation(w http.ResponseWriter, ns, repo, subjectHex string, body []byte) {
	if s.Publisher == "" {
		fail(w, http.StatusForbidden, "DENIED", "attestations are uploaded by trusted publishers")
		return
	}
	_, recipe := s.objects["refs/"+ns+"/"+repo+"/"+subjectHex]
	_, index := s.objects["indexes/"+subjectHex+".json"]
	if !recipe && !index {
		fail(w, http.StatusNotFound, "SUBJECT_UNKNOWN", "no such recipe or index in the repository")
		return
	}
	var b struct {
		DSSEEnvelope struct {
			Payload []byte `json:"payload"`
		} `json:"dsseEnvelope"`
	}
	var st struct {
		Subject []struct {
			Digest map[string]string `json:"digest"`
		} `json:"subject"`
		PredicateType string `json:"predicateType"`
	}
	if len(body) > 256<<10 || json.Unmarshal(body, &b) != nil || json.Unmarshal(b.DSSEEnvelope.Payload, &st) != nil ||
		len(st.Subject) != 1 || st.Subject[0].Digest["sha256"] != subjectHex || st.PredicateType == "" {
		fail(w, http.StatusBadRequest, "ATTESTATION_INVALID", "not a bundle of a statement about the subject")
		return
	}
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	prefix := "attestations/" + ns + "/" + repo + "/" + subjectHex + "/"
	type entry struct {
		Digest        string `json:"digest"`
		PredicateType string `json:"predicateType"`
		Size          int    `json:"size"`
		Identity      string `json:"identity"`
	}
	var list struct {
		Attestations []entry `json:"attestations"`
	}
	_ = json.Unmarshal(s.objects[prefix+"index.json"], &list)
	status := http.StatusOK
	if _, ok := s.objects[prefix+hex.EncodeToString(sum[:])+".json"]; !ok {
		status = http.StatusCreated
		s.objects[prefix+hex.EncodeToString(sum[:])+".json"] = body
		list.Attestations = append(list.Attestations, entry{Digest: digest, PredicateType: st.PredicateType, Size: len(body), Identity: s.Publisher})
		s.objects[prefix+"index.json"], _ = json.Marshal(list)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"attestation": digest})
}

// Packs lists the stored pack keys, sorted.
func (s *Server) Packs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k := range s.objects {
		if strings.HasPrefix(k, "packs/") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// The registry's own checks of a recipe (src/recipe.ts of the registry,
// checkRecipe), so that what the client pushes here is what the registry
// takes: the schema, only the known fields, the digests it stores and a
// sorted list of blobs.
const (
	recipeMediaType = "application/vnd.jerboa.image.recipe.v1+json"
	maxRecipe       = 16 << 20
	maxRecipeBlobs  = 100_000
	// maxSafeInteger is JavaScript's Number.MAX_SAFE_INTEGER.
	maxSafeInteger = 1<<53 - 1
)

var (
	recipeFields = map[string]bool{
		"schemaVersion": true, "mediaType": true, "platform": true, "architecture": true, "layout": true,
		"config": true, "packages": true, "toolset": true, "manifest": true, "blobs": true,
		"diskDigest": true, "diskSize": true,
	}
	digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func isDigest(v any) bool {
	s, ok := v.(string)
	return ok && digestRE.MatchString(s)
}

func checkRecipe(body []byte) error {
	if len(body) > maxRecipe {
		return fmt.Errorf("recipe is over %d bytes", maxRecipe)
	}
	var r map[string]any
	if err := json.Unmarshal(body, &r); err != nil || r == nil {
		return errors.New("recipe is not a JSON object")
	}
	if v, _ := r["schemaVersion"].(float64); v != 1 || r["mediaType"] != recipeMediaType {
		return errors.New("unsupported recipe schema")
	}
	for k := range r {
		if !recipeFields[k] {
			return fmt.Errorf("unknown recipe field %q", k)
		}
	}
	if _, ok := r["manifest"].(string); !ok || !isDigest(r["diskDigest"]) {
		return errors.New("recipe is incomplete")
	}
	toolset, _ := r["toolset"].(map[string]any)
	if _, ok := toolset["version"].(string); !ok || !isDigest(toolset["boot"]) || !isDigest(toolset["kernel"]) {
		return errors.New("recipe toolset is incomplete")
	}
	blobs, _ := r["blobs"].([]any)
	if len(blobs) == 0 {
		return errors.New("recipe lists no blobs")
	}
	if len(blobs) > maxRecipeBlobs {
		return fmt.Errorf("recipe lists over %d blobs", maxRecipeBlobs)
	}
	prev := ""
	for _, b := range blobs {
		blob, _ := b.(map[string]any)
		size, ok := blob["size"].(float64)
		if !isDigest(blob["digest"]) || !ok || size < 0 || size > maxSafeInteger || size != float64(int64(size)) {
			return errors.New("invalid blob")
		}
		d, _ := blob["digest"].(string)
		if d <= prev {
			return errors.New("blobs must be sorted and unique")
		}
		prev = d
	}
	return nil
}
