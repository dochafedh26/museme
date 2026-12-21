package update

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Response size bounds. A Setup with the embedded agent+tray is a
// few MiB; 256 MiB leaves generous headroom while still refusing
// a runaway or hostile download.
const (
	maxReleasesBytes = 4 << 20
	maxDownloadBytes = 256 << 20
)

// GitHubFetcher is the real Fetcher: GitHub Releases API over
// HTTPS, standard library only, no token (public releases; the
// unauthenticated rate limit is ample for once-a-day checks).
type GitHubFetcher struct {
	Client    *http.Client // nil = default with a 60s timeout
	APIBase   string       // "" = https://api.github.com
	UserAgent string       // e.g. "MuseME/1.0.0-rc1"

	// allowHTTP exists only so tests can point APIBase at an
	// httptest server. The tray never sets it.
	allowHTTP bool
}

func (g *GitHubFetcher) client() *http.Client {
	base := g.Client
	if base == nil {
		base = &http.Client{Timeout: 60 * time.Second}
	}
	if base.CheckRedirect != nil {
		return base
	}
	// Copy so the caller's client is not mutated. Every redirect
	// hop must stay on an allowed GitHub host, not just the first
	// URL (release assets legitimately redirect github.com ->
	// release-assets.githubusercontent.com).
	clone := *base
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many redirects")
		}
		return ValidateDownloadURL(req.URL.String(), g.allowHTTP)
	}
	return &clone
}

func (g *GitHubFetcher) apiBase() string {
	if g.APIBase != "" {
		return strings.TrimSuffix(g.APIBase, "/")
	}
	return "https://api.github.com"
}

// FetchReleases lists recent releases (not just /releases/latest,
// which hides prereleases — an rc install must be able to see the
// next rc). Decide applies the channel/anti-rollback rules.
func (g *GitHubFetcher) FetchReleases(ctx context.Context, repo string) ([]Release, error) {
	if err := ValidateRepo(repo); err != nil {
		return nil, err
	}
	endpoint := g.apiBase() + "/repos/" + repo + "/releases?per_page=20"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if g.UserAgent != "" {
		req.Header.Set("User-Agent", g.UserAgent)
	}
	resp, err := g.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("check for updates: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return nil, fmt.Errorf("GitHub releases check: HTTP %d %s",
			resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	var releases []Release
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxReleasesBytes))
	if err := dec.Decode(&releases); err != nil {
		return nil, fmt.Errorf("parse GitHub releases: %w", err)
	}
	return releases, nil
}

// Download streams an asset URL into w with a hard size cap. The
// URL must be HTTPS on a GitHub host: the API response is data,
// and a tampered or confused response must not be able to point
// the tray at an arbitrary executable host. (The SHA-256 check is
// the real gate; this is defence in depth.)
func (g *GitHubFetcher) Download(ctx context.Context, rawURL string, w io.Writer) error {
	if err := ValidateDownloadURL(rawURL, g.allowHTTP); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	if g.UserAgent != "" {
		req.Header.Set("User-Agent", g.UserAgent)
	}
	resp, err := g.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	// LimitReader+1 so an over-cap body is detected, not truncated
	// into a file that then fails checksum confusingly.
	n, err := io.Copy(w, io.LimitReader(resp.Body, maxDownloadBytes+1))
	if err != nil {
		return err
	}
	if n > maxDownloadBytes {
		return fmt.Errorf("download exceeds %d bytes", maxDownloadBytes)
	}
	return nil
}

// ValidateDownloadURL requires HTTPS on github.com or a
// *.githubusercontent.com host (where release assets redirect).
// allowHTTP is for tests only.
func ValidateDownloadURL(rawURL string, allowHTTP bool) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("bad download URL: %w", err)
	}
	if allowHTTP && u.Scheme == "http" {
		return nil
	}
	if u.Scheme != "https" {
		return fmt.Errorf("refusing non-HTTPS download URL %q", rawURL)
	}
	host := strings.ToLower(u.Hostname())
	if host == "github.com" || host == "api.github.com" ||
		strings.HasSuffix(host, ".githubusercontent.com") {
		return nil
	}
	return fmt.Errorf("refusing download from non-GitHub host %q", host)
}
