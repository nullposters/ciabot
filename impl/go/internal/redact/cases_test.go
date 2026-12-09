package redact

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/nullposters/ciabot/impl/go/internal/match"
)

// redactCasesPath is the shared, language-neutral redaction cases (see spec/cases/README.md).
const redactCasesPath = "../../../../spec/cases/redact.json"

type caseChances struct {
	Base       *int `json:"base"`
	Escalation *int `json:"escalation"`
	Max        *int `json:"max"`
}

func (c *caseChances) chances(t *testing.T, def Chances) Chances {
	t.Helper()
	if c == nil {
		return def
	}
	if c.Base == nil || c.Escalation == nil || c.Max == nil {
		t.Fatalf("chances must set base, escalation and max: %+v", c)
	}
	return Chances{Base: *c.Base, Escalation: *c.Escalation, Max: *c.Max}
}

type redactCaseFile struct {
	Version        int          `json:"version"`
	DefaultChances *caseChances `json:"default_chances"`
	DefaultStyles  []string     `json:"default_styles"`
	Chances        []struct {
		Name    string       `json:"name"`
		Chances *caseChances `json:"chances"`
		N       int          `json:"n"`
		Want    *int         `json:"want"`
	} `json:"chances"`
	Cases []struct {
		Name     string `json:"name"`
		Triggers []struct {
			Text string `json:"text"`
			Mode string `json:"mode"`
		} `json:"triggers"`
		Chances *caseChances `json:"chances"`
		Styles  []string     `json:"styles"`
		Text    string       `json:"text"`
		Draws   *[]int       `json:"draws"`
		Want    *struct {
			Text     string `json:"text"`
			Changed  bool   `json:"changed"`
			Found    int    `json:"found"`
			Redacted int    `json:"redacted"`
		} `json:"want"`
	} `json:"cases"`
}

// draws is the Rand for shared cases: it hands out the case's draws in order and fails the test if
// one is requested past the end or is out of range for the request. The caller checks that all
// draws were used.
type draws struct {
	t    *testing.T
	vals []int
	used int
}

func (d *draws) IntN(n int) int {
	d.t.Helper()
	if d.used >= len(d.vals) {
		d.t.Fatalf("IntN(%d): ran out after %d draws", n, len(d.vals))
	}
	v := d.vals[d.used]
	d.used++
	if v < 0 || v >= n {
		d.t.Fatalf("draw %d is %d, out of range for IntN(%d)", d.used-1, v, n)
	}
	return v
}

func loadRedactCases(t *testing.T) redactCaseFile {
	t.Helper()
	data, err := os.ReadFile(redactCasesPath)
	if err != nil {
		t.Fatalf("reading shared cases: %v", err)
	}
	var file redactCaseFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // a misspelled field must fail, not silently become empty
	if err := dec.Decode(&file); err != nil {
		t.Fatalf("parsing %s: %v", redactCasesPath, err)
	}
	if file.Version != 1 {
		t.Fatalf("%s: version %d, want 1", redactCasesPath, file.Version)
	}
	if file.DefaultChances == nil {
		t.Fatalf("%s: no default_chances", redactCasesPath)
	}
	if len(file.Chances) == 0 || len(file.Cases) == 0 {
		t.Fatalf("%s: no chances or no cases", redactCasesPath)
	}
	return file
}

// TestSharedDefaults checks that the defaults in spec/cases/redact.json are this package's defaults.
func TestSharedDefaults(t *testing.T) {
	file := loadRedactCases(t)
	if got := file.DefaultChances.chances(t, Chances{}); got != DefaultChances {
		t.Errorf("default_chances = %+v, DefaultChances = %+v", got, DefaultChances)
	}
	if !reflect.DeepEqual(file.DefaultStyles, DefaultStyles) {
		t.Errorf("default_styles = %q, DefaultStyles = %q", file.DefaultStyles, DefaultStyles)
	}
}

// TestSharedChancesCases runs the "chances" array of spec/cases/redact.json against Chances.For.
func TestSharedChancesCases(t *testing.T) {
	file := loadRedactCases(t)
	def := file.DefaultChances.chances(t, Chances{})
	seen := map[string]bool{}
	for _, c := range file.Chances {
		if c.Name == "" || seen[c.Name] {
			t.Fatalf("%s: missing or duplicate chances name %q", redactCasesPath, c.Name)
		}
		seen[c.Name] = true
		t.Run(c.Name, func(t *testing.T) {
			if c.Want == nil {
				t.Fatal("case has no \"want\"")
			}
			ch := c.Chances.chances(t, def)
			if got := ch.For(c.N); got != *c.Want {
				t.Errorf("%+v.For(%d) = %d, want %d", ch, c.N, got, *c.Want)
			}
		})
	}
}

// TestSharedRedactCases runs the "cases" array of spec/cases/redact.json. Every implementation runs
// the same file.
func TestSharedRedactCases(t *testing.T) {
	file := loadRedactCases(t)
	def := file.DefaultChances.chances(t, Chances{})
	seen := map[string]bool{}
	for _, c := range file.Cases {
		if c.Name == "" || seen[c.Name] {
			t.Fatalf("%s: missing or duplicate case name %q", redactCasesPath, c.Name)
		}
		seen[c.Name] = true
		t.Run(c.Name, func(t *testing.T) {
			if c.Want == nil || c.Draws == nil {
				t.Fatal("case needs \"draws\" and \"want\"")
			}
			triggers := make([]match.Term, 0, len(c.Triggers))
			for _, ct := range c.Triggers {
				mode, err := match.ParseMode(ct.Mode)
				if err != nil {
					t.Fatalf("trigger %q: %v", ct.Text, err)
				}
				triggers = append(triggers, match.Term{Text: ct.Text, Mode: mode})
			}
			// No styles means the defaults; TestSharedDefaults checks they match default_styles.
			rng := &draws{t: t, vals: *c.Draws}
			got := Redact(c.Text, triggers, c.Chances.chances(t, def), c.Styles, rng)
			want := Result{Text: c.Want.Text, Changed: c.Want.Changed, Found: c.Want.Found, Redacted: c.Want.Redacted}
			if got != want {
				t.Errorf("Redact(%q) = %+v, want %+v", c.Text, got, want)
			}
			if rng.used != len(rng.vals) {
				t.Errorf("used %d of %d draws", rng.used, len(rng.vals))
			}
		})
	}
}
