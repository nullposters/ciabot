package redact

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/nullposters/ciabot/impl/go/internal/match"
)

func TestSharedRandomRedaction(t *testing.T) {
	type chances struct {
		Random int `json:"random"`
		Word   int `json:"random_word"`
	}
	var f struct {
		Defaults chances `json:"default_chances"`
		Cases    []struct {
			Name, Text string
			Triggers   []match.Term
			Chances    *chances
			Styles     []string
			Draws      []int
			Want       *string
		}
	}
	raw, err := os.ReadFile("../../../../spec/cases/random_redact.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			chances := f.Defaults
			if c.Chances != nil {
				chances = *c.Chances
			}
			rng := &draws{t: t, vals: c.Draws}
			res := WithRandom(c.Text, match.New(c.Triggers), DefaultChances, chances.Random, chances.Word, c.Styles, rng, nil)
			if rng.used != len(c.Draws) {
				t.Errorf("used %d of %d draws", rng.used, len(c.Draws))
			}
			want := c.Text
			if c.Want != nil {
				want = *c.Want
			}
			if res.Text != want || res.Changed != (c.Want != nil) {
				t.Errorf("got %+v, want %q", res, want)
			}
		})
	}
}
