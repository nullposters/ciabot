package updater

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// otherReleases is n releases of the other implementations, which share the list.
func otherReleases(n int) []fakeRelease {
	out := make([]fakeRelease, n)
	for i := range out {
		out[i] = fakeRelease{tag: fmt.Sprintf("py-r%d", n-i)}
	}
	return out
}

func install(t *testing.T, u *Updater, g *fakeGitHub, r fakeRelease) {
	t.Helper()
	g.releases = append([]fakeRelease{r}, g.releases...)
	if res, err := u.Update(context.Background()); err != nil || res.Tag != r.tag {
		t.Fatalf("install %s: %+v, %v", r.tag, res, err)
	}
	g.pages = 0
}

func TestUpdateFindsASignedReleaseOnALaterPage(t *testing.T) {
	k := newTestKey(t)
	for _, tc := range []struct {
		name   string
		newer  []fakeRelease // listed before the signed r60
		behind []fakeRelease // listed after it
		err    string        // what the run still reports
	}{
		{"behind other implementations", otherReleases(2*perPage + 1), nil, ""},
		{"behind unsigned releases", append([]fakeRelease{unsignedRelease("r61", "x")}, otherReleases(perPage)...), nil, ""},
		{"behind a refused release", append([]fakeRelease{signedRelease(newTestKey(t), "r61", "x")}, otherReleases(perPage)...), nil, "refusing release r61"},
		{"listed after the installed one", append(otherReleases(perPage-1), signedRelease(k, "r50", "bin-50")), []fakeRelease{signedRelease(k, "r49", "bin-49")}, ""},
		{"with an old one out of order before it", append(otherReleases(perPage-1), signedRelease(k, "r3", "bin-3")), []fakeRelease{signedRelease(k, "r50", "bin-50")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGitHub(t)
			dir := t.TempDir()
			u := newUpdater(t, g, k, dir)
			install(t, u, g, signedRelease(k, "r50", "bin-50"))
			g.releases = append(append(tc.newer, signedRelease(k, "r60", "bin-60")), tc.behind...)

			res, err := u.Update(context.Background())

			if res != (Result{Updated: true, Tag: "r60", Previous: "r50"}) {
				t.Fatalf("result = %+v", res)
			}
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("err = %v, want %q", err, tc.err)
			}
		})
	}
}

// The usual run asks GitHub twice: its limit is 60 requests an hour.
func TestUpdateStopsOnePagePastTheInstalledRelease(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t)
	u := newUpdater(t, g, k, t.TempDir())
	install(t, u, g, signedRelease(k, "r50", "bin-50"))
	g.releases = append(g.releases, unsignedRelease("r49", "bin-49"))
	g.releases = append(g.releases, otherReleases(3*perPage)...)

	res, err := u.Update(context.Background())

	if err != nil || res != (Result{Tag: "r50"}) || g.pages != 2 {
		t.Fatalf("Update = %+v, %v after %d pages, want 2", res, err, g.pages)
	}
}

func TestUpdateReportsAListItCannotFinish(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t, otherReleases(maxPages*perPage+1)...)
	u := newUpdater(t, g, k, t.TempDir())

	_, err := u.Update(context.Background())

	if err == nil || !strings.Contains(err.Error(), "there are more") || g.pages != maxPages {
		t.Fatalf("err = %v after %d pages", err, g.pages)
	}
}

func TestLostCurrentLinkKeepsTheDowngradeFloor(t *testing.T) {
	k := newTestKey(t)
	setup := func(t *testing.T) (*Updater, *fakeGitHub, string) {
		g := newFakeGitHub(t)
		dir := t.TempDir()
		u := newUpdater(t, g, k, dir)
		install(t, u, g, signedRelease(k, "r9", "bin-9"))
		if err := os.Remove(filepath.Join(dir, currentLink)); err != nil {
			t.Fatal(err)
		}
		return u, g, dir
	}
	t.Run("an older release is not installed", func(t *testing.T) {
		u, g, dir := setup(t)
		g.releases = []fakeRelease{signedRelease(k, "r3", "bin-3")}

		res, err := u.Update(context.Background())

		if err != nil || res != (Result{}) {
			t.Fatalf("Update = %+v, %v", res, err)
		}
		eqState(t, readState(t, dir), state{releases: []string{"r9"}})
	})
	t.Run("the same release repairs the link", func(t *testing.T) {
		u, _, dir := setup(t)

		res, err := u.Update(context.Background())

		if err != nil || res != (Result{Updated: true, Tag: "r9"}) {
			t.Fatalf("Update = %+v, %v", res, err)
		}
		eqState(t, readState(t, dir), state{current: rel("r9"), releases: []string{"r9"}, binary: "bin-9"})
	})
	t.Run("an unreadable record is an error", func(t *testing.T) {
		u, _, dir := setup(t)
		if err := os.WriteFile(filepath.Join(dir, highestFile), []byte("junk"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := u.Update(context.Background()); err == nil || !strings.Contains(err.Error(), "doesn't name a release") {
			t.Fatalf("err = %v", err)
		}
	})
}

// A state directory from an updater that didn't keep the highest release yet gets one on the next run.
func TestUpdateRecordsTheHighestReleaseOfAnOlderUpdater(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t)
	dir := t.TempDir()
	u := newUpdater(t, g, k, dir)
	install(t, u, g, signedRelease(k, "r9", "bin-9"))
	if err := os.Remove(filepath.Join(dir, highestFile)); err != nil {
		t.Fatal(err)
	}

	if _, err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}

	if b, err := os.ReadFile(filepath.Join(dir, highestFile)); err != nil || string(b) != "r9\n" {
		t.Fatalf("highest = %q, %v", b, err)
	}
}

// Otherwise a wrong number in highest would hold releases back without a word.
func TestUpdateWarnsWhenHighestIsAboveCurrent(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t)
	dir := t.TempDir()
	u := newUpdater(t, g, k, dir)
	install(t, u, g, signedRelease(k, "r50", "bin-50"))
	if err := os.WriteFile(filepath.Join(dir, highestFile), []byte("r500\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g.releases = append(g.releases, signedRelease(k, "r60", "bin-60"))
	var log strings.Builder
	u.Log = slog.New(slog.NewTextHandler(&log, nil))

	res, err := u.Update(context.Background())

	if err != nil || res != (Result{Tag: "r50"}) || !strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), "highest=r500") {
		t.Fatalf("Update = %+v, %v, log:\n%s", res, err, log.String())
	}
}

// PULL-DEPLOY.md: deleting hold after a rollback lets the release that was left back in.
func TestDeletingTheHoldReinstallsTheHeldRelease(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t)
	dir := t.TempDir()
	u := newUpdater(t, g, k, dir)
	install(t, u, g, signedRelease(k, "r1", "bin-1"))
	install(t, u, g, signedRelease(k, "r2", "bin-2"))
	if _, err := u.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, holdFile)); err != nil {
		t.Fatal(err)
	}

	res, err := u.Update(context.Background())

	if err != nil || res != (Result{Updated: true, Tag: "r2", Previous: "r1"}) {
		t.Fatalf("Update = %+v, %v", res, err)
	}
}

// A release that can't be written is this host's problem: an older one on a later page isn't the answer.
func TestUpdateStopsWhenAnInstallFails(t *testing.T) {
	k := newTestKey(t)
	g := newFakeGitHub(t)
	dir := t.TempDir()
	u := newUpdater(t, g, k, dir)
	install(t, u, g, signedRelease(k, "r49", "bin-49"))
	install(t, u, g, signedRelease(k, "r50", "bin-50"))
	g.releases = append(append([]fakeRelease{signedRelease(k, "r60", "bin-60")}, otherReleases(perPage)...), signedRelease(k, "r55", "bin-55"))
	// A directory where the highest record goes makes the install fail, also for root.
	path := filepath.Join(dir, highestFile)
	u.Client.Transport = beforeRequest{u.Client.Transport, func() {
		_ = os.Remove(path)
		_ = os.MkdirAll(filepath.Join(path, "x"), 0o755)
	}}

	res, err := u.Update(context.Background())

	if err == nil || !strings.Contains(err.Error(), "install r60") || res != (Result{Tag: "r50"}) || g.pages != 1 {
		t.Fatalf("Update = %+v, %v after %d pages", res, err, g.pages)
	}
	if s := readState(t, dir); s.current != rel("r50") || s.previous != rel("r49") {
		t.Fatalf("current = %q, previous = %q, want r50 and r49", s.current, s.previous)
	}
}

// beforeRequest calls do before every request, so after Update has read its state directory.
type beforeRequest struct {
	http.RoundTripper
	do func()
}

func (a beforeRequest) RoundTrip(r *http.Request) (*http.Response, error) {
	a.do()
	return a.RoundTripper.RoundTrip(r)
}
