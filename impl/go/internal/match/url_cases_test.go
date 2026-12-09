package match

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// urlCasesPath is the shared, language-neutral URL detection cases (see spec/cases/README.md).
const urlCasesPath = "../../../../spec/cases/url.json"

type urlCaseFile struct {
	Version int `json:"version"`
	Cases   []struct {
		Name string `json:"name"`
		Text string `json:"text"`
		Want *bool  `json:"want"`
	} `json:"cases"`
}

// TestSharedURLCases runs every case in spec/cases/url.json against HasURL.
func TestSharedURLCases(t *testing.T) {
	data, err := os.ReadFile(urlCasesPath)
	if err != nil {
		t.Fatalf("reading shared cases: %v", err)
	}
	var file urlCaseFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // a misspelled field must fail, not silently become empty
	if err := dec.Decode(&file); err != nil {
		t.Fatalf("parsing %s: %v", urlCasesPath, err)
	}
	if file.Version != 1 {
		t.Fatalf("%s: version %d, want 1", urlCasesPath, file.Version)
	}
	if len(file.Cases) == 0 {
		t.Fatalf("%s: no cases", urlCasesPath)
	}
	seen := map[string]bool{}
	for _, c := range file.Cases {
		if c.Name == "" || seen[c.Name] {
			t.Fatalf("%s: missing or duplicate case name %q", urlCasesPath, c.Name)
		}
		seen[c.Name] = true
		t.Run(c.Name, func(t *testing.T) {
			if c.Want == nil {
				t.Fatal("case has no \"want\"")
			}
			if got := HasURL(c.Text); got != *c.Want {
				t.Errorf("HasURL(%q) = %v, want %v", c.Text, got, *c.Want)
			}
		})
	}
}
