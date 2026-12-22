package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// fakeRelease is one release served by the fake GitHub.
type fakeRelease struct {
	tag    string
	draft  bool
	files  map[string]string // asset name -> contents
	urlFor map[string]string // optional asset name -> URL override
}

// signedRelease builds a release the way release.yml + sign-release do.
func signedRelease(k testKey, tag, binary string) fakeRelease {
	sum := sha256.Sum256([]byte(binary))
	hexSum := hex.EncodeToString(sum[:])
	return fakeRelease{tag: tag, files: map[string]string{
		DefaultAsset:              binary,
		DefaultAsset + ".sha256":  hexSum + "  " + DefaultAsset + "\n",
		DefaultAsset + ".minisig": k.sign([]byte(binary), TrustedComment(tag, DefaultAsset, hexSum), "ED"),
	}}
}

func unsignedRelease(tag, binary string) fakeRelease {
	sum := sha256.Sum256([]byte(binary))
	return fakeRelease{tag: tag, files: map[string]string{
		DefaultAsset:             binary,
		DefaultAsset + ".sha256": hex.EncodeToString(sum[:]) + "  " + DefaultAsset + "\n",
	}}
}

type fakeGitHub struct {
	srv      *httptest.Server
	releases []fakeRelease // as listed: the first ones are on page 1
	pages    int           // list requests answered
}

func newFakeGitHub(t *testing.T, rels ...fakeRelease) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{releases: rels}
	g.srv = httptest.NewTLSServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/repos/o/r/releases" {
		type a struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		}
		type rel struct {
			Tag    string `json:"tag_name"`
			Draft  bool   `json:"draft"`
			Assets []a    `json:"assets"`
		}
		g.pages++
		var per, page int
		if _, err := fmt.Sscanf(r.URL.RawQuery, "per_page=%d&page=%d", &per, &page); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		from := min((page-1)*per, len(g.releases))
		out := []rel{}
		for _, fr := range g.releases[from:min(from+per, len(g.releases))] {
			x := rel{Tag: fr.tag, Draft: fr.draft}
			names := make([]string, 0, len(fr.files))
			for n := range fr.files {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				u := g.srv.URL + "/download/" + fr.tag + "/" + n
				if o, ok := fr.urlFor[n]; ok {
					u = o
				}
				x.Assets = append(x.Assets, a{Name: n, URL: u})
			}
			out = append(out, x)
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	for _, fr := range g.releases {
		for n, body := range fr.files {
			if r.URL.Path == "/download/"+fr.tag+"/"+n {
				_, _ = io.WriteString(w, body)
				return
			}
		}
	}
	http.NotFound(w, r)
}

func newUpdater(t *testing.T, g *fakeGitHub, k testKey, stateDir string) *Updater {
	t.Helper()
	requireSymlinks(t)
	pk, err := ParsePublicKey(k.pubFile())
	if err != nil {
		t.Fatal(err)
	}
	return &Updater{
		Repo:      "o/r",
		APIBase:   g.srv.URL,
		StateDir:  stateDir,
		Asset:     DefaultAsset,
		PublicKey: pk,
		Client:    HTTPSOnly(g.srv.Client()),
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// state is what the state directory holds after a run.
type state struct {
	current, previous string   // link targets
	releases          []string // entries under releases/
	binary            string   // contents of current/ciabot
}

func readState(t *testing.T, dir string) state {
	t.Helper()
	var s state
	s.current, _ = os.Readlink(filepath.Join(dir, "current"))
	s.previous, _ = os.Readlink(filepath.Join(dir, "previous"))
	entries, _ := os.ReadDir(filepath.Join(dir, "releases"))
	for _, e := range entries {
		s.releases = append(s.releases, e.Name())
	}
	if b, err := os.ReadFile(filepath.Join(dir, "current", BinaryName)); err == nil {
		s.binary = string(b)
	}
	return s
}

// requireSymlinks skips on systems where this user can't create symlinks (Windows without
// Developer Mode). The updater only runs on Linux; CI runs these tests there.
func requireSymlinks(t *testing.T) {
	t.Helper()
	if err := os.Symlink("x", filepath.Join(t.TempDir(), "probe")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Fatal(err)
	}
}

func rel(tag string) string { return filepath.Join("releases", tag) }

func eqState(t *testing.T, got, want state) {
	t.Helper()
	if fmt.Sprintf("%#v", got) != fmt.Sprintf("%#v", want) {
		t.Fatalf("state =\n  %#v\nwant\n  %#v", got, want)
	}
}

func TestUpdateInstallsNewestSignedRelease(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t, signedRelease(k, "r1", "bin-1"), signedRelease(k, "r3", "bin-3"), signedRelease(k, "r2", "bin-2"))
	dir := t.TempDir()

	res, err := newUpdater(t, g, k, dir).Update(context.Background())

	if err != nil {
		t.Fatal(err)
	}
	if res != (Result{Updated: true, Tag: "r3"}) {
		t.Fatalf("result = %+v", res)
	}
	eqState(t, readState(t, dir), state{current: rel("r3"), releases: []string{"r3"}, binary: "bin-3"})
	info, err := os.Stat(filepath.Join(dir, "releases", "r3", BinaryName))
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("binary not executable: %v %v", info, err)
	}
}

func TestUpdateKeepsPreviousAndPrunesOlder(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t, signedRelease(k, "r1", "bin-1"))
	dir := t.TempDir()
	u := newUpdater(t, g, k, dir)
	for _, next := range []fakeRelease{signedRelease(k, "r2", "bin-2"), signedRelease(k, "r3", "bin-3")} {
		if _, err := u.Update(context.Background()); err != nil {
			t.Fatal(err)
		}
		g.releases = append(g.releases, next)
	}

	res, err := u.Update(context.Background())

	if err != nil {
		t.Fatal(err)
	}
	if res != (Result{Updated: true, Tag: "r3", Previous: "r2"}) {
		t.Fatalf("result = %+v", res)
	}
	eqState(t, readState(t, dir), state{current: rel("r3"), previous: rel("r2"), releases: []string{"r2", "r3"}, binary: "bin-3"})
}

func TestUpdateNothingNewerIsANoOp(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t, signedRelease(k, "r5", "bin-5"))
	dir := t.TempDir()
	u := newUpdater(t, g, k, dir)
	if _, err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	// An older signed release appearing later is never installed (no downgrade).
	g.releases = append(g.releases, signedRelease(k, "r4", "bin-4"))

	res, err := u.Update(context.Background())

	if err != nil || res != (Result{Tag: "r5"}) {
		t.Fatalf("Update = %+v, %v", res, err)
	}
	eqState(t, readState(t, dir), state{current: rel("r5"), releases: []string{"r5"}, binary: "bin-5"})
}

func TestUpdateSkipsUnsignedReleases(t *testing.T) {
	k := newTestKey(t)
	t.Run("falls back to the newest signed one", func(t *testing.T) {
		g := newFakeGitHub(t, signedRelease(k, "r1", "bin-1"), unsignedRelease("r2", "bin-2"))
		dir := t.TempDir()

		res, err := newUpdater(t, g, k, dir).Update(context.Background())

		if err != nil || res != (Result{Updated: true, Tag: "r1"}) {
			t.Fatalf("Update = %+v, %v", res, err)
		}
		eqState(t, readState(t, dir), state{current: rel("r1"), releases: []string{"r1"}, binary: "bin-1"})
	})
	t.Run("nothing signed installs nothing", func(t *testing.T) {
		g := newFakeGitHub(t, unsignedRelease("r1", "bin-1"), fakeRelease{tag: "v1.0", files: signedRelease(k, "v1.0", "x").files})
		dir := t.TempDir()

		res, err := newUpdater(t, g, k, dir).Update(context.Background())

		if err != nil || res != (Result{}) {
			t.Fatalf("Update = %+v, %v", res, err)
		}
		eqState(t, readState(t, dir), state{})
	})
	t.Run("drafts are ignored", func(t *testing.T) {
		d := signedRelease(k, "r2", "bin-2")
		d.draft = true
		g := newFakeGitHub(t, d)
		dir := t.TempDir()

		res, err := newUpdater(t, g, k, dir).Update(context.Background())

		if err != nil || res != (Result{}) {
			t.Fatalf("Update = %+v, %v", res, err)
		}
	})
}

// Each case is a signed-looking release that must be refused, leaving the installed release alone.
func TestUpdateRefusesBadReleases(t *testing.T) {
	k := newTestKey(t)
	other := newTestKey(t)
	cases := []struct {
		name    string
		release func() fakeRelease
		wantErr string
	}{
		{"signed by another key", func() fakeRelease { return signedRelease(other, "r2", "bin-2") }, "key id"},
		{"binary swapped after signing", func() fakeRelease {
			r := signedRelease(k, "r2", "bin-2")
			evil := signedRelease(k, "r2", "evil")
			r.files[DefaultAsset] = "evil"
			r.files[DefaultAsset+".sha256"] = evil.files[DefaultAsset+".sha256"]
			return r
		}, "signature does not match"},
		{"checksum file mismatch", func() fakeRelease {
			r := signedRelease(k, "r2", "bin-2")
			r.files[DefaultAsset+".sha256"] = strings.Repeat("0", 64) + "  " + DefaultAsset + "\n"
			return r
		}, "checksum mismatch"},
		{"checksum file for another asset", func() fakeRelease {
			r := signedRelease(k, "r2", "bin-2")
			r.files[DefaultAsset+".sha256"] = strings.Replace(r.files[DefaultAsset+".sha256"], DefaultAsset, "other", 1)
			return r
		}, "checksum file is for"},
		{"malformed checksum file", func() fakeRelease {
			r := signedRelease(k, "r2", "bin-2")
			r.files[DefaultAsset+".sha256"] = "nope\n"
			return r
		}, "malformed checksum"},
		{"older signed binary replayed under a newer tag", func() fakeRelease {
			old := signedRelease(k, "r1", "bin-1")
			old.tag = "r2"
			return old
		}, "signature is for"},
		{"signature without the release trusted comment", func() fakeRelease {
			r := signedRelease(k, "r2", "bin-2")
			r.files[DefaultAsset+".minisig"] = k.sign([]byte("bin-2"), "timestamp:1 file:ciabot-linux-amd64", "ED")
			return r
		}, "signature is for"},
		{"malformed signature", func() fakeRelease {
			r := signedRelease(k, "r2", "bin-2")
			r.files[DefaultAsset+".minisig"] = "garbage"
			return r
		}, "not a minisign signature"},
		{"asset served over plain HTTP", func() fakeRelease {
			r := signedRelease(k, "r2", "bin-2")
			r.urlFor = map[string]string{DefaultAsset: "http://example.invalid/ciabot"}
			return r
		}, "non-HTTPS"},
		{"missing download", func() fakeRelease {
			r := signedRelease(k, "r2", "bin-2")
			r.urlFor = map[string]string{DefaultAsset: "https://127.0.0.1:1/none"}
			return r
		}, "download binary"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGitHub(t, signedRelease(k, "r1", "bin-1"))
			dir := t.TempDir()
			u := newUpdater(t, g, k, dir)
			if _, err := u.Update(context.Background()); err != nil {
				t.Fatal(err)
			}
			g.releases = append(g.releases, tc.release())

			res, err := u.Update(context.Background())

			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Update err = %v, want it to contain %q", err, tc.wantErr)
			}
			if res != (Result{Tag: "r1"}) {
				t.Fatalf("result = %+v", res)
			}
			eqState(t, readState(t, dir), state{current: rel("r1"), releases: []string{"r1"}, binary: "bin-1"})
		})
	}
}

func TestUpdateRefusesNonHTTPSAPI(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t)
	u := newUpdater(t, g, k, t.TempDir())
	u.APIBase = "http://example.invalid"

	if _, err := u.Update(context.Background()); err == nil || !strings.Contains(err.Error(), "non-HTTPS") {
		t.Fatalf("err = %v", err)
	}
}

func TestHTTPSOnlyRefusesDowngradeRedirect(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "x") }))
	defer plain.Close()
	tls := httptest.NewTLSServer(http.RedirectHandler(plain.URL, http.StatusFound))
	defer tls.Close()

	resp, err := HTTPSOnly(tls.Client()).Get(tls.URL)

	if err == nil {
		resp.Body.Close()
		t.Fatal("redirect to plain HTTP was followed")
	}
}

func TestRollback(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t, signedRelease(k, "r1", "bin-1"))
	dir := t.TempDir()
	u := newUpdater(t, g, k, dir)
	if _, err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.releases = append(g.releases, signedRelease(k, "r2", "bin-2"))
	if _, err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}

	res, err := u.Rollback()

	if err != nil || res != (Result{Updated: true, Tag: "r1", Previous: "r2"}) {
		t.Fatalf("Rollback = %+v, %v", res, err)
	}
	eqState(t, readState(t, dir), state{current: rel("r1"), previous: rel("r2"), releases: []string{"r1", "r2"}, binary: "bin-1"})
}

func TestRollbackWithoutPreviousFails(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t, signedRelease(k, "r1", "bin-1"))
	dir := t.TempDir()
	u := newUpdater(t, g, k, dir)
	if _, err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}

	if _, err := u.Rollback(); err == nil {
		t.Fatal("want error")
	}
	eqState(t, readState(t, dir), state{current: rel("r1"), releases: []string{"r1"}, binary: "bin-1"})
}

func TestParseSHA256File(t *testing.T) {
	h := strings.Repeat("ab", 32)
	for _, text := range []string{h + "  f\n", h + " *f\n", strings.ToUpper(h) + "  f\r\n"} {
		sum, name, err := parseSHA256File(text)
		if err != nil || sum != h || name != "f" {
			t.Fatalf("parseSHA256File(%q) = %q, %q, %v", text, sum, name, err)
		}
	}
	for _, text := range []string{"", h, "zz" + h[2:] + "  f", h[:10] + "  f"} {
		if _, _, err := parseSHA256File(text); err == nil {
			t.Fatalf("parseSHA256File(%q): want error", text)
		}
	}
}

func TestUpdateAfterRollbackDoesNotReinstallTheHeldRelease(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t, signedRelease(k, "r1", "bin-1"))
	dir := t.TempDir()
	u := newUpdater(t, g, k, dir)
	if _, err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.releases = append(g.releases, signedRelease(k, "r2", "bin-2"))
	if _, err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Rollback(); err != nil {
		t.Fatal(err)
	}

	res, err := u.Update(context.Background())

	if err != nil || res != (Result{Tag: "r1"}) {
		t.Fatalf("Update after rollback = %+v, %v", res, err)
	}
	eqState(t, readState(t, dir), state{current: rel("r1"), previous: rel("r2"), releases: []string{"r1", "r2"}, binary: "bin-1"})
}

func TestUpdateAfterRollbackInstallsANewerReleaseAndClearsTheHold(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t, signedRelease(k, "r1", "bin-1"))
	dir := t.TempDir()
	u := newUpdater(t, g, k, dir)
	if _, err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.releases = append(g.releases, signedRelease(k, "r2", "bin-2"))
	if _, err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Rollback(); err != nil {
		t.Fatal(err)
	}
	g.releases = append(g.releases, signedRelease(k, "r3", "bin-3"))

	res, err := u.Update(context.Background())

	if err != nil || res != (Result{Updated: true, Tag: "r3", Previous: "r1"}) {
		t.Fatalf("Update = %+v, %v", res, err)
	}
	eqState(t, readState(t, dir), state{current: rel("r3"), previous: rel("r1"), releases: []string{"r1", "r3"}, binary: "bin-3"})
	if _, err := os.Stat(filepath.Join(dir, "hold")); !os.IsNotExist(err) {
		t.Fatalf("hold file still there: %v", err)
	}
}

// A bad signature on the newest release (e.g. junk uploaded by someone without the key)
// is refused and reported, but doesn't block a valid signed release behind it.
func TestUpdateFallsBackPastARefusedRelease(t *testing.T) {
	k := newTestKey(t)
	other := newTestKey(t)
	g := newFakeGitHub(t, signedRelease(k, "r1", "bin-1"))
	dir := t.TempDir()
	u := newUpdater(t, g, k, dir)
	if _, err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.releases = append(g.releases, signedRelease(k, "r2", "bin-2"), signedRelease(other, "r9", "evil"))

	res, err := u.Update(context.Background())

	if err == nil || !strings.Contains(err.Error(), "refusing release r9") {
		t.Fatalf("err = %v, want the r9 refusal reported", err)
	}
	if res != (Result{Updated: true, Tag: "r2", Previous: "r1"}) {
		t.Fatalf("result = %+v", res)
	}
	eqState(t, readState(t, dir), state{current: rel("r2"), previous: rel("r1"), releases: []string{"r1", "r2"}, binary: "bin-2"})
}
