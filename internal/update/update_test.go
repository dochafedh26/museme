package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCompareVersions(t *testing.T) {
	// want: sign of Compare(a, b)
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0-rc2", "1.0.0-rc1", 1},
		{"1.0.0-rc1", "1.0.0-rc2", -1},
		{"1.0.0", "1.0.0-rc2", 1}, // stable supersedes its rcs
		{"1.0.0-rc2", "1.0.0", -1},
		{"1.0.0-rc10", "1.0.0-rc2", 1}, // numeric digit runs, not lexical
		{"v1.0.1", "1.0.0", 1},
		{"1.0.0", "v1.0.0", 0},
		{"1.2", "1.2.0", 0},
		{"2.0.0-alpha", "2.0.0-beta", -1},
		{"2.0.0-beta", "2.0.0-rc1", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha.beta", -1}, // numeric < alphanumeric
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},      // shorter < longer
		{"1.0.0+build5", "1.0.0", 0},              // build metadata ignored
		{"1.10.0", "1.9.9", 1},
		{"0.9.9", "1.0.0-rc1", -1},
	}
	for _, c := range cases {
		av, err := ParseVersion(c.a)
		if err != nil {
			t.Fatalf("ParseVersion(%q): %v", c.a, err)
		}
		bv, err := ParseVersion(c.b)
		if err != nil {
			t.Fatalf("ParseVersion(%q): %v", c.b, err)
		}
		if got := Compare(av, bv); got != c.want {
			t.Errorf("Compare(%s,%s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
	for _, bad := range []string{"", "v", "1.0.x", "1.0.0.0", "1.0.0-", "a.b.c", "1..2", "-1.0.0"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Errorf("ParseVersion(%q) must fail", bad)
		}
	}
}

func TestIsNewerAntiRollback(t *testing.T) {
	if ok, _ := IsNewer("1.0.0-rc1", "1.0.0-rc2"); !ok {
		t.Fatal("rc2 must be newer than rc1")
	}
	if ok, _ := IsNewer("1.0.0", "1.0.0-rc9"); ok {
		t.Fatal("rc of same core is a rollback from stable")
	}
	if ok, _ := IsNewer("1.0.0", "1.0.0"); ok {
		t.Fatal("equal is not an update")
	}
	if ok, _ := IsNewer("1.2.0", "1.1.9"); ok {
		t.Fatal("older is not an update")
	}
}

func release(tag string, prerelease bool, assets ...Asset) Release {
	return Release{TagName: tag, Prerelease: prerelease, Assets: assets}
}

func stdAssets(version string) []Asset {
	return []Asset{
		{Name: "MuseME-Setup-" + version + ".exe",
			URL: "https://github.com/o/r/releases/download/v" + version + "/MuseME-Setup-" + version + ".exe"},
		{Name: "SHA256SUMS",
			URL: "https://github.com/o/r/releases/download/v" + version + "/SHA256SUMS"},
		{Name: "museme-client-" + version + "-linux-amd64",
			URL: "https://github.com/o/r/releases/download/v" + version + "/client"},
	}
}

func TestDecide(t *testing.T) {
	// rc install sees the next rc and picks the highest.
	d, err := Decide("1.0.0-rc1", []Release{
		release("v1.0.0-rc2", true, stdAssets("1.0.0-rc2")...),
		release("v1.0.0-rc3", true, stdAssets("1.0.0-rc3")...),
		release("v0.9.0", false, stdAssets("0.9.0")...),
	})
	if err != nil || !d.Available || !d.Installable || d.Version != "1.0.0-rc3" {
		t.Fatalf("rc decision: %+v err=%v", d, err)
	}
	if d.SetupAsset.Name != "MuseME-Setup-1.0.0-rc3.exe" {
		t.Fatalf("setup asset: %q", d.SetupAsset.Name)
	}

	// rc install is offered the stable that supersedes it.
	d, _ = Decide("1.0.0-rc2", []Release{
		release("v1.0.0", false, stdAssets("1.0.0")...),
	})
	if !d.Available || d.Version != "1.0.0" {
		t.Fatalf("stable supersede: %+v", d)
	}

	// Stable install is NOT offered a prerelease, even a newer one.
	d, _ = Decide("1.0.0", []Release{
		release("v1.1.0-rc1", true, stdAssets("1.1.0-rc1")...),
		release("v1.0.0", false, stdAssets("1.0.0")...),
	})
	if d.Available {
		t.Fatalf("stable must not be offered prerelease: %+v", d)
	}

	// Anti-rollback: newest eligible is older than current.
	d, _ = Decide("1.2.0", []Release{
		release("v1.1.0", false, stdAssets("1.1.0")...),
	})
	if d.Available || !strings.Contains(d.Reason, "rollback") {
		t.Fatalf("rollback must be refused: %+v", d)
	}

	// Drafts and unparseable tags are ignored.
	draft := release("v9.9.9", false, stdAssets("9.9.9")...)
	draft.Draft = true
	d, _ = Decide("1.0.0", []Release{draft, release("nightly", false)})
	if d.Available {
		t.Fatalf("draft/garbage must be ignored: %+v", d)
	}

	// Newer but missing assets: available, not installable.
	d, _ = Decide("1.0.0", []Release{release("v1.1.0", false)})
	if !d.Available || d.Installable || d.Reason == "" {
		t.Fatalf("missing assets: %+v", d)
	}
}

func TestSelectAssetsAmbiguity(t *testing.T) {
	assets := []Asset{
		{Name: "MuseME-Setup-1.0.0.exe", URL: "https://github.com/x"},
		{Name: "MuseME-Setup-2.0.0.exe", URL: "https://github.com/y"},
		{Name: "SHA256SUMS", URL: "https://github.com/z"},
	}
	if _, _, ok := SelectAssets(assets, "3.0.0"); ok {
		t.Fatal("ambiguous setups with no version match must be refused")
	}
	setup, _, ok := SelectAssets(assets, "2.0.0")
	if !ok || setup.Name != "MuseME-Setup-2.0.0.exe" {
		t.Fatalf("versioned match: %+v ok=%v", setup, ok)
	}
}

func TestParseSHA256SUMSAndVerify(t *testing.T) {
	payload := []byte("fake setup bytes")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	text := digest + "  MuseME-Setup-1.0.0.exe\n" +
		strings.Repeat("a", 64) + " *dist/museme-client-1.0.0-linux-amd64\n" +
		"\n# comment\n"
	sums, err := ParseSHA256SUMS([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if sums["MuseME-Setup-1.0.0.exe"] != digest {
		t.Fatalf("sums: %v", sums)
	}
	if _, ok := sums["museme-client-1.0.0-linux-amd64"]; !ok {
		t.Fatalf("path must reduce to base name: %v", sums)
	}
	actual, ok, err := VerifyReader(strings.NewReader(string(payload)), strings.ToUpper(digest))
	if err != nil || !ok || actual != digest {
		t.Fatalf("verify: %q %v %v", actual, ok, err)
	}
	if _, ok, _ := VerifyReader(strings.NewReader("tampered"), digest); ok {
		t.Fatal("tampered payload must not verify")
	}
	for _, bad := range []string{
		"", "xyz  file.exe\n", digest + "\n",
		digest + "  a.exe\n" + strings.Repeat("b", 64) + "  a.exe\n", // conflict
	} {
		if _, err := ParseSHA256SUMS([]byte(bad)); err == nil {
			t.Errorf("ParseSHA256SUMS(%q) must fail", bad)
		}
	}
}

// fakeFetcher serves canned releases/downloads and counts calls.
type fakeFetcher struct {
	releases []Release
	files    map[string][]byte
	calls    int
}

func (f *fakeFetcher) FetchReleases(ctx context.Context, repo string) ([]Release, error) {
	f.calls++
	return f.releases, nil
}

func (f *fakeFetcher) Download(ctx context.Context, url string, w io.Writer) error {
	f.calls++
	data, ok := f.files[url]
	if !ok {
		return fmt.Errorf("no such file %s", url)
	}
	_, err := w.Write(data)
	return err
}

func TestCheckerDisabledNeverTouchesNetwork(t *testing.T) {
	fake := &fakeFetcher{}
	for _, c := range []Checker{
		{Current: "1.0.0-rc1", Repo: "owner/repo", Enabled: false, Fetcher: fake},
		{Current: "1.0.0-rc1", Repo: "", Enabled: true, Fetcher: fake}, // default until repo exists
	} {
		d, err := c.Check(context.Background())
		if err != nil || d.Available {
			t.Fatalf("disabled check: %+v err=%v", d, err)
		}
	}
	if fake.calls != 0 {
		t.Fatalf("disabled checker touched network %d times", fake.calls)
	}
	if _, err := (Checker{Current: "1.0.0", Repo: "not a repo", Enabled: true, Fetcher: fake}).
		Check(context.Background()); err == nil {
		t.Fatal("invalid repo must error")
	}
}

func TestFetchChecksumAndDownloadVerified(t *testing.T) {
	setupBytes := []byte("MZ fake setup")
	sum := sha256.Sum256(setupBytes)
	digest := hex.EncodeToString(sum[:])
	assets := stdAssets("1.0.0-rc2")
	fake := &fakeFetcher{files: map[string][]byte{
		assets[0].URL: setupBytes,
		assets[1].URL: []byte(digest + "  MuseME-Setup-1.0.0-rc2.exe\n"),
	}}
	d, err := Decide("1.0.0-rc1", []Release{release("v1.0.0-rc2", true, assets...)})
	if err != nil || !d.Installable {
		t.Fatalf("decide: %+v %v", d, err)
	}
	expected, err := FetchExpectedChecksum(context.Background(), fake, d)
	if err != nil || expected != digest {
		t.Fatalf("expected checksum: %q %v", expected, err)
	}
	dir := t.TempDir()
	path, err := DownloadSetupVerified(context.Background(), fake, d, expected, dir)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(path) != "MuseME-Setup-1.0.0-rc2.exe" {
		t.Fatalf("path: %q", path)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(setupBytes) {
		t.Fatalf("downloaded content: %q %v", got, err)
	}

	// Tampered download: refused and deleted, nothing left behind.
	fake.files[assets[0].URL] = []byte("MZ evil setup")
	dir2 := t.TempDir()
	if _, err := DownloadSetupVerified(context.Background(), fake, d, expected, dir2); err == nil {
		t.Fatal("checksum mismatch must error")
	}
	entries, _ := os.ReadDir(dir2)
	if len(entries) != 0 {
		t.Fatalf("mismatched download left files behind: %v", entries)
	}

	// SHA256SUMS without our asset: refused before consent.
	fake.files[assets[1].URL] = []byte(strings.Repeat("a", 64) + "  other.exe\n")
	if _, err := FetchExpectedChecksum(context.Background(), fake, d); err == nil {
		t.Fatal("missing sums entry must error")
	}
}

func TestShouldCheckDaily(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	if !ShouldCheck(now, time.Time{}) {
		t.Fatal("never checked must be due")
	}
	if ShouldCheck(now, now.Add(-23*time.Hour)) {
		t.Fatal("checked 23h ago must not be due")
	}
	if !ShouldCheck(now, now.Add(-24*time.Hour)) {
		t.Fatal("checked 24h ago must be due")
	}
}

func TestValidateRepoAndDownloadURL(t *testing.T) {
	for _, ok := range []string{"owner/repo", "dochafedh26/museme", "a-b_c/d.e"} {
		if err := ValidateRepo(ok); err != nil {
			t.Errorf("ValidateRepo(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "repo", "a/b/c", "a b/c", "../x", "a/..", "a//b"} {
		if err := ValidateRepo(bad); err == nil {
			t.Errorf("ValidateRepo(%q) must fail", bad)
		}
	}
	for _, ok := range []string{
		"https://github.com/o/r/releases/download/v1/x.exe",
		"https://objects.githubusercontent.com/abc",
		"https://release-assets.githubusercontent.com/abc",
	} {
		if err := ValidateDownloadURL(ok, false); err != nil {
			t.Errorf("ValidateDownloadURL(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{
		"http://github.com/o/r/x.exe",
		"https://evil.example.com/x.exe",
		"https://github.com.evil.example.com/x.exe",
		"file:///etc/passwd",
	} {
		if err := ValidateDownloadURL(bad, false); err == nil {
			t.Errorf("ValidateDownloadURL(%q) must fail", bad)
		}
	}
}

func TestGitHubFetcherAgainstTestServer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/owner/repo/releases", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Errorf("missing GitHub Accept header")
		}
		fmt.Fprint(w, `[{"tag_name":"v1.0.0-rc2","prerelease":true,"assets":[
			{"name":"MuseME-Setup-1.0.0-rc2.exe","browser_download_url":"https://github.com/o/r/x.exe","size":3},
			{"name":"SHA256SUMS","browser_download_url":"https://github.com/o/r/SHA256SUMS","size":3}]}]`)
	})
	mux.HandleFunc("/asset", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "abc")
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/asset", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	f := &GitHubFetcher{APIBase: srv.URL, UserAgent: "MuseME/test", allowHTTP: true}
	releases, err := f.FetchReleases(context.Background(), "owner/repo")
	if err != nil || len(releases) != 1 || releases[0].TagName != "v1.0.0-rc2" ||
		len(releases[0].Assets) != 2 {
		t.Fatalf("fetch releases: %+v %v", releases, err)
	}
	var buf strings.Builder
	if err := f.Download(context.Background(), srv.URL+"/asset", &buf); err != nil || buf.String() != "abc" {
		t.Fatalf("download: %q %v", buf.String(), err)
	}
	buf.Reset()
	if err := f.Download(context.Background(), srv.URL+"/redirect", &buf); err != nil || buf.String() != "abc" {
		t.Fatalf("redirect download: %q %v", buf.String(), err)
	}
	// Non-200 surfaces as an error, not empty releases.
	if _, err := f.FetchReleases(context.Background(), "owner/missing"); err == nil {
		t.Fatal("404 must error")
	}
	// Without the test flag, plain HTTP is refused.
	strict := &GitHubFetcher{}
	if err := strict.Download(context.Background(), srv.URL+"/asset", &buf); err == nil {
		t.Fatal("http download must be refused outside tests")
	}
}
