package cosign

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// CI hands its build over as a workflow artifact, never a release: it
// has contents: read, so only the co-signer makes and publishes releases.
// These are GitHub's Actions API calls the co-signer reads them with.

// A Run is one run of a workflow, as the co-signer reads one.
type Run struct {
	ID int64 `json:"id"`
	// Path is the workflow file's path, .github/workflows/<file>.
	Path string `json:"path"`
	// HeadBranch is the tag or branch it ran for, and HeadSHA the commit.
	HeadBranch string `json:"head_branch"`
	HeadSHA    string `json:"head_sha"`
	Event      string `json:"event"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	// CreatedAt is when GitHub made the run: a base's serial, the time
	// CI wrote its index, can't be much later.
	CreatedAt time.Time `json:"created_at"`
	// HeadRepository is the repository its commit came from.
	HeadRepository struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
}

// An Artifact is a run's artifact: a zip of the files it uploaded.
type Artifact struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Size    int64  `json:"size_in_bytes"`
	Expired bool   `json:"expired"`
	// Digest is GitHub's sha256:<hex> of the zip, when it has one.
	Digest string `json:"digest"`
}

// Runs lists the successful runs of repo's workflow file (its name in
// .github/workflows), newest first, until the list ends or a page whose
// every run settled says is done with: see pages.
func (c Client) Runs(ctx context.Context, repo, workflow string, settled func(Run) bool) ([]Run, error) {
	var all []Run
	last := 0
	err := c.pages(ctx, c.repoURL(repo, "actions", "workflows", workflow, "runs")+"?status=success", func(data []byte) (int, error) {
		var page struct {
			Runs []Run `json:"workflow_runs"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return 0, fmt.Errorf("reading %s's runs of %s: %w", repo, workflow, err)
		}
		last = len(all)
		all = append(all, page.Runs...)
		return len(page.Runs), nil
	}, func() bool { return every(all[last:], settled) })
	return all, err
}

// Artifacts are repo's run id's artifacts named name.
func (c Client) Artifacts(ctx context.Context, repo string, id int64, name string) ([]Artifact, error) {
	var page struct {
		Artifacts []Artifact `json:"artifacts"`
	}
	u := c.repoURL(repo, "actions", "runs", strconv.FormatInt(id, 10), "artifacts") + "?per_page=100&name=" + url.QueryEscape(name)
	err := c.do(ctx, http.MethodGet, u, nil, "", http.StatusOK, &page)
	return page.Artifacts, err
}

// DownloadArtifact writes repo's artifact a, a zip, to w, at most
// maxBytes, and returns its SHA-256. The download redirects to GitHub's
// storage, which never gets the token.
func (c Client) DownloadArtifact(ctx context.Context, repo string, a Artifact, maxBytes int64, w io.Writer) (string, error) {
	return c.download(ctx, c.repoURL(repo, "actions", "artifacts", strconv.FormatInt(a.ID, 10), "zip"), "application/vnd.github+json", a.Name, maxBytes, w)
}
