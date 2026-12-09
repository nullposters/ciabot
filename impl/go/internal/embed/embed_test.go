package embed

import (
	"slices"
	"strings"
	"testing"

	"github.com/nullposters/ciabot/impl/go/internal/match"
)

func TestTrim(t *testing.T) {
	tests := []struct{ in, want string }{
		{"https://x.test/a", "https://x.test/a"},
		{"https://x.test/a).", "https://x.test/a"},
		{"https://x.test/a(b)", "https://x.test/a(b)"},
		{"https://x.test/a(b))", "https://x.test/a(b)"},
		{"https://x.test/a]", "https://x.test/a"},
		{"https://x.test/[a]", "https://x.test/[a]"},
		{"https://x.test/a!?…", "https://x.test/a!?…"}, // a non-ASCII rune stops the trim
		{"https://x.test/a**", "https://x.test/a"},
		{"https://x.test/a>", "https://x.test/a"},
		{"...", ""},
	}
	for _, tt := range tests {
		if got := trim(tt.in); got != tt.want {
			t.Errorf("trim(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestSpoilerSpans(t *testing.T) {
	tests := []struct {
		text string
		want [][2]int
	}{
		{"no spoilers", nil},
		{"||a||", [][2]int{{0, 5}}},
		{"||a|| ||b||", [][2]int{{0, 5}, {6, 11}}},
		{"||a|| ||b", [][2]int{{0, 5}}},
		{"`||` ||a||", [][2]int{{5, 10}}},
		{"||`a||`||", [][2]int{{0, 9}}},
	}
	for _, tt := range tests {
		if got := spoilerSpans(tt.text, match.CodeSpans(tt.text)); !slices.Equal(got, tt.want) {
			t.Errorf("spoilerSpans(%q) = %v, want %v", tt.text, got, tt.want)
		}
	}
}

func TestFixLink(t *testing.T) {
	rules := []Rule{{Site: "instagram.com", Host: "kkinstagram.com"}, {Site: "youtube.com", Host: "yt.example", KeepQuery: true}}
	tests := []struct {
		link   string
		want   string
		wantOK bool
	}{
		{"https://instagram.com/p/A", "https://kkinstagram.com/p/A", true},
		{"http://INSTAGRAM.com/P/a", "https://kkinstagram.com/P/a", true},
		{"https://instagram.com/p/A#x?y", "https://kkinstagram.com/p/A", true},
		{"https://youtube.com/watch?v=1#t", "https://yt.example/watch?v=1", true},
		{"https://youtube.com/watch#t?v=1", "https://yt.example/watch", true},
		{"https://instagram.com/", "", false},
		{"https://instagram.com#a", "", false},
		{"ftp://instagram.com/p/A", "", false},
		{"https://instagram.com:80/p/A", "", false},
		{"https://a@instagram.com/p/A", "", false},
		{"https://evilinstagram.com/p/A", "", false},
	}
	for _, tt := range tests {
		got, ok := FixLink(tt.link, rules)
		if got != tt.want || ok != tt.wantOK {
			t.Errorf("FixLink(%q) = %q, %v; want %q, %v", tt.link, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestFindRepeatPastLimitStillHides(t *testing.T) {
	// A repeat of a link already in the reply is fixed, even once the reply is full.
	text := strings.Repeat("https://instagram.com/p/A ", 1) +
		"https://instagram.com/p/B https://instagram.com/p/C https://instagram.com/p/D https://instagram.com/p/E https://instagram.com/p/A"
	got := Find(text, DefaultRules())
	if len(got.Links) != MaxLinks || !got.HidePreviews {
		t.Errorf("Find = %+v, want %d links and hidden previews", got, MaxLinks)
	}
}

func TestProblems(t *testing.T) {
	many := make([]Rule, MaxRules+1)
	for i := range many {
		many[i] = Rule{Site: string(rune('a'+i)) + ".test", Host: "fix.example"}
	}
	tests := []struct {
		name  string
		rules []Rule
		want  []string // substrings, one per problem
	}{
		{"defaults", DefaultRules(), nil},
		{"none", nil, nil},
		{"too many", many, []string{"at most 20"}},
		{"duplicate site", []Rule{{Site: "a.test", Host: "b.test"}, {Site: "a.test", Host: "c.test"}}, []string{"listed twice"}},
		{"not normalized", []Rule{{Site: "WWW.a.test", Host: "b.test"}}, []string{"must be written like"}},
		{"bad site", []Rule{{Site: "localhost", Host: "b.test"}}, []string{"isn't a domain"}},
		{"host under site", []Rule{{Site: "a.test", Host: "x.a.test"}}, []string{"part of a.test itself"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Problems(tt.rules)
			if len(got) != len(tt.want) {
				t.Fatalf("Problems = %v, want %d problems", got, len(tt.want))
			}
			for i, w := range tt.want {
				if !strings.Contains(got[i].Error(), w) {
					t.Errorf("problem %d = %q, want it to mention %q", i, got[i], w)
				}
			}
		})
	}
}

func TestDefaultRulesAreValid(t *testing.T) {
	if errs := Problems(DefaultRules()); len(errs) > 0 {
		t.Errorf("default rules have problems: %v", errs)
	}
	// Each call returns a fresh slice, so callers can't change the defaults.
	a := DefaultRules()
	a[0].Host = "changed.test"
	if DefaultRules()[0].Host == "changed.test" {
		t.Error("DefaultRules shares its slice")
	}
}
