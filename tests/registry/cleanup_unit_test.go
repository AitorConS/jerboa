package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AitorConS/jerboa/internal/registry/client"
	"github.com/stretchr/testify/require"
)

// fakeRegistry holds tags per repository and answers the calls the cleanup
// makes. Each failure switch is the answer it gives instead.
type fakeRegistry struct {
	mu   sync.Mutex
	tags map[string][]string // "ns/repo" -> tags
	// updated is each repository's last change, as the namespace listing gives it.
	updated map[string]int64

	deleteRepoStatus int // 0: delete; else this status
	deleteTagStatus  int // 0: delete; else this status
	listTagsStatus   int // 0: list; else this status
	deleteRepoCalls  int
	deletedRepos     []string
}

func (f *fakeRegistry) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/auth/token":
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "delete-token"})
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "v2":
		var repos []map[string]any
		for key, tags := range f.tags {
			ns, name, _ := strings.Cut(key, "/")
			if ns == parts[1] && len(tags) > 0 {
				repos = append(repos, map[string]any{"name": name, "updated": f.updated[key]})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"repos": repos})
	case r.Method == http.MethodGet && len(parts) == 4 && parts[3] == "tags":
		if f.listTagsStatus != 0 {
			http.Error(w, `{"error":{"code":"INTERNAL","message":"listing"}}`, f.listTagsStatus)
			return
		}
		key := parts[1] + "/" + parts[2]
		tags, ok := f.tags[key]
		if !ok || len(tags) == 0 {
			http.Error(w, `{"error":{"code":"NOT_FOUND","message":"no such repository"}}`, http.StatusNotFound)
			return
		}
		out := make([]map[string]string, 0, len(tags))
		for _, t := range tags {
			out = append(out, map[string]string{"tag": t})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tags": out})
	case r.Method == http.MethodDelete && len(parts) == 3:
		f.deleteRepoCalls++
		if f.deleteRepoStatus != 0 {
			http.Error(w, `{"error":{"code":"INTERNAL","message":"delete"}}`, f.deleteRepoStatus)
			return
		}
		key := parts[1] + "/" + parts[2]
		delete(f.tags, key)
		f.deletedRepos = append(f.deletedRepos, key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && len(parts) == 5 && parts[3] == "tags":
		if f.deleteTagStatus != 0 {
			http.Error(w, `{"error":{"code":"INTERNAL","message":"delete tag"}}`, f.deleteTagStatus)
			return
		}
		key := parts[1] + "/" + parts[2]
		f.tags[key] = slices.DeleteFunc(f.tags[key], func(t string) bool { return t == parts[4] })
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
	}
}

// recorder is a reporter that keeps what the cleanup reports.
type recorder struct {
	logs, errors []string
}

func (r *recorder) Helper()                      {}
func (r *recorder) Logf(format string, a ...any) { r.logs = append(r.logs, fmt.Sprintf(format, a...)) }
func (r *recorder) Errorf(format string, a ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, a...))
}

func newFake(t *testing.T, f *fakeRegistry) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	cl := client.New(strings.TrimPrefix(srv.URL, "http://"))
	cl.Backoff = func(int) time.Duration { return 0 }
	return cl
}

func TestRemoveRepoDeletesTheRepository(t *testing.T) {
	f := &fakeRegistry{tags: map[string][]string{"e2e/r": {"v1", "burst-0"}}}
	var rec recorder
	removeRepo(&rec, newFake(t, f), "cred", "push", "e2e", "r")
	require.Empty(t, rec.errors)
	require.Equal(t, []string{"e2e/r"}, f.deletedRepos)
}

// The 2026-11-29 leak: the repository delete fails, and tags the cleanup did
// not know about (burst-*) kept the repository public.
func TestRemoveRepoFallsBackToEveryListedTag(t *testing.T) {
	f := &fakeRegistry{
		tags:             map[string][]string{"e2e/r": {"v1", "burst-0", "burst-7", "something-new"}},
		deleteRepoStatus: http.StatusInternalServerError,
	}
	var rec recorder
	removeRepo(&rec, newFake(t, f), "cred", "push", "e2e", "r")
	require.Empty(t, rec.errors)
	require.Empty(t, f.tags["e2e/r"])
	require.Greater(t, f.deleteRepoCalls, 1, "the client retries a 500")
}

func TestRemoveRepoReportsATagLeftBehind(t *testing.T) {
	f := &fakeRegistry{
		tags:             map[string][]string{"e2e/r": {"burst-0"}},
		deleteRepoStatus: http.StatusInternalServerError,
		deleteTagStatus:  http.StatusInternalServerError,
	}
	var rec recorder
	removeRepo(&rec, newFake(t, f), "cred", "push", "e2e", "r")
	require.NotEmpty(t, rec.errors)
	require.Contains(t, strings.Join(rec.errors, "\n"), "still public")
}

// A failing tag listing is not read as "no tags", whatever the URL holds:
// repository names are timestamps and may contain 404.
func TestRemoveRepoReportsAFailedTagListing(t *testing.T) {
	f := &fakeRegistry{
		tags:             map[string][]string{"e2e/e2e-1795404000000000000": {"burst-0"}},
		deleteRepoStatus: http.StatusInternalServerError,
		listTagsStatus:   http.StatusServiceUnavailable,
	}
	var rec recorder
	removeRepo(&rec, newFake(t, f), "cred", "push", "e2e", "e2e-1795404000000000000")
	require.NotEmpty(t, rec.errors)
}

func TestRemoveRepoDoesNotRetryARefusal(t *testing.T) {
	f := &fakeRegistry{
		tags:             map[string][]string{"e2e/r": {"v1"}},
		deleteRepoStatus: http.StatusForbidden,
	}
	var rec recorder
	removeRepo(&rec, newFake(t, f), "cred", "push", "e2e", "r")
	require.Equal(t, 1, f.deleteRepoCalls)
	require.Empty(t, f.tags["e2e/r"], "the tags go even so")
	require.Empty(t, rec.errors)
}

func TestRepoTagsOfAMissingRepository(t *testing.T) {
	f := &fakeRegistry{tags: map[string][]string{}}
	tags, err := repoTags(context.Background(), newFake(t, f), "e2e", "gone")
	require.NoError(t, err)
	require.Empty(t, tags)
}

func TestSweepRemovesOnlyOldRunLeftovers(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour).Unix()
	f := &fakeRegistry{
		tags: map[string][]string{
			"e2e/e2e-old":    {"burst-0"},
			"e2e/e2e-recent": {"v1"},
			"e2e/e2e-nodate": {"v1"},
			"e2e/keep-me":    {"v1"},
		},
		updated: map[string]int64{
			"e2e/e2e-old":    old,
			"e2e/e2e-recent": time.Now().Unix(),
			"e2e/keep-me":    old,
		},
	}
	var rec recorder
	sweepStaleRepos(&rec, context.Background(), newFake(t, f), "cred", "e2e")
	require.Empty(t, rec.errors)
	require.Equal(t, []string{"e2e/e2e-old"}, f.deletedRepos)
	require.Contains(t, strings.Join(rec.logs, "\n"), "4 repositories listed, 1 left by earlier runs removed")
}
