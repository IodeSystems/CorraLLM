// Package modelwatch checks local models' Hugging Face sources for newer
// weights (config.ModelSource). It reports; it never downloads.
package modelwatch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// HF is a minimal Hugging Face Hub API client: a repo's file tree and a
// commit's date. Anonymous unless Token is set (a gated or private repo).
type HF struct {
	// BaseURL defaults to https://huggingface.co. A test points it at httptest.
	BaseURL string
	// Token is an HF access token. Default: $HF_TOKEN.
	Token  string
	Client *http.Client
}

// NewHF builds a client with the default base URL and $HF_TOKEN.
func NewHF() *HF {
	return &HF{Token: strings.TrimSpace(os.Getenv("HF_TOKEN")), Client: &http.Client{Timeout: 30 * time.Second}}
}

// Commit is the last commit that touched a path.
type Commit struct {
	ID    string    `json:"id"`
	Title string    `json:"title"`
	Date  time.Time `json:"date"`
}

// Entry is one file of a repo tree.
type Entry struct {
	Type string `json:"type"` // "file" | "directory"
	Path string `json:"path"`
	Size int64  `json:"size"`
	OID  string `json:"oid"` // git blob id
	LFS  *struct {
		OID  string `json:"oid"` // sha256 of the content
		Size int64  `json:"size"`
	} `json:"lfs,omitempty"`
	LastCommit *Commit `json:"lastCommit,omitempty"`
}

// SHA256 is the content hash of an LFS file, "" for a small git-stored one.
func (e Entry) SHA256() string {
	if e.LFS == nil {
		return ""
	}
	return e.LFS.OID
}

func (h *HF) base() string {
	if h.BaseURL != "" {
		return strings.TrimRight(h.BaseURL, "/")
	}
	return "https://huggingface.co"
}

func (h *HF) client() *http.Client {
	if h.Client != nil {
		return h.Client
	}
	return http.DefaultClient
}

// get fetches u into v and returns the response's next-page URL, if any.
func (h *HF) get(ctx context.Context, u string, v any) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	// A generic client name: nothing about this install goes to the Hub.
	req.Header.Set("User-Agent", "corrallm-modelwatch")
	if h.Token != "" {
		req.Header.Set("Authorization", "Bearer "+h.Token)
	}
	resp, err := h.client().Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return "", fmt.Errorf("%s: HTTP %d: %s", u, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(v); err != nil {
		return "", fmt.Errorf("%s: %w", u, err)
	}
	return nextLink(resp.Header.Get("Link")), nil
}

var linkNextRE = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="?next"?`)

func nextLink(h string) string {
	if m := linkNextRE.FindStringSubmatch(h); m != nil {
		return m[1]
	}
	return ""
}

func repoPath(repo string) string {
	owner, name, _ := strings.Cut(repo, "/")
	return url.PathEscape(owner) + "/" + url.PathEscape(name)
}

// maxTreePages bounds pagination: 50 entries a page, so 4,000 files. A model
// repo with more is not one this check is for, and a loop on a bad Link
// header must end.
const maxTreePages = 80

// Tree lists every file of repo at its main branch, each with the last
// commit that touched it.
func (h *HF) Tree(ctx context.Context, repo string) ([]Entry, error) {
	u := h.base() + "/api/models/" + repoPath(repo) + "/tree/main?recursive=true&expand=true"
	var all []Entry
	for page := 0; u != "" && page < maxTreePages; page++ {
		var batch []Entry
		next, err := h.get(ctx, u, &batch)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		u = next
	}
	return all, nil
}

// RevisionDate is the date of commit rev in repo.
func (h *HF) RevisionDate(ctx context.Context, repo, rev string) (string, time.Time, error) {
	var info struct {
		SHA          string    `json:"sha"`
		LastModified time.Time `json:"lastModified"`
	}
	if _, err := h.get(ctx, h.base()+"/api/models/"+repoPath(repo)+"/revision/"+url.PathEscape(rev), &info); err != nil {
		return "", time.Time{}, err
	}
	return info.SHA, info.LastModified, nil
}
