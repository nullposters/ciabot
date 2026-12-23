package match

import (
	"reflect"
	"strings"
	"testing"
)

// found returns the matched substrings, which is easier to read in a table than offsets.
func found(m *Matcher, text string) []string {
	var out []string
	for _, f := range m.Find(text) {
		out = append(out, text[f.Start:f.End])
	}
	return out
}

func TestFind(t *testing.T) {
	bomb := Term{Text: "bomb"}
	tests := []struct {
		name  string
		terms []Term
		text  string
		want  []string
	}{
		{"no terms", nil, "bomb", nil},
		{"empty text", []Term{bomb}, "", nil},
		{"no match", []Term{bomb}, "nothing to see here", nil},
		{"whole word", []Term{bomb}, "a bomb here", []string{"bomb"}},
		{"case-insensitive text", []Term{bomb}, "A BoMb", []string{"BoMb"}},
		{"case-insensitive term", []Term{{Text: "BOMB"}}, "bomb", []string{"bomb"}},
		{"punctuation after", []Term{bomb}, "bomb!", []string{"bomb"}},
		{"punctuation around", []Term{bomb}, "(bomb), \"bomb\"... bomb's", []string{"bomb", "bomb", "bomb"}},
		{"start and end of text", []Term{bomb}, "bomb bomb", []string{"bomb", "bomb"}},
		{"newlines are boundaries", []Term{bomb}, "x\nbomb\ny", []string{"bomb"}},
		{"not inside a longer word", []Term{bomb}, "bombastic", nil},
		{"not at the end of a word", []Term{bomb}, "atombomb", nil},
		{"underscore joins words", []Term{bomb}, "bomb_squad", nil},
		{"digits join words", []Term{bomb}, "bomb2", nil},
		{"non-ASCII letters join words", []Term{bomb}, "bombé", nil},
		{"mode word is the default", []Term{{Text: "js", Mode: ModeWord}}, "nodejs js", []string{"js"}},
		{"substring inside a word", []Term{{Text: "js", Mode: ModeSubstring}}, "nodejs", []string{"js"}},
		{"substring every occurrence", []Term{{Text: "js", Mode: ModeSubstring}}, "JS, nodejs and .jsx", []string{"JS", "js", "js"}},
		{"phrase", []Term{{Text: "dirty bomb"}}, "a dirty bomb!", []string{"dirty bomb"}},
		{"phrase across any whitespace", []Term{{Text: "dirty bomb"}}, "dirty \n\t bomb", []string{"dirty \n\t bomb"}},
		{"phrase term whitespace collapsed", []Term{{Text: "  dirty   bomb "}}, "dirty bomb", []string{"dirty bomb"}},
		{"phrase needs both words", []Term{{Text: "dirty bomb"}}, "dirty bombs", nil},
		{"phrase is not two words apart", []Term{{Text: "dirty bomb"}}, "dirty old bomb", nil},
		{"longest term wins", []Term{{Text: "dirty"}, {Text: "dirty bomb"}}, "dirty bomb", []string{"dirty bomb"}},
		{"no overlaps", []Term{{Text: "aa", Mode: ModeSubstring}}, "aaaaa", []string{"aa", "aa"}},
		{"punctuation edge needs no boundary", []Term{{Text: ".net"}}, "asp.net and .NET", []string{".net", ".NET"}},
		{"word edge after punctuation edge", []Term{{Text: ".net"}}, ".network", nil},
		{"blank term never matches", []Term{{Text: "   "}}, "   ", nil},
		{"unicode case folding", []Term{{Text: "ÜBER"}}, "über alles", []string{"über"}},
		{"ignores inline code", []Term{bomb}, "`bomb` bomb", []string{"bomb"}},
		{"ignores double-backtick code", []Term{bomb}, "``a ` bomb`` bomb", []string{"bomb"}},
		{"ignores code blocks", []Term{bomb}, "```go\nbomb()\n``` bomb", []string{"bomb"}},
		{"unclosed backtick is text", []Term{bomb}, "`bomb", []string{"bomb"}},
		{"unclosed fence is text", []Term{bomb}, "```bomb", []string{"bomb"}},
		{"ignores URLs", []Term{bomb}, "https://example.com/bomb bomb", []string{"bomb"}},
		{"ignores URLs in angle brackets", []Term{bomb}, "<http://x.test/bomb> bomb", []string{"bomb"}},
		{"ignores URLs in substring mode", []Term{{Text: "js", Mode: ModeSubstring}}, "see https://x.test/app.js", nil},
		{"ignores user mentions", []Term{{Text: "123"}}, "<@123> <@!123> 123", []string{"123"}},
		{"ignores role and channel mentions", []Term{{Text: "42"}}, "<@&42> <#42>", nil},
		{"ignores mass mentions", []Term{{Text: "everyone"}}, "@everyone everyone", []string{"everyone"}},
		{"ignores custom emoji", []Term{bomb}, "<:bomb:123> <a:bomb:456> bomb", []string{"bomb"}},
		{"ignores slash command mentions", []Term{bomb}, "</bomb:123>", nil},
		{"ignores timestamps", []Term{{Text: "1700000000"}}, "<t:1700000000:R>", nil},
		{"unicode emoji are not masked", []Term{bomb}, "💣 bomb", []string{"bomb"}},
		{"word right after code", []Term{bomb}, "`x`bomb", []string{"bomb"}},
		{"phrase never spans code", []Term{{Text: "dirty bomb"}}, "dirty `x` bomb", nil},
		{"phrase never spans a mention", []Term{{Text: "dirty bomb"}}, "dirty <@1> bomb", nil},
		{"phrase never spans a URL", []Term{{Text: "dirty bomb"}}, "dirty https://x.test bomb", nil},
		{"phrase never spans emoji", []Term{{Text: "dirty bomb"}}, "dirty <:e:1> bomb", nil},
		{"term in masked syntax never matches", []Term{{Text: "`bomb`"}}, "`bomb`", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := found(New(tt.terms), tt.text)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Find(%q) = %q, want %q", tt.text, got, tt.want)
			}
		})
	}
}

func TestFindReportsTermIndexAndOffsets(t *testing.T) {
	m := New([]Term{{Text: ""}, {Text: "bomb"}, {Text: "js", Mode: ModeSubstring}})
	text := "ünïcode bomb nodejs"
	want := []Match{
		{Term: 1, Start: strings.Index(text, "bomb"), End: strings.Index(text, "bomb") + 4},
		{Term: 2, Start: strings.Index(text, "js"), End: strings.Index(text, "js") + 2},
	}
	if got := m.Find(text); !reflect.DeepEqual(got, want) {
		t.Errorf("Find = %+v, want %+v", got, want)
	}
}

func TestNilMatcherFindsNothing(t *testing.T) {
	var m *Matcher
	if got := m.Find("bomb"); got != nil {
		t.Errorf("nil Matcher Find = %v, want nil", got)
	}
}

func TestAnyAndTerms(t *testing.T) {
	m := New([]Term{{Text: ".net"}, {Text: "dotnet"}, {Text: "java"}})
	tests := []struct {
		text      string
		wantAny   bool
		wantTerms []int
	}{
		{"nothing", false, nil},
		{"dotnet then .net then dotnet", true, []int{1, 0}},
		{"`dotnet` in code only", false, nil},
	}
	for _, tt := range tests {
		t.Run(tt.text, func(t *testing.T) {
			if got := m.Any(tt.text); got != tt.wantAny {
				t.Errorf("Any = %v, want %v", got, tt.wantAny)
			}
			if got := m.Terms(tt.text); !reflect.DeepEqual(got, tt.wantTerms) {
				t.Errorf("Terms = %v, want %v", got, tt.wantTerms)
			}
		})
	}
}

func TestMask(t *testing.T) {
	sp := func(n int) string { return strings.Repeat("\x00", n) }
	tests := []struct {
		name, text, want string
	}{
		{"plain text untouched", "hello world", "hello world"},
		{"inline code", "a `b` c", "a " + sp(3) + " c"},
		{"code block", "a ```\nb\n``` c", "a " + sp(9) + " c"},
		{"url", "go https://x.test/a now", "go " + sp(16) + " now"},
		{"mention and emoji", "<@1> <:e:2>", sp(4) + " " + sp(6)},
		{"multi-byte runes keep byte length", "`ü` ü", sp(4) + " ü"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Mask(tt.text)
			if got != tt.want {
				t.Errorf("Mask(%q) = %q, want %q", tt.text, got, tt.want)
			}
			if len(got) != len(tt.text) {
				t.Errorf("len changed: %d -> %d", len(tt.text), len(got))
			}
		})
	}
}

func TestHasURL(t *testing.T) {
	tests := []struct {
		text string
		want bool
	}{
		{"no link here", false},
		{"see https://example.com", true},
		{"HTTP://EXAMPLE.COM", true},
		{"in code `https://x.test/app.js`", true},
		{"app.js without scheme", false},
	}
	for _, tt := range tests {
		if got := HasURL(tt.text); got != tt.want {
			t.Errorf("HasURL(%q) = %v, want %v", tt.text, got, tt.want)
		}
	}
}

func TestParseMode(t *testing.T) {
	tests := []struct {
		in      string
		want    Mode
		wantErr bool
	}{
		{"", ModeWord, false},
		{"word", ModeWord, false},
		{" Substring ", ModeSubstring, false},
		{"regex", "", true},
	}
	for _, tt := range tests {
		got, err := ParseMode(tt.in)
		if got != tt.want || (err != nil) != tt.wantErr {
			t.Errorf("ParseMode(%q) = %q, %v; want %q, err=%v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

// Spec section 3.1 lists more whitespace than RE2's \s knows, and section 3.5 ends a URL at any of it.
func TestURLEndsAtUnicodeSpace(t *testing.T) {
	for _, r := range "\t\n\v\f\r \u0085\u00a0\u1680\u2000\u2003\u200a\u2028\u2029\u202f\u205f\u3000" {
		text := "https://x.test/a" + string(r) + "bomb"
		if got := URLs(text); len(got) != 1 || text[got[0][0]:got[0][1]] != "https://x.test/a" {
			t.Errorf("%U: URLs = %v", r, got)
		}
		if !New([]Term{{Text: "bomb"}}).Any(text) {
			t.Errorf("%U: the word after it isn't matched", r)
		}
	}
	for _, r := range "\u200b\u00e9\u3042" { // not whitespace
		text := "https://x.test/a" + string(r) + "bomb"
		if got := URLs(text); len(got) != 1 || got[0][1] != len(text) {
			t.Errorf("%U: URLs = %v, want all of it", r, got)
		}
	}
}

func TestMassMentionNeedsABoundary(t *testing.T) {
	for text, want := range map[string]bool{
		"@everyone":        true,
		"@here!":           true,
		"@here\u3000x":     true,
		"@everyone@here":   true,
		"@hereby":          false,
		"@everyone\u00e9":  false,
		"@everyone\u0301":  false, // a combining mark
		"@here_":           false,
		"@everyone\u0663x": false, // an Arabic digit
	} {
		term := "everyone"
		if strings.HasPrefix(text, "@here") {
			term = "here"
		}
		if masked := !New([]Term{{Text: term, Mode: ModeSubstring}}).Any(text); masked != want {
			t.Errorf("%q: masked = %v, want %v", text, masked, want)
		}
	}
}
