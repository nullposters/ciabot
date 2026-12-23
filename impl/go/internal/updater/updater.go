// Package updater pulls signed CIABot releases from GitHub and switches a `current` link
// to the newest one. A release is installed only if its binary carries a minisign
// signature from the pinned key whose trusted comment names that exact release and
// checksum, and its .sha256 file matches. See impl/go/deploy/PULL-DEPLOY.md.
package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// DefaultAsset is the release asset release.yml publishes.
	DefaultAsset = "ciabot-linux-amd64"
	// BinaryName is the file name of the bot binary inside releases/<tag>/.
	BinaryName = "ciabot"
	// SignatureSuffix is added to the binary's name for the release signature the updater keeps
	// next to it (releases/<tag>/ciabot.minisig), so the bot can check its own build.
	SignatureSuffix = ".minisig"

	releasesDir = "releases"
	currentLink = "current"
	prevLink    = "previous"
	holdFile    = "hold"
	highestFile = "highest"

	maxBinarySize = 128 << 20
	maxSmallFile  = 4 << 10
	maxListSize   = 16 << 20

	perPage = 100 // the most GitHub gives
	// maxPages ends a run before it uses up the 60 API requests an hour GitHub allows without a login.
	maxPages = 50
)

var tagRE = regexp.MustCompile(`^r([1-9][0-9]{0,9})$`)

// TrustedComment is the exact trusted comment sign-release puts in a release signature.
// Binding the tag and checksum stops an older signed binary being replayed as a newer release.
func TrustedComment(tag, asset, sha256Hex string) string {
	return fmt.Sprintf("ciabot-release tag=%s file=%s sha256=%s", tag, asset, sha256Hex)
}

// Updater checks GitHub for a newer signed release and installs it under StateDir.
type Updater struct {
	Repo      string // owner/name
	APIBase   string // e.g. https://api.github.com
	StateDir  string
	Asset     string
	PublicKey PublicKey
	Client    *http.Client
	Log       *slog.Logger
}

// Result says what Update did.
type Result struct {
	Updated  bool
	Tag      string // tag now current ("" if none)
	Previous string // tag current before ("" if none)
}

type release struct {
	TagName string  `json:"tag_name"`
	Draft   bool    `json:"draft"`
	Assets  []asset `json:"assets"`
	num     int
}

type asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

func tagNumber(tag string) int {
	m := tagRE.FindStringSubmatch(tag)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}

func (r release) find(name string) (asset, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a, true
		}
	}
	return asset{}, false
}

// Update installs the newest signed release newer than the current one, if any.
// A release that is signed but fails any check is refused with an error and nothing changes.
func (u *Updater) Update(ctx context.Context) (Result, error) {
	cur, _ := u.linkTag(currentLink)
	res := Result{Tag: cur}

	highest, err := u.highestInstalled(cur)
	if err != nil {
		return res, err
	}
	// Never go back to the current release or older, nor to a release rolled back from. The highest
	// release ever installed may be installed again, to repair a lost current link, but nothing older.
	held := u.heldTag()
	floor := max(tagNumber(cur), tagNumber(held), highest-1)
	if cur != "" && highest > max(tagNumber(cur), tagNumber(held)) {
		u.Log.Warn("a higher release than the current one was installed here before: older ones than that are skipped",
			slog.String("current", cur), slog.String("highest", fmt.Sprintf("r%d", highest)), slog.String("file", filepath.Join(u.StateDir, highestFile)))
	}

	// Every implementation's releases share one list, so the newest signed one can be on any page.
	var refused []error
	past := false
	for page := 1; page <= maxPages; page++ {
		rels, more, err := u.listReleases(ctx, page)
		if err != nil {
			return res, errors.Join(append(refused, err)...)
		}
		tag, errs, err := u.installNewest(ctx, rels, floor)
		refused = append(refused, errs...)
		if err != nil {
			return res, errors.Join(append(refused, err)...)
		}
		if tag != "" {
			if held != "" {
				_ = os.Remove(filepath.Join(u.StateDir, holdFile))
			}
			u.Log.Info("switched to release", slog.String("tag", tag), slog.String("previous", cur))
			return Result{Updated: true, Tag: tag, Previous: cur}, errors.Join(refused...)
		}
		// A page with nothing newer than the floor should be the end of it, but the list isn't strictly
		// in order (within a day it goes by name), so look at one more.
		done := past
		past = past || len(rels) > 0 && rels[0].num <= floor
		if !more || done {
			if len(refused) == 0 {
				u.Log.Info("no newer signed release", slog.String("current", cur), slog.String("held", held))
			}
			return res, errors.Join(refused...)
		}
	}
	return res, errors.Join(append(refused, fmt.Errorf("no newer signed release in the first %d releases, and there are more", maxPages*perPage))...)
}

// installNewest installs the newest of rels that is newer than floor, signed and valid, and returns
// its tag, or "" if there is none. One that fails verification is refused and reported, but doesn't
// block an older, valid signed release that is still newer than floor (each signature names its own
// tag, so falling back can't mix releases up). err means a valid one couldn't be written: that is
// this host's problem, so an older release isn't tried instead.
func (u *Updater) installNewest(ctx context.Context, rels []release, floor int) (tag string, refused []error, err error) {
	for _, r := range rels {
		if r.Draft || r.num <= floor {
			continue
		}
		_, hasBin := r.find(u.Asset)
		_, hasSum := r.find(u.Asset + ".sha256")
		_, hasSig := r.find(u.Asset + ".minisig")
		if !hasBin || !hasSum {
			u.Log.Info("skipping incomplete release", slog.String("tag", r.TagName))
			continue
		}
		if !hasSig {
			u.Log.Info("skipping unsigned release", slog.String("tag", r.TagName))
			continue
		}
		bin, sig, err := u.verifiedRelease(ctx, r)
		if err != nil {
			err = fmt.Errorf("refusing release %s: %w", r.TagName, err)
			u.Log.Error("refused release", slog.String("tag", r.TagName), slog.Any("err", err))
			refused = append(refused, err)
			continue
		}
		if err := u.install(r.TagName, bin, sig); err != nil {
			return "", refused, fmt.Errorf("install %s: %w", r.TagName, err)
		}
		return r.TagName, refused, nil
	}
	return "", refused, nil
}

// highestInstalled returns the number of the highest release ever installed here, 0 if none was.
// It is kept in its own file, so losing the current link doesn't let an older release in. When the
// file is behind cur (written by an updater that didn't keep it yet), it is brought up to date.
func (u *Updater) highestInstalled(cur string) (int, error) {
	path := filepath.Join(u.StateDir, highestFile)
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	n := tagNumber(strings.TrimSpace(string(b)))
	if c := tagNumber(cur); c > n {
		return c, writeFileAtomic(path, []byte(cur+"\n"))
	}
	if err == nil && n == 0 {
		return 0, fmt.Errorf("%s doesn't name a release, and there is no current one: write the newest tag this host ran to it, or delete it to accept any signed release", path)
	}
	return n, nil
}

// heldTag returns the tag recorded by Rollback: it and anything older are never reinstalled.
func (u *Updater) heldTag() string {
	b, err := os.ReadFile(filepath.Join(u.StateDir, holdFile))
	if err != nil {
		return ""
	}
	if t := strings.TrimSpace(string(b)); tagNumber(t) > 0 {
		return t
	}
	return ""
}

// listReleases returns one page of the repo's releases, those with a r<N> tag, newest first. more
// is false once the list has ended.
func (u *Updater) listReleases(ctx context.Context, page int) (out []release, more bool, err error) {
	body, err := u.get(ctx, fmt.Sprintf("%s/repos/%s/releases?per_page=%d&page=%d", u.APIBase, u.Repo, perPage, page), maxListSize)
	if err != nil {
		return nil, false, fmt.Errorf("list releases: %w", err)
	}
	var all []release
	if err := json.Unmarshal(body, &all); err != nil {
		return nil, false, fmt.Errorf("list releases: %w", err)
	}
	for _, r := range all {
		if r.num = tagNumber(r.TagName); r.num > 0 {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b release) int { return b.num - a.num })
	return out, len(all) > 0, nil
}

// verifiedRelease downloads r's binary, checksum and signature and returns the binary and the
// signature file only if all three agree and the signature is from the pinned key.
func (u *Updater) verifiedRelease(ctx context.Context, r release) (bin, sigText []byte, err error) {
	binA, _ := r.find(u.Asset)
	sumA, _ := r.find(u.Asset + ".sha256")
	sigA, _ := r.find(u.Asset + ".minisig")

	sigText, err = u.get(ctx, sigA.URL, maxSmallFile)
	if err != nil {
		return nil, nil, fmt.Errorf("download signature: %w", err)
	}
	sig, err := ParseSignature(string(sigText))
	if err != nil {
		return nil, nil, err
	}
	sumText, err := u.get(ctx, sumA.URL, maxSmallFile)
	if err != nil {
		return nil, nil, fmt.Errorf("download checksum: %w", err)
	}
	bin, err = u.get(ctx, binA.URL, maxBinarySize)
	if err != nil {
		return nil, nil, fmt.Errorf("download binary: %w", err)
	}

	sum := sha256.Sum256(bin)
	got := hex.EncodeToString(sum[:])
	want, name, err := parseSHA256File(string(sumText))
	if err != nil {
		return nil, nil, err
	}
	if name != u.Asset {
		return nil, nil, fmt.Errorf("checksum file is for %q, not %q", name, u.Asset)
	}
	if want != got {
		return nil, nil, fmt.Errorf("checksum mismatch: file says %s, binary is %s", want, got)
	}
	comment, err := Verify(u.PublicKey, bin, sig)
	if err != nil {
		return nil, nil, err
	}
	if exp := TrustedComment(r.TagName, u.Asset, got); comment != exp {
		return nil, nil, fmt.Errorf("signature is for %q, expected %q", comment, exp)
	}
	return bin, sigText, nil
}

// parseSHA256File parses one line of sha256sum output: "<hex>  <name>" (or "<hex> *<name>").
func parseSHA256File(text string) (sum, name string, err error) {
	line := strings.TrimSpace(strings.SplitN(strings.ReplaceAll(text, "\r\n", "\n"), "\n", 2)[0])
	sum, name, ok := strings.Cut(line, " ")
	name = strings.TrimPrefix(strings.TrimLeft(name, " "), "*")
	sum = strings.ToLower(sum)
	if !ok || len(sum) != 64 || name == "" {
		return "", "", errors.New("malformed checksum file")
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return "", "", errors.New("malformed checksum file")
	}
	return sum, name, nil
}

func (u *Updater) get(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	if err := requireHTTPS(rawURL); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ciabot-updater")
	if strings.HasPrefix(rawURL, u.APIBase+"/") {
		req.Header.Set("Accept", "application/vnd.github+json")
	}
	resp, err := u.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", rawURL, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("GET %s: response larger than %d bytes", rawURL, limit)
	}
	return body, nil
}

func requireHTTPS(rawURL string) error {
	p, err := url.Parse(rawURL)
	if err != nil || p.Scheme != "https" || p.Host == "" {
		return fmt.Errorf("refusing non-HTTPS URL %q", rawURL)
	}
	return nil
}

// HTTPSOnly makes c refuse redirects to anything but HTTPS. Returns c.
func HTTPSOnly(c *http.Client) *http.Client {
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return requireHTTPS(req.URL.String())
	}
	return c
}

// install writes bin to releases/<tag>/ciabot, with its signature as ciabot.minisig, and
// atomically points current at it, pointing previous at the old current. Older releases are
// removed.
func (u *Updater) install(tag string, bin, sig []byte) error {
	rels := filepath.Join(u.StateDir, releasesDir)
	if err := os.MkdirAll(rels, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(rels, ".tmp-"+tag+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp) // no-op once renamed
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	if err := writeFileSync(filepath.Join(tmp, BinaryName), bin, 0o755); err != nil {
		return err
	}
	if err := writeFileSync(filepath.Join(tmp, BinaryName+SignatureSuffix), sig, 0o644); err != nil {
		return err
	}
	final := filepath.Join(rels, tag)
	if err := os.RemoveAll(final); err != nil {
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		return err
	}
	syncDir(rels)

	// Before the links: if this run dies in between, the next one still installs this release, and
	// previous still names one to roll back to.
	if err := writeFileAtomic(filepath.Join(u.StateDir, highestFile), []byte(tag+"\n")); err != nil {
		return err
	}
	old, _ := u.linkTag(currentLink)
	if old != "" && old != tag {
		if err := u.setLink(prevLink, old); err != nil {
			return err
		}
	}
	if err := u.setLink(currentLink, tag); err != nil {
		return err
	}
	u.prune()
	return nil
}

// Rollback points current at previous and previous at the old current, and records the
// old current in the hold file so later runs don't reinstall it (or anything older). A
// signed release newer than the held one is installed as usual and clears the hold.
func (u *Updater) Rollback() (Result, error) {
	cur, _ := u.linkTag(currentLink)
	prev, err := u.linkTag(prevLink)
	if err != nil || prev == "" {
		return Result{Tag: cur}, errors.New("no previous release to roll back to")
	}
	if _, err := os.Stat(filepath.Join(u.StateDir, releasesDir, prev, BinaryName)); err != nil {
		return Result{Tag: cur}, fmt.Errorf("previous release %s is missing: %w", prev, err)
	}
	// Hold back the release we leave, or the next run would simply reinstall it.
	if cur != "" {
		if err := writeFileAtomic(filepath.Join(u.StateDir, holdFile), []byte(cur+"\n")); err != nil {
			return Result{Tag: cur}, err
		}
	}
	if err := u.setLink(currentLink, prev); err != nil {
		return Result{Tag: cur}, err
	}
	if cur != "" {
		if err := u.setLink(prevLink, cur); err != nil {
			return Result{Tag: prev}, err
		}
	}
	return Result{Updated: true, Tag: prev, Previous: cur}, nil
}

// linkTag returns the tag a link (current/previous) points at.
func (u *Updater) linkTag(name string) (string, error) {
	target, err := os.Readlink(filepath.Join(u.StateDir, name))
	if err != nil {
		return "", err
	}
	tag := filepath.Base(target)
	if tagNumber(tag) == 0 {
		return "", fmt.Errorf("%s points at %q, not a release", name, target)
	}
	return tag, nil
}

// setLink atomically points StateDir/name at releases/<tag> (relative), by renaming a new link over it.
func (u *Updater) setLink(name, tag string) error {
	link := filepath.Join(u.StateDir, name)
	tmp := filepath.Join(u.StateDir, "."+name+".tmp")
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Join(releasesDir, tag), tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDir(u.StateDir)
	return nil
}

// prune removes every release directory other than current and previous.
func (u *Updater) prune() {
	keep := map[string]bool{}
	for _, l := range []string{currentLink, prevLink} {
		if t, err := u.linkTag(l); err == nil {
			keep[t] = true
		}
	}
	rels := filepath.Join(u.StateDir, releasesDir)
	entries, err := os.ReadDir(rels)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !keep[e.Name()] {
			if err := os.RemoveAll(filepath.Join(rels, e.Name())); err != nil {
				u.Log.Warn("prune", slog.String("path", e.Name()), slog.Any("err", err))
			}
		}
	}
}

func writeFileSync(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(path, mode) // umask-independent
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	if err := writeFileSync(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}
