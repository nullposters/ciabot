package embed

import (
	"fmt"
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

func TestLinksNeedADomain(t *testing.T) {
	// A host that isn't a name is no site's, also when a stored rule would fit its last parts.
	rules := []Rule{{Site: "0.1", Host: "a.example"}, {Site: "1", Host: "b.example"}, {Site: "instagram.com", Host: "kkinstagram.com"}}
	for _, host := range []string{"127.0.0.1", "10.1", "0x7f.0.0.0x1", "0177.0.0.01", "1", "2130706433", "localhost", "[::1]", "[::ffff:127.0.0.1]",
		"instagram.com.", "www..instagram.com", "-.instagram.com", "a_b.instagram.com", "%31.instagram.com", strings.Repeat("a.", 130) + "instagram.com"} {
		if got, ok := FixLink("https://"+host+"/p/A", rules); ok {
			t.Errorf("FixLink of a link to %s = %q, want none", host, got)
		}
	}
	for _, value := range []string{"127.0.0.1", "0.1", "10.1", "0x7f.0.0.0x1", "0177.0.0.01", "https://169.254.169.254/x", "www.0.1", "[::1]", "localhost", "a.123", "a.0x1"} {
		if got, err := ParseSite(value); err == nil {
			t.Errorf("ParseSite(%q) = %q, want it refused", value, got)
		}
		if got, err := ParseHost(value, "instagram.com"); err == nil {
			t.Errorf("ParseHost(%q) = %q, want it refused", value, got)
		}
	}
	for _, value := range []string{"instagram.com", "1.example", "4chan.org", "example.co1", "xn--e1afmkfd.xn--p1ai"} {
		if got, err := ParseSite(value); err != nil || got != value {
			t.Errorf("ParseSite(%q) = %q, %v", value, got, err)
		}
	}
}

func TestFindRepeatPastLimitStillHides(t *testing.T) {
	// A repeat of a link already in the reply is fixed, even once the reply is full.
	text := strings.Repeat("https://instagram.com/p/A ", 1) +
		"https://instagram.com/p/B https://instagram.com/p/C https://instagram.com/p/D https://instagram.com/p/E https://instagram.com/p/A"
	got := Find(text, DefaultRules(), nil)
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

func TestFakeQueryDraws(t *testing.T) {
	// Every character of a kind comes up, and no two long fakes are the same.
	seen, fakes := map[rune]bool{}, map[string]bool{}
	for range 200 {
		fake := FakeQuery("?k=" + strings.Repeat("aA0", 20))
		fakes[fake] = true
		for _, r := range fake[3:] {
			seen[r] = true
		}
	}
	if len(seen) != 26+26+10 || len(fakes) != 200 {
		t.Errorf("%d characters and %d different fakes, want 62 and 200", len(seen), len(fakes))
	}
	// An escape takes the two characters after the %, whatever they are.
	checkMask(t, "?a=%é9b&c=%&d=1", FakeQuery("?a=%é9b&c=%&d=1"), "------a-------0")
}

func TestFindFakesAfterDroppingRepeats(t *testing.T) {
	calls := 0
	fake := func(query string) string { calls++; return fmt.Sprintf("%s#%d", query, calls) }
	text := "https://x.com/a/status/1?s=20 https://x.com/a/status/1?s=21 https://x.com/a/status/2"
	got := Find(text, DefaultRules(), fake)
	if want := []string{"https://fxtwitter.com/a/status/1?s=20#1", "https://fxtwitter.com/a/status/2"}; !slices.Equal(got.Links, want) || !got.HidePreviews {
		t.Errorf("Find = %+v, want %q", got, want)
	}
	// In the text, every link gets its own draws.
	calls = 0
	fixed, _ := FixText(text, DefaultRules(), fake)
	if want := "https://fxtwitter.com/a/status/1?s=20#1 https://fxtwitter.com/a/status/1?s=21#2 https://fxtwitter.com/a/status/2"; fixed != want {
		t.Errorf("FixText = %q, want %q", fixed, want)
	}
}

// A link ends at any whitespace (spec section 3.1), so what the user wrote after it stays as it is.
func TestFixTextKeepsTheWordsAfterUnicodeSpaces(t *testing.T) {
	rules := []Rule{{Site: "x.com", Host: "fxtwitter.com"}}
	fake := func(string) string { return "?FAKE" }
	for text, want := range map[string]string{
		"https://x.com/a/status/1#f\u3000secret words":            "https://fxtwitter.com/a/status/1\u3000secret words",
		"https://x.com/a/status/1?s=20\u3000hello=world bye":      "https://fxtwitter.com/a/status/1?FAKE\u3000hello=world bye",
		"https://x.com/a/status/1?s=20\u00a0hello=world\u2028bye": "https://fxtwitter.com/a/status/1?FAKE\u00a0hello=world\u2028bye",
	} {
		if got, ok := FixText(text, rules, fake); !ok || got != want {
			t.Errorf("FixText(%q) = %q, want %q", text, got, want)
		}
	}
}
