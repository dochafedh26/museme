// Package update holds the tray's opt-in auto-update logic:
// checking GitHub Releases for a newer MuseME, deciding whether
// an update may be offered (never a downgrade), and downloading the
// Setup executable only after its SHA-256 has been shown to the
// user and verified against the release's SHA256SUMS.
//
// Safety rules enforced here, independent of the tray UI:
//
//   - Checking is opt-in (default ON in tray.json) and a no-op
//     until update_repo names a real "owner/repo".
//   - Nothing is ever installed silently: this package only
//     reports availability and downloads/verifies on request; the
//     tray shows a consent card with version + SHA-256 first and
//     launches Setup only on an explicit Install click.
//   - Anti-rollback: a release whose version is <= the running
//     version is never offered, even if it is the newest on
//     GitHub (e.g. after a release is yanked and re-tagged).
//   - The Setup file is hashed while downloading and deleted on
//     mismatch; the caller only ever receives a verified path.
//   - A stable install is never offered a prerelease; a prerelease
//     install (e.g. 1.0.0-rc1) may move to later prereleases and
//     to the stable release that supersedes them.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// CheckInterval is the automatic-check cadence: once a day.
const CheckInterval = 24 * time.Hour

// ShouldCheck reports whether an automatic check is due. A zero
// lastCheck (never checked) is always due.
func ShouldCheck(now, lastCheck time.Time) bool {
	if lastCheck.IsZero() {
		return true
	}
	return !now.Before(lastCheck.Add(CheckInterval))
}

// --- versions ---------------------------------------------------------------

// Version is a parsed semver-ish version: 1-3 numeric core
// components plus an optional dot-separated prerelease suffix
// ("1.0.0-rc2"). Build metadata ("+...") is accepted and ignored,
// as in semver.
type Version struct {
	Core       [3]int
	Prerelease string // "" for a stable release
	Raw        string // as given, minus any leading "v"
}

// ParseVersion parses "v1.0.0-rc2", "1.0.0", "1.2" and friends.
func ParseVersion(text string) (Version, error) {
	raw := strings.TrimSpace(text)
	s := strings.TrimPrefix(raw, "v")
	s = strings.TrimPrefix(s, "V")
	if s == "" {
		return Version{}, fmt.Errorf("empty version")
	}
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i] // build metadata does not affect ordering
	}
	var v Version
	v.Raw = strings.TrimPrefix(strings.TrimPrefix(raw, "v"), "V")
	core := s
	if i := strings.IndexByte(s, '-'); i >= 0 {
		core, v.Prerelease = s[:i], s[i+1:]
		if v.Prerelease == "" {
			return Version{}, fmt.Errorf("version %q has empty prerelease", text)
		}
		for _, id := range strings.Split(v.Prerelease, ".") {
			if id == "" || !isPrereleaseID(id) {
				return Version{}, fmt.Errorf("version %q has bad prerelease %q", text, v.Prerelease)
			}
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) > 3 {
		return Version{}, fmt.Errorf("version %q has too many core components", text)
	}
	for i, p := range parts {
		if p == "" || !isDigits(p) {
			return Version{}, fmt.Errorf("version %q has non-numeric core %q", text, core)
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return Version{}, fmt.Errorf("version %q: %v", text, err)
		}
		v.Core[i] = n
	}
	return v, nil
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

func isPrereleaseID(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' ||
			r >= 'A' && r <= 'Z' || r == '-') {
			return false
		}
	}
	return len(s) > 0
}

// Compare orders two versions: -1, 0 or +1. Core components compare
// numerically; a stable release outranks its prereleases
// (1.0.0 > 1.0.0-rc2); prerelease identifiers compare dot-part by
// dot-part with digit runs compared numerically, so rc2 < rc10
// (plain lexical order would invert them).
func Compare(a, b Version) int {
	for i := range a.Core {
		if a.Core[i] != b.Core[i] {
			return sign(a.Core[i] - b.Core[i])
		}
	}
	if a.Prerelease == b.Prerelease {
		return 0
	}
	if a.Prerelease == "" {
		return 1 // stable > prerelease
	}
	if b.Prerelease == "" {
		return -1
	}
	ap := strings.Split(a.Prerelease, ".")
	bp := strings.Split(b.Prerelease, ".")
	for i := 0; i < len(ap) && i < len(bp); i++ {
		if c := comparePrereleaseID(ap[i], bp[i]); c != 0 {
			return c
		}
	}
	return sign(len(ap) - len(bp))
}

// comparePrereleaseID compares one identifier with natural
// (digit-run-aware) ordering: "rc2" < "rc10", "alpha" < "beta" <
// "rc", and a purely numeric identifier sorts before an
// alphanumeric one, as in semver.
func comparePrereleaseID(a, b string) int {
	if a == b {
		return 0
	}
	aNum, bNum := isDigits(a), isDigits(b)
	if aNum && bNum {
		ai, _ := strconv.Atoi(a)
		bi, _ := strconv.Atoi(b)
		return sign(ai - bi)
	}
	if aNum != bNum {
		if aNum {
			return -1
		}
		return 1
	}
	ar, br := digitRuns(a), digitRuns(b)
	for i := 0; i < len(ar) && i < len(br); i++ {
		x, y := ar[i], br[i]
		if isDigits(x) && isDigits(y) {
			xi, _ := strconv.Atoi(x)
			yi, _ := strconv.Atoi(y)
			if xi != yi {
				return sign(xi - yi)
			}
			continue
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return sign(len(ar) - len(br))
}

// digitRuns splits s into alternating non-digit/digit runs:
// "rc10" -> ["rc", "10"].
func digitRuns(s string) []string {
	var runs []string
	start := 0
	for i := 1; i < len(s); i++ {
		if (s[i] >= '0' && s[i] <= '9') != (s[start] >= '0' && s[start] <= '9') {
			runs = append(runs, s[start:i])
			start = i
		}
	}
	return append(runs, s[start:])
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

// IsNewer reports whether candidate is strictly newer than current.
// This is the anti-rollback gate: equal or older is never an update.
func IsNewer(current, candidate string) (bool, error) {
	cur, err := ParseVersion(current)
	if err != nil {
		return false, fmt.Errorf("current version: %w", err)
	}
	cand, err := ParseVersion(candidate)
	if err != nil {
		return false, fmt.Errorf("candidate version: %w", err)
	}
	return Compare(cand, cur) > 0, nil
}

// --- releases & decision ----------------------------------------------------

// Asset is one downloadable file attached to a GitHub release.
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
}

// Release is the subset of a GitHub release the tray needs.
type Release struct {
	TagName    string  `json:"tag_name"`
	Name       string  `json:"name"`
	HTMLURL    string  `json:"html_url"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Assets     []Asset `json:"assets"`
}

// Version parses the release tag ("v1.0.0-rc2" -> 1.0.0-rc2).
func (r Release) Version() (Version, error) {
	return ParseVersion(r.TagName)
}

// Decision is the outcome of evaluating releases against the
// running version.
type Decision struct {
	Available   bool    // a strictly newer release exists
	Installable bool    // ...and it carries Setup + SHA256SUMS assets
	Version     string  // newer version, without leading "v"
	Release     Release // the chosen release (when Available)
	SetupAsset  Asset
	SumsAsset   Asset
	Reason      string // human-readable why-not / detail, for logs
}

// Decide picks the newest eligible release and applies the
// anti-rollback and channel rules. Drafts and unparseable tags are
// ignored. A stable current version only considers stable releases
// (not flagged prerelease, no prerelease suffix); a prerelease
// current version also considers prereleases. The highest eligible
// version wins; if it is not strictly newer than current, no
// update is available — an older "latest" is a rollback and is
// refused, never offered.
func Decide(current string, releases []Release) (Decision, error) {
	cur, err := ParseVersion(current)
	if err != nil {
		return Decision{}, fmt.Errorf("current version: %w", err)
	}
	var best *Release
	var bestVer Version
	for i := range releases {
		rel := &releases[i]
		if rel.Draft {
			continue
		}
		ver, err := rel.Version()
		if err != nil {
			continue
		}
		if cur.Prerelease == "" && (rel.Prerelease || ver.Prerelease != "") {
			continue // stable installs are not offered prereleases
		}
		if best == nil || Compare(ver, bestVer) > 0 {
			best, bestVer = rel, ver
		}
	}
	if best == nil {
		return Decision{Reason: "no eligible releases"}, nil
	}
	if Compare(bestVer, cur) <= 0 {
		return Decision{Reason: fmt.Sprintf(
			"newest eligible %s is not newer than current %s (rollback refused)",
			bestVer.Raw, cur.Raw)}, nil
	}
	d := Decision{
		Available: true,
		Version:   bestVer.Raw,
		Release:   *best,
	}
	setup, sums, ok := SelectAssets(best.Assets, bestVer.Raw)
	if !ok {
		d.Reason = "release " + bestVer.Raw +
			" has no MuseME-Setup*.exe + SHA256SUMS assets"
		return d, nil
	}
	d.Installable = true
	d.SetupAsset, d.SumsAsset = setup, sums
	return d, nil
}

// SelectAssets finds the Setup executable and SHA256SUMS among a
// release's assets. The versioned name the release scripts produce
// (MuseME-Setup-<version>.exe) is preferred; a single other
// MuseME-Setup*.exe is accepted so a future unversioned name
// still works, but ambiguity (several, none matching the version)
// is refused rather than guessed.
func SelectAssets(assets []Asset, version string) (setup, sums Asset, ok bool) {
	var setups []Asset
	for _, a := range assets {
		switch {
		case a.Name == "SHA256SUMS" || a.Name == "SHA256SUMS.txt":
			if sums.Name == "" || a.Name == "SHA256SUMS" {
				sums = a
			}
		case strings.HasPrefix(a.Name, "MuseME-Setup") &&
			strings.HasSuffix(strings.ToLower(a.Name), ".exe"):
			setups = append(setups, a)
		}
	}
	want := "MuseME-Setup-" + version + ".exe"
	for _, a := range setups {
		if a.Name == want {
			setup = a
			break
		}
	}
	if setup.Name == "" && len(setups) == 1 {
		setup = setups[0]
	}
	return setup, sums, setup.Name != "" && sums.Name != "" &&
		setup.URL != "" && sums.URL != ""
}

// --- checksums ---------------------------------------------------------------

// ParseSHA256SUMS parses sha256sum output ("<hex>  <name>" or
// "<hex> *<name>" per line) into name -> lowercase hex digest.
// Directory prefixes in names are reduced to the base name, as
// release assets are flat. Malformed lines and conflicting
// duplicates are errors: a checksum file we cannot parse exactly
// must never vouch for a download.
func ParseSHA256SUMS(data []byte) (map[string]string, error) {
	sums := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("malformed SHA256SUMS line %q", line)
		}
		digest := strings.ToLower(fields[0])
		if len(digest) != sha256.Size*2 {
			return nil, fmt.Errorf("SHA256SUMS digest for %q is not SHA-256", fields[1])
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return nil, fmt.Errorf("SHA256SUMS digest for %q is not hex", fields[1])
		}
		name := path.Base(strings.TrimPrefix(fields[1], "*"))
		if prev, dup := sums[name]; dup && prev != digest {
			return nil, fmt.Errorf("SHA256SUMS has conflicting digests for %q", name)
		}
		sums[name] = digest
	}
	if len(sums) == 0 {
		return nil, fmt.Errorf("SHA256SUMS is empty")
	}
	return sums, nil
}

// VerifyReader hashes r and reports the actual digest and whether
// it matches expected (case-insensitive).
func VerifyReader(r io.Reader, expected string) (actual string, ok bool, err error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", false, err
	}
	actual = hex.EncodeToString(h.Sum(nil))
	return actual, strings.EqualFold(actual, strings.TrimSpace(expected)), nil
}

// --- fetching (network behind an interface) ---------------------------------

// Fetcher abstracts the network so checking/downloading is
// testable with fakes. Implementations must bound response sizes.
type Fetcher interface {
	// FetchReleases lists recent releases for "owner/repo",
	// newest first (GitHub's order).
	FetchReleases(ctx context.Context, repo string) ([]Release, error)
	// Download streams url into w, refusing absurd sizes.
	Download(ctx context.Context, url string, w io.Writer) error
}

// Checker ties configuration to a Fetcher.
type Checker struct {
	Current string // running version, e.g. internal/version.Version
	Repo    string // "owner/repo"; empty disables checking entirely
	Enabled bool   // update_check_enabled (tray default: true)
	Fetcher Fetcher
}

// Check runs one update check. Disabled or unconfigured checkers
// return a not-available Decision without touching the network.
func (c Checker) Check(ctx context.Context) (Decision, error) {
	if !c.Enabled {
		return Decision{Reason: "automatic update checks disabled"}, nil
	}
	if strings.TrimSpace(c.Repo) == "" {
		return Decision{Reason: "update_repo not configured"}, nil
	}
	if err := ValidateRepo(c.Repo); err != nil {
		return Decision{}, err
	}
	if c.Fetcher == nil {
		return Decision{}, fmt.Errorf("no fetcher configured")
	}
	releases, err := c.Fetcher.FetchReleases(ctx, c.Repo)
	if err != nil {
		return Decision{}, err
	}
	return Decide(c.Current, releases)
}

// ValidateRepo checks the "owner/repo" shape before it is ever
// interpolated into an API URL.
func ValidateRepo(repo string) error {
	owner, name, ok := strings.Cut(strings.TrimSpace(repo), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("update_repo %q is not owner/repo", repo)
	}
	for _, part := range []string{owner, name} {
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' ||
				r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
				return fmt.Errorf("update_repo %q has invalid characters", repo)
			}
		}
		if part == "." || part == ".." {
			return fmt.Errorf("update_repo %q is not owner/repo", repo)
		}
	}
	return nil
}

// maxSumsBytes bounds the SHA256SUMS download (a few lines).
const maxSumsBytes = 1 << 20

// FetchExpectedChecksum downloads the release's SHA256SUMS and
// returns the expected digest for the Setup asset. The tray calls
// this BEFORE the consent card so the exact hash the user approves
// is the hash the later download is verified against.
func FetchExpectedChecksum(ctx context.Context, f Fetcher, d Decision) (string, error) {
	if !d.Available || !d.Installable {
		return "", fmt.Errorf("update %s is not installable: %s", d.Version, d.Reason)
	}
	var buf limitedBuffer
	buf.limit = maxSumsBytes
	if err := f.Download(ctx, d.SumsAsset.URL, &buf); err != nil {
		return "", fmt.Errorf("download SHA256SUMS: %w", err)
	}
	sums, err := ParseSHA256SUMS(buf.Bytes())
	if err != nil {
		return "", err
	}
	expected, ok := sums[path.Base(d.SetupAsset.Name)]
	if !ok {
		return "", fmt.Errorf("SHA256SUMS has no entry for %s", d.SetupAsset.Name)
	}
	return expected, nil
}

type limitedBuffer struct {
	buf   []byte
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(b.buf)+len(p) > b.limit {
		return 0, fmt.Errorf("response exceeds %d bytes", b.limit)
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte { return b.buf }

// DownloadSetupVerified downloads the Setup asset into dir,
// hashing as it streams, and returns the file path only if the
// digest equals expected (the hash shown on the consent card).
// On any failure — including mismatch — the partial/unverified
// file is deleted, so an unverified executable is never left
// where a later step could launch it. The asset name must be a
// plain file name; anything path-like is refused.
func DownloadSetupVerified(ctx context.Context, f Fetcher, d Decision, expected, dir string) (string, error) {
	if !d.Available || !d.Installable {
		return "", fmt.Errorf("update %s is not installable: %s", d.Version, d.Reason)
	}
	name := d.SetupAsset.Name
	if name != filepath.Base(name) || name == "." || name == ".." ||
		strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("refusing suspicious asset name %q", name)
	}
	if len(strings.TrimSpace(expected)) != sha256.Size*2 {
		return "", fmt.Errorf("expected checksum is not SHA-256")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".download-*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		tmp.Close()
		if !keep {
			os.Remove(tmpName)
		}
	}()
	h := sha256.New()
	if err := f.Download(ctx, d.SetupAsset.URL, io.MultiWriter(tmp, h)); err != nil {
		return "", fmt.Errorf("download %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(actual, strings.TrimSpace(expected)) {
		return "", fmt.Errorf(
			"SHA-256 mismatch for %s: expected %s, got %s — download deleted, not installed",
			name, strings.ToLower(strings.TrimSpace(expected)), actual)
	}
	final := filepath.Join(dir, name)
	// Replace any earlier verified copy of the same asset. On
	// Windows rename cannot overwrite, so remove first; the temp
	// file is already verified at this point.
	_ = os.Remove(final)
	if err := os.Rename(tmpName, final); err != nil {
		return "", err
	}
	keep = true
	return final, nil
}
