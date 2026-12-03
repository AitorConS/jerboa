// Cleanup for the registry end-to-end test (e2e_test.go), kept out of its
// build tag so the unit tests cover it: on the public registry, a repository
// a run leaves behind is a public page on the hub.

package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/registry/client"
)

// reporter is the part of *testing.T the cleanup uses, so a test can check
// what it reports.
type reporter interface {
	Helper()
	Logf(format string, args ...any)
	Errorf(format string, args ...any)
}

// staleAfter is how old an e2e-* repository must be before a run removes it.
// Runs take minutes and never overlap (the workflow's concurrency group), so
// an older one is a run's leftover, not a run in progress.
const staleAfter = time.Hour

// sweepStaleRepos removes e2e-* repositories that earlier runs left in ns, for
// instance when their cleanup failed. Each would otherwise stay a public page
// on the hub until someone noticed.
func sweepStaleRepos(t reporter, ctx context.Context, cl *client.Client, credential, ns string) {
	t.Helper()
	// GET /v2/<namespace> is the hub's namespace listing (catalog.ts in the
	// Worker); `updated` is in Unix seconds.
	var listing struct {
		Repos []struct {
			Name    string `json:"name"`
			Updated int64  `json:"updated"`
		} `json:"repos"`
	}
	if err := getJSON(ctx, cl.Base+"/v2/"+ns, &listing); err != nil {
		t.Errorf("list %s to sweep earlier runs' repositories: %v", ns, err)
		return
	}
	swept := 0
	for _, r := range listing.Repos {
		// A listing without a date (0) must not make every run look old.
		if !strings.HasPrefix(r.Name, "e2e-") || r.Updated <= 0 || time.Since(time.Unix(r.Updated, 0)) < staleAfter {
			continue
		}
		t.Logf("removing %s/%s, left by an earlier run (updated %s)", ns, r.Name, time.Unix(r.Updated, 0).UTC().Format(time.RFC3339))
		removeRepo(t, cl, credential, "", ns, r.Name)
		swept++
	}
	t.Logf("sweep of %s: %d repositories listed, %d left by earlier runs removed", ns, len(listing.Repos), swept)
}

// removeRepo deletes ns/repo. When the registry refuses to delete the
// repository it deletes every tag the repository lists instead, since a
// repository without tags is not shown, and fails the test if anything is
// left, so the hourly job reports a leak instead of hiding it.
func removeRepo(t reporter, cl *client.Client, credential, pushToken, ns, repo string) {
	t.Helper()
	ctx := context.Background()
	del, err := cl.DeleteToken(ctx, credential, ns, repo)
	if err != nil {
		if pushToken == "" {
			t.Errorf("delete token for %s/%s: %v", ns, repo, err)
			return
		}
		// A registry without the delete action takes a push token.
		del = pushToken
	}
	// The client already retries failures that may pass (5xx, 408, 429).
	lastErr := cl.DeleteRepo(ctx, del, ns, repo)
	if lastErr == nil || client.IsStatus(lastErr, http.StatusNotFound) {
		return
	}
	t.Logf("delete %s/%s: %v; deleting its tags instead", ns, repo, lastErr)
	tags, err := repoTags(ctx, cl, ns, repo)
	if err != nil {
		t.Errorf("delete %s/%s: %v; listing its tags: %v", ns, repo, lastErr, err)
		return
	}
	for _, tag := range tags {
		if err := cl.DeleteTag(ctx, del, ns, repo, tag); err != nil && !client.IsStatus(err, http.StatusNotFound) {
			t.Errorf("delete %s/%s:%s: %v", ns, repo, tag, err)
		}
	}
	if left, err := repoTags(ctx, cl, ns, repo); err != nil || len(left) > 0 {
		t.Errorf("%s/%s is still public after cleanup: tags %v, %v (delete error: %v)", ns, repo, left, err, lastErr)
	}
}

// repoTags lists the tags the registry holds for ns/repo. A repository that
// does not exist has none.
func repoTags(ctx context.Context, cl *client.Client, ns, repo string) ([]string, error) {
	var out struct {
		Tags []struct {
			Tag string `json:"tag"`
		} `json:"tags"`
	}
	err := getJSON(ctx, cl.Base+"/v2/"+ns+"/"+repo+"/tags", &out)
	var status httpStatusError
	if errors.As(err, &status) && status.Code == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	tags := make([]string, 0, len(out.Tags))
	for _, t := range out.Tags {
		tags = append(tags, t.Tag)
	}
	return tags, nil
}

// httpStatusError is a non-200 answer to getJSON.
type httpStatusError struct {
	URL  string
	Code int
}

func (e httpStatusError) Error() string { return fmt.Sprintf("GET %s: HTTP %d", e.URL, e.Code) }

func getJSON(ctx context.Context, url string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return httpStatusError{URL: url, Code: resp.StatusCode}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
