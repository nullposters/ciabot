package redact

import (
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/nullposters/ciabot/impl/go/internal/match"
)

// script is a Rand that returns fixed values in order, so a test can say exactly which rolls hit.
// It fails the test if Redact asks for more values than scripted or for an out-of-range one.
type script struct {
	t    *testing.T
	vals []int
	used int
}

func (s *script) IntN(n int) int {
	s.t.Helper()
	if s.used >= len(s.vals) {
		s.t.Fatalf("IntN(%d) called more than the %d scripted times", n, len(s.vals))
	}
	v := s.vals[s.used]
	s.used++
	if v < 0 || v >= n {
		s.t.Fatalf("scripted value %d out of range for IntN(%d)", v, n)
	}
	return v
}

func seeded(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, seed))
}

var bomb = []match.Term{{Text: "bomb"}}

func TestChancesFor(t *testing.T) {
	tests := []struct {
		name string
		c    Chances
		n    int
		want int
	}{
		{"first word gets base", DefaultChances, 0, 20},
		{"second word escalates", DefaultChances, 1, 35},
		{"third word escalates again", DefaultChances, 2, 50},
		{"capped at max", DefaultChances, 5, 90},
		{"far past max stays capped", DefaultChances, 100, 90},
		{"max above 100 clamps to 100", Chances{Base: 90, Escalation: 50, Max: 150}, 1, 100},
		{"negative clamps to 0", Chances{Base: 10, Escalation: -20, Max: 90}, 1, 0},
		{"zero chances never redact", Chances{}, 3, 0},
		{"no escalation", Chances{Base: 50, Max: 90}, 4, 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.c.For(tt.n); got != tt.want {
				t.Errorf("%+v.For(%d) = %d, want %d", tt.c, tt.n, got, tt.want)
			}
		})
	}
}

func TestRedactScripted(t *testing.T) {
	styles := []string{"[A]", "[B]", "[C]"}
	tests := []struct {
		name     string
		text     string
		triggers []match.Term
		c        Chances
		styles   []string
		rolls    []int // IntN values in call order: a roll per occurrence, then a style pick per hit
		want     Result
	}{
		{
			name: "no trigger uses no randomness", text: "hello there", triggers: bomb, c: DefaultChances, styles: styles,
			want: Result{Text: "hello there"},
		},
		{
			name: "trigger only in code is ignored", text: "`bomb`", triggers: bomb, c: DefaultChances, styles: styles,
			want: Result{Text: "`bomb`"},
		},
		{
			name: "zero redactions is a normal outcome", text: "bomb bomb bomb", triggers: bomb, c: DefaultChances, styles: styles,
			rolls: []int{20, 35, 50}, // each roll lands exactly on its chance, which misses (20%, 35%, 50%)
			want:  Result{Text: "bomb bomb bomb", Found: 3},
		},
		{
			name: "escalation: a roll that misses the first word hits the third", text: "bomb, bomb and bomb!", triggers: bomb, c: DefaultChances, styles: styles,
			rolls: []int{40, 40, 40, 1}, // 40 >= 20 miss, 40 >= 35 miss, 40 < 50 hit, style [B]
			want:  Result{Text: "bomb, bomb and `[B]`!", Changed: true, Found: 3, Redacted: 1},
		},
		{
			name: "every word redacted", text: "bomb bomb", triggers: bomb, c: Chances{Base: 100, Max: 100}, styles: styles,
			rolls: []int{99, 0, 99, 2},
			want:  Result{Text: "`[A]` `[C]`", Changed: true, Found: 2, Redacted: 2},
		},
		{
			name: "first word hits at base chance", text: "a BOMB.", triggers: bomb, c: DefaultChances, styles: styles,
			rolls: []int{19, 0},
			want:  Result{Text: "a `[A]`.", Changed: true, Found: 1, Redacted: 1},
		},
		{
			name: "zero chance never redacts", text: "bomb", triggers: bomb, c: Chances{}, styles: styles,
			rolls: []int{0},
			want:  Result{Text: "bomb", Found: 1},
		},
		{
			name: "only the matched part of a substring trigger is replaced", text: "nodejs", triggers: []match.Term{{Text: "js", Mode: match.ModeSubstring}}, c: Chances{Base: 100, Max: 100}, styles: styles,
			rolls: []int{0, 0},
			want:  Result{Text: "node`[A]`", Changed: true, Found: 1, Redacted: 1},
		},
		{
			name: "phrase replaced as a whole", text: "a dirty  bomb here", triggers: []match.Term{{Text: "dirty bomb"}}, c: Chances{Base: 100, Max: 100}, styles: styles,
			rolls: []int{0, 1},
			want:  Result{Text: "a `[B]` here", Changed: true, Found: 1, Redacted: 1},
		},
		{
			name: "chance counts trigger occurrences across different words", text: "bomb terrorist", triggers: []match.Term{{Text: "bomb"}, {Text: "terrorist"}}, c: DefaultChances, styles: styles,
			rolls: []int{25, 25, 0}, // 25 >= 20 miss on word 0, 25 < 35 hit on word 1
			want:  Result{Text: "bomb `[A]`", Changed: true, Found: 2, Redacted: 1},
		},
		{
			name: "backticks in a style are removed", text: "bomb", triggers: bomb, c: Chances{Base: 100, Max: 100}, styles: []string{"`[X]`"},
			rolls: []int{0, 0},
			want:  Result{Text: "`[X]`", Changed: true, Found: 1, Redacted: 1},
		},
		{
			name: "style that is only backticks falls back", text: "bomb", triggers: bomb, c: Chances{Base: 100, Max: 100}, styles: []string{"``"},
			rolls: []int{0, 0},
			want:  Result{Text: "`[REDACTED]`", Changed: true, Found: 1, Redacted: 1},
		},
		{
			name: "empty styles use the defaults", text: "bomb", triggers: bomb, c: Chances{Base: 100, Max: 100}, styles: nil,
			rolls: []int{0, len(DefaultStyles) - 1},
			want:  Result{Text: "`" + DefaultStyles[len(DefaultStyles)-1] + "`", Changed: true, Found: 1, Redacted: 1},
		},
		{
			name: "mentions and URLs survive untouched", text: "<@1> bomb https://x.test/bomb", triggers: bomb, c: Chances{Base: 100, Max: 100}, styles: styles,
			rolls: []int{0, 0},
			want:  Result{Text: "<@1> `[A]` https://x.test/bomb", Changed: true, Found: 1, Redacted: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rng := &script{t: t, vals: tt.rolls}
			got := Redact(tt.text, tt.triggers, tt.c, tt.styles, rng)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Redact(%q) = %+v, want %+v", tt.text, got, tt.want)
			}
			if rng.used != len(tt.rolls) {
				t.Errorf("used %d of %d scripted values", rng.used, len(tt.rolls))
			}
		})
	}
}

// TestRedactSeeded pins exact outcomes for a seeded generator. math/rand/v2's PCG is a specified
// algorithm, so these stay stable across Go versions and platforms.
func TestRedactSeeded(t *testing.T) {
	text := "bomb bomb bomb bomb bomb bomb"
	styles := []string{"[A]", "[B]"}
	var outs []string
	for seed := uint64(1); seed <= 4; seed++ {
		outs = append(outs, Redact(text, bomb, DefaultChances, styles, seeded(seed)).Text)
	}
	// Same seed, same result.
	for seed := uint64(1); seed <= 4; seed++ {
		if got := Redact(text, bomb, DefaultChances, styles, seeded(seed)).Text; got != outs[seed-1] {
			t.Fatalf("seed %d not reproducible: %q then %q", seed, outs[seed-1], got)
		}
	}
	want := []string{
		"bomb `[A]` bomb `[A]` bomb `[B]`",
		"`[A]` bomb `[B]` bomb `[B]` `[A]`",
		"bomb bomb `[B]` `[B]` bomb `[B]`",
		"bomb bomb `[B]` `[B]` bomb `[A]`",
	}
	if !reflect.DeepEqual(outs, want) {
		t.Errorf("seeded outcomes = %q, want %q", outs, want)
	}
}

// TestRedactEscalationFrequencies checks the per-position redaction rates over many seeded runs:
// with the defaults, trigger words 0 to 6 are redacted about 20%, 35%, 50%, 65%, 80%, 90% and 90%
// of the time, and a lone trigger is left alone about 80% of the time.
func TestRedactEscalationFrequencies(t *testing.T) {
	const runs = 20000
	text := "bomb bomb bomb bomb bomb bomb bomb"
	rng := seeded(58)
	hits := make([]int, 7)
	for range runs {
		res := Redact(text, bomb, DefaultChances, []string{"[R]"}, rng)
		if !res.Changed {
			if res.Text != text || res.Redacted != 0 {
				t.Fatalf("unchanged result altered text: %+v", res)
			}
			continue
		}
		for i, w := range strings.Fields(res.Text) {
			if w == "`[R]`" {
				hits[i]++
			}
		}
	}
	for i, h := range hits {
		got := float64(h) / runs * 100
		want := float64(DefaultChances.For(i))
		if got < want-2 || got > want+2 {
			t.Errorf("word %d redacted %.1f%% of the time, want %.0f%% ± 2", i, got, want)
		}
	}
	// With seven triggers nothing is redacted only ~0.04% of the time, so check the zero outcome on
	// a single trigger, where it is the usual result.
	zero := 0
	for range runs {
		if !Redact("bomb", bomb, DefaultChances, nil, rng).Changed {
			zero++
		}
	}
	if got := float64(zero) / runs * 100; got < 78 || got > 82 {
		t.Errorf("single trigger left alone %.1f%% of the time, want 80%% ± 2", got)
	}
}

func TestRedactKeepsCodeSpansApart(t *testing.T) {
	const zw = "​"
	always := Chances{Base: 100, Max: 100}
	js := []match.Term{{Text: "js", Mode: match.ModeSubstring}}
	tests := []struct {
		name     string
		text     string
		triggers []match.Term
		want     string
	}{
		{"code span before", "`x`bomb", bomb, "`x`" + zw + "`[R]`"},
		{"code span after", "bomb`x`", bomb, "`[R]`" + zw + "`x`"},
		{"unclosed backtick before", "a`bomb", bomb, "a`" + zw + "`[R]`"},
		{"unclosed fence before", "```bomb", bomb, "```" + zw + "`[R]`"},
		{"adjacent replacements", "jsjs", js, "`[R]`" + zw + "`[R]`"},
		{"no padding without a backtick", "bomb-bomb", bomb, "`[R]`-`[R]`"},
		{"multi-byte text around", "ünï bomb 💣", bomb, "ünï `[R]` 💣"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Redact(tt.text, tt.triggers, always, []string{"[R]"}, seeded(1)).Text
			if got != tt.want {
				t.Errorf("Redact(%q) = %q, want %q", tt.text, got, tt.want)
			}
		})
	}
}

func TestRedactWithNilMatcherChangesNothing(t *testing.T) {
	got := RedactWith("bomb", nil, DefaultChances, nil, seeded(1))
	if want := (Result{Text: "bomb"}); got != want {
		t.Errorf("RedactWith(nil) = %+v, want %+v", got, want)
	}
}

func TestRedactWithReusesMatcher(t *testing.T) {
	m := match.New(bomb)
	for _, text := range []string{"bomb", "no trigger", "bomb bomb"} {
		a := RedactWith(text, m, DefaultChances, nil, seeded(7))
		b := Redact(text, bomb, DefaultChances, nil, seeded(7))
		if a != b {
			t.Errorf("RedactWith(%q) = %+v, Redact = %+v", text, a, b)
		}
	}
}
