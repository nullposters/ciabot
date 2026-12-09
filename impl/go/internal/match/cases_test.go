package match

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// matchCasesPath is the shared, language-neutral matcher cases (see spec/cases/README.md).
const matchCasesPath = "../../../../spec/cases/match.json"

type matchCaseFile struct {
	Version int         `json:"version"`
	Cases   []matchCase `json:"cases"`
}

type matchCase struct {
	Name  string `json:"name"`
	Terms []struct {
		Text string `json:"text"`
		Mode string `json:"mode"`
	} `json:"terms"`
	Text string    `json:"text"`
	Want *[]string `json:"want"`
}

// TestSharedCases runs every case in spec/cases/match.json. Every implementation runs the same file.
func TestSharedCases(t *testing.T) {
	data, err := os.ReadFile(matchCasesPath)
	if err != nil {
		t.Fatalf("reading shared cases: %v", err)
	}
	var file matchCaseFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // a misspelled field must fail, not silently become empty
	if err := dec.Decode(&file); err != nil {
		t.Fatalf("parsing %s: %v", matchCasesPath, err)
	}
	if file.Version != 1 {
		t.Fatalf("%s: version %d, want 1", matchCasesPath, file.Version)
	}
	if len(file.Cases) == 0 {
		t.Fatalf("%s: no cases", matchCasesPath)
	}
	seen := map[string]bool{}
	for _, c := range file.Cases {
		if c.Name == "" || seen[c.Name] {
			t.Fatalf("%s: missing or duplicate case name %q", matchCasesPath, c.Name)
		}
		seen[c.Name] = true
		t.Run(c.Name, func(t *testing.T) {
			if c.Want == nil {
				t.Fatal("case has no \"want\"")
			}
			terms := make([]Term, 0, len(c.Terms))
			for _, ct := range c.Terms {
				mode, err := ParseMode(ct.Mode)
				if err != nil {
					t.Fatalf("term %q: %v", ct.Text, err)
				}
				terms = append(terms, Term{Text: ct.Text, Mode: mode})
			}
			got := found(New(terms), c.Text)
			if got == nil {
				got = []string{}
			}
			if !reflect.DeepEqual(got, *c.Want) {
				t.Errorf("Find(%q) = %q, want %q", c.Text, got, *c.Want)
			}
		})
	}
}
