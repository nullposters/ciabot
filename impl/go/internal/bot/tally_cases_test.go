package bot

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// tallyCasesPath is the shared, language-neutral tally cases (see spec/cases/README.md).
const tallyCasesPath = "../../../../spec/cases/tally.json"

type caseTally struct {
	Name     string       `json:"name"`
	Words    []store.Word `json:"words"`
	Reaction string       `json:"reaction"`
	Header   string       `json:"header"`
	Cooldown int          `json:"cooldown_s"`
	SkipURLs bool         `json:"skip_urls"`
}

func (c caseTally) tally() store.Tally {
	return store.Tally{
		Name:     c.Name,
		Words:    c.Words,
		Reaction: c.Reaction,
		Header:   c.Header,
		Cooldown: time.Duration(c.Cooldown) * time.Second,
		SkipURLs: c.SkipURLs,
	}
}

type tallyCaseFile struct {
	Version        int         `json:"version"`
	DefaultTallies []caseTally `json:"default_tallies"`
	Counting       []struct {
		Name    string      `json:"name"`
		Tallies []caseTally `json:"tallies"`
		Text    string      `json:"text"`
		Want    *[]string   `json:"want"`
	} `json:"counting"`
	Reactions []struct {
		Name     string    `json:"name"`
		Reaction string    `json:"reaction"`
		Want     *[]string `json:"want"`
		Invalid  bool      `json:"invalid"`
	} `json:"reactions"`
}

// TestSharedTallyCases runs every case in spec/cases/tally.json.
func TestSharedTallyCases(t *testing.T) {
	data, err := os.ReadFile(tallyCasesPath)
	if err != nil {
		t.Fatalf("reading shared cases: %v", err)
	}
	var file tallyCaseFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // a misspelled field must fail, not silently become empty
	if err := dec.Decode(&file); err != nil {
		t.Fatalf("parsing %s: %v", tallyCasesPath, err)
	}
	if file.Version != 1 {
		t.Fatalf("version = %d, want 1", file.Version)
	}
	if len(file.Counting) == 0 || len(file.Reactions) == 0 {
		t.Fatal("no counting or reaction cases")
	}

	t.Run("default tallies", func(t *testing.T) {
		var want []store.Tally
		for _, c := range file.DefaultTallies {
			want = append(want, c.tally())
		}
		if got := store.DefaultTallies(); !reflect.DeepEqual(got, want) {
			t.Errorf("store.DefaultTallies() = %+v, want %+v", got, want)
		}
	})

	seen := map[string]bool{}
	unique := func(name string) {
		t.Helper()
		if name == "" || seen[name] {
			t.Fatalf("missing or duplicate case name %q", name)
		}
		seen[name] = true
	}
	for _, c := range file.Counting {
		unique(c.Name)
		t.Run("counting/"+c.Name, func(t *testing.T) {
			if c.Want == nil {
				t.Fatal("case has no \"want\"")
			}
			var tallies []store.Tally
			for _, ct := range c.Tallies {
				tallies = append(tallies, ct.tally())
			}
			got := []string{}
			for _, m := range matchingTallies(tallies, c.Text) {
				got = append(got, m.Name)
			}
			if !slices.Equal(got, *c.Want) {
				t.Errorf("matchingTallies(%q) = %q, want %q", c.Text, got, *c.Want)
			}
		})
	}
	for _, c := range file.Reactions {
		unique(c.Name)
		t.Run("reactions/"+c.Name, func(t *testing.T) {
			if (c.Want == nil) == !c.Invalid {
				t.Fatal("case needs exactly one of \"want\" and \"invalid\"")
			}
			got, err := parseReaction(c.Reaction)
			if c.Invalid {
				if err == nil {
					t.Errorf("parseReaction(%q) = %q, want an error", c.Reaction, got)
				}
				return
			}
			if err != nil || !slices.Equal(got, *c.Want) {
				t.Errorf("parseReaction(%q) = %q, %v; want %q", c.Reaction, got, err, *c.Want)
			}
		})
	}
}
