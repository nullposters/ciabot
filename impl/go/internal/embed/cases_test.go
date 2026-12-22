package embed

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// casesPath is the shared, language-neutral embed-fix cases (see spec/cases/README.md).
const casesPath = "../../../../spec/cases/embed.json"

type caseRule struct {
	Site      string `json:"site"`
	Host      string `json:"host"`
	KeepQuery bool   `json:"keep_query"`
	Upload    bool   `json:"upload"`
}

type caseFile struct {
	Version      int        `json:"version"`
	DefaultRules []caseRule `json:"default_rules"`
	Cases        []struct {
		Name         string      `json:"name"`
		Rules        *[]caseRule `json:"rules"`
		Text         string      `json:"text"`
		Want         *[]string   `json:"want"`
		HidePreviews *bool       `json:"hide_previews"`
		Upload       *[]string   `json:"upload"`
	} `json:"cases"`
	Sites []struct {
		Name    string  `json:"name"`
		Value   string  `json:"value"`
		Want    *string `json:"want"`
		Invalid bool    `json:"invalid"`
	} `json:"sites"`
	Hosts []struct {
		Name    string  `json:"name"`
		Site    string  `json:"site"`
		Value   string  `json:"value"`
		Want    *string `json:"want"`
		Invalid bool    `json:"invalid"`
	} `json:"hosts"`
}

func toRules(rs []caseRule) []Rule {
	out := make([]Rule, len(rs))
	for i, r := range rs {
		out[i] = Rule(r)
	}
	return out
}

func loadCases(t *testing.T) caseFile {
	t.Helper()
	data, err := os.ReadFile(casesPath)
	if err != nil {
		t.Fatalf("reading shared cases: %v", err)
	}
	var file caseFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // a misspelled field must fail, not silently become empty
	if err := dec.Decode(&file); err != nil {
		t.Fatalf("parsing %s: %v", casesPath, err)
	}
	if file.Version != 1 {
		t.Fatalf("%s: version %d, want 1", casesPath, file.Version)
	}
	if len(file.Cases) == 0 || len(file.Sites) == 0 || len(file.Hosts) == 0 {
		t.Fatalf("%s: cases, sites or hosts missing", casesPath)
	}
	return file
}

// uniqueNames fails on a missing or repeated case name.
func uniqueNames(t *testing.T, section string, names []string) {
	t.Helper()
	seen := map[string]bool{}
	for _, n := range names {
		if n == "" || seen[n] {
			t.Fatalf("%s %s: missing or duplicate case name %q", casesPath, section, n)
		}
		seen[n] = true
	}
}

// TestSharedDefaultRules checks DefaultRules equals the shared default_rules.
func TestSharedDefaultRules(t *testing.T) {
	file := loadCases(t)
	if got, want := DefaultRules(), toRules(file.DefaultRules); !slices.Equal(got, want) {
		t.Errorf("DefaultRules() = %+v, want %+v", got, want)
	}
}

// TestSharedCases runs every case in spec/cases/embed.json "cases" against Find.
func TestSharedCases(t *testing.T) {
	file := loadCases(t)
	var names []string
	for _, c := range file.Cases {
		names = append(names, c.Name)
	}
	uniqueNames(t, "cases", names)
	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) {
			if c.Want == nil || c.HidePreviews == nil {
				t.Fatal("case needs \"want\" and \"hide_previews\"")
			}
			rules := toRules(file.DefaultRules)
			if c.Rules != nil {
				rules = toRules(*c.Rules)
			}
			got := Find(c.Text, rules, nil)
			if !slices.Equal(got.Links, *c.Want) && (len(got.Links) > 0 || len(*c.Want) > 0) {
				t.Errorf("Find(%q).Links = %q, want %q", c.Text, got.Links, *c.Want)
			}
			if got.HidePreviews != *c.HidePreviews {
				t.Errorf("Find(%q).HidePreviews = %v, want %v", c.Text, got.HidePreviews, *c.HidePreviews)
			}
			if c.Upload != nil {
				sources := []string{}
				for _, u := range got.Uploads {
					sources = append(sources, u.Source)
					if u.Index < 0 || u.Index >= len(got.Links) {
						t.Errorf("Find(%q): upload %q has index %d, outside the %d links", c.Text, u.Source, u.Index, len(got.Links))
					}
				}
				if !slices.Equal(sources, *c.Upload) {
					t.Errorf("Find(%q) uploads = %q, want %q", c.Text, sources, *c.Upload)
				}
			}
		})
	}
}

// TestSharedSites runs the "sites" cases against ParseSite.
func TestSharedSites(t *testing.T) {
	file := loadCases(t)
	var names []string
	for _, c := range file.Sites {
		names = append(names, c.Name)
	}
	uniqueNames(t, "sites", names)
	for _, c := range file.Sites {
		t.Run(c.Name, func(t *testing.T) {
			if (c.Want == nil) == !c.Invalid {
				t.Fatal("case needs exactly one of \"want\" and \"invalid\"")
			}
			got, err := ParseSite(c.Value)
			switch {
			case c.Invalid && err == nil:
				t.Errorf("ParseSite(%q) = %q, want an error", c.Value, got)
			case !c.Invalid && err != nil:
				t.Errorf("ParseSite(%q) error: %v", c.Value, err)
			case !c.Invalid && got != *c.Want:
				t.Errorf("ParseSite(%q) = %q, want %q", c.Value, got, *c.Want)
			}
		})
	}
}

// TestSharedHosts runs the "hosts" cases against ParseHost.
func TestSharedHosts(t *testing.T) {
	file := loadCases(t)
	var names []string
	for _, c := range file.Hosts {
		names = append(names, c.Name)
	}
	uniqueNames(t, "hosts", names)
	for _, c := range file.Hosts {
		t.Run(c.Name, func(t *testing.T) {
			if (c.Want == nil) == !c.Invalid {
				t.Fatal("case needs exactly one of \"want\" and \"invalid\"")
			}
			got, err := ParseHost(c.Value, c.Site)
			switch {
			case c.Invalid && err == nil:
				t.Errorf("ParseHost(%q, %q) = %q, want an error", c.Value, c.Site, got)
			case !c.Invalid && err != nil:
				t.Errorf("ParseHost(%q, %q) error: %v", c.Value, c.Site, err)
			case !c.Invalid && got != *c.Want:
				t.Errorf("ParseHost(%q, %q) = %q, want %q", c.Value, c.Site, got, *c.Want)
			}
		})
	}
}

// readCaseFile reads another shared case file, failing on fields v doesn't have.
func readCaseFile(t *testing.T, name string, v any) {
	t.Helper()
	data, err := os.ReadFile("../../../../spec/cases/" + name)
	if err != nil {
		t.Fatalf("reading shared cases: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("parsing %s: %v", name, err)
	}
}

// TestSharedReplaceCases runs every case in spec/cases/embed_replace.json.
func TestSharedReplaceCases(t *testing.T) {
	var file struct {
		Version int `json:"version"`
		Cases   []struct {
			Name  string      `json:"name"`
			Rules *[]caseRule `json:"rules"`
			Text  string      `json:"text"`
			Want  *string     `json:"want"`
		} `json:"cases"`
		Tracking []struct {
			Name  string      `json:"name"`
			Rules *[]caseRule `json:"rules"`
			Text  string      `json:"text"`
			Want  *bool       `json:"want"`
		} `json:"tracking"`
	}
	readCaseFile(t, "embed_replace.json", &file)
	if file.Version != 1 || len(file.Cases) == 0 || len(file.Tracking) == 0 {
		t.Fatalf("version %d, %d cases, %d tracking", file.Version, len(file.Cases), len(file.Tracking))
	}
	rules := func(own *[]caseRule) []Rule {
		if own != nil {
			return toRules(*own)
		}
		return toRules(loadCases(t).DefaultRules)
	}
	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) {
			got, ok := FixText(c.Text, rules(c.Rules), nil)
			if ok != (c.Want != nil) || ok && got != *c.Want {
				t.Errorf("FixText(%q) = %q, %t; want %v", c.Text, got, ok, c.Want)
			}
		})
	}
	for _, c := range file.Tracking {
		t.Run("tracking/"+c.Name, func(t *testing.T) {
			if c.Want == nil {
				t.Fatal("case needs \"want\"")
			}
			if got := HasTracking(c.Text, rules(c.Rules)); got != *c.Want {
				t.Errorf("HasTracking(%q) = %t, want %t", c.Text, got, *c.Want)
			}
		})
	}
}

// TestSharedFakeQueryCases runs every case in spec/cases/fake_query.json.
func TestSharedFakeQueryCases(t *testing.T) {
	var file struct {
		Version int `json:"version"`
		Cases   []struct {
			Name  string `json:"name"`
			Query string `json:"query"`
			Mask  string `json:"mask"`
		} `json:"cases"`
	}
	readCaseFile(t, "fake_query.json", &file)
	if file.Version != 1 || len(file.Cases) == 0 {
		t.Fatalf("version %d, %d cases", file.Version, len(file.Cases))
	}
	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) {
			for range 50 {
				checkMask(t, c.Query, FakeQuery(c.Query), c.Mask)
			}
		})
	}
}

// checkMask checks a fake query against its mask (see spec/cases/README.md).
func checkMask(t *testing.T, query, fake, mask string) {
	t.Helper()
	q, f := []rune(query), []rune(fake)
	if len(q) != len(mask) || len(f) != len(mask) {
		t.Fatalf("FakeQuery(%q) = %q: %d characters, mask %q has %d", query, fake, len(f), mask, len(mask))
	}
	for i, m := range mask {
		ok := false
		switch m {
		case '-':
			ok = f[i] == q[i]
		case 'a':
			ok = 'a' <= f[i] && f[i] <= 'z'
		case 'A':
			ok = 'A' <= f[i] && f[i] <= 'Z'
		case '0':
			ok = '0' <= f[i] && f[i] <= '9'
		}
		if !ok {
			t.Fatalf("FakeQuery(%q) = %q, against mask %q at %d", query, fake, mask, i)
		}
	}
}
