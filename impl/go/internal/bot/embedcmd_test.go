package bot

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

func TestAddEmbedFix(t *testing.T) {
	defaults := store.DefaultSettings()
	tests := []struct {
		name      string
		site      string
		host      string
		keepQuery bool
		upload    *bool
		wantFixes []store.EmbedFix // nil: unchanged
		wantMsg   string
		wantErr   string
	}{
		{
			name: "new site, from a pasted link", site: "https://www.youtube.com/watch?v=x", host: "yt.example", keepQuery: true,
			wantFixes: append(slices.Clone(defaults.EmbedFixes), store.EmbedFix{Site: "youtube.com", Host: "yt.example", KeepQuery: true}),
			wantMsg:   "Added the embed fix `youtube.com` → `yt.example` (keeps the query). 7 embed-fix sites",
		},
		{
			name: "new site with uploads", site: "tumblr.com", host: "tpmblr.com", upload: ptr(true),
			wantFixes: append(slices.Clone(defaults.EmbedFixes), store.EmbedFix{Site: "tumblr.com", Host: "tpmblr.com", Upload: true}),
			wantMsg:   "Added the embed fix `tumblr.com` → `tpmblr.com` (drops the query, uploads videos).",
		},
		{
			name: "replace the host, upload kept", site: "Instagram.com", host: "ddinstagram.com",
			wantMsg: "Embed fix for `instagram.com`: `kkinstagram.com` → `ddinstagram.com`.",
		},
		{
			name: "replace the query only", site: "instagram.com", host: "kkinstagram.com", keepQuery: true,
			wantMsg: "Embed fix for `instagram.com`: `kkinstagram.com` (drops the query, uploads videos) → `kkinstagram.com` (keeps the query, uploads videos).",
		},
		{
			name: "uploads off", site: "instagram.com", host: "kkinstagram.com", upload: ptr(false),
			wantFixes: append([]store.EmbedFix{{Site: "instagram.com", Host: "kkinstagram.com"}}, defaults.EmbedFixes[1:]...),
			wantMsg:   "Embed fix for `instagram.com`: `kkinstagram.com` (drops the query, uploads videos) → `kkinstagram.com` (drops the query).",
		},
		{
			name: "uploads on, same as before", site: "instagram.com", host: "kkinstagram.com", upload: ptr(true),
			wantMsg: "Embed fix for `instagram.com`: no change.",
		},
		{
			name: "same rule again", site: "instagram.com", host: "kkinstagram.com",
			wantMsg: "Embed fix for `instagram.com`: no change.",
		},
		{name: "bad site", site: "localhost", host: "x.example", wantErr: `"localhost" isn't a domain like instagram.com.`},
		{name: "empty host", site: "instagram.com", host: " ", wantErr: "The site or host can't be empty."},
		{name: "host under the site", site: "instagram.com", host: "dd.instagram.com", wantErr: "part of instagram.com itself"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, msg, err := runChange(t, defaults, addEmbedFix(tt.site, tt.host, tt.keepQuery, tt.upload))
			if tt.wantErr != "" {
				wantUserError(t, err, tt.wantErr)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(msg, tt.wantMsg) {
				t.Errorf("msg = %q, want it to start with %q", msg, tt.wantMsg)
			}
			if tt.wantFixes != nil && !slices.Equal(got.EmbedFixes, tt.wantFixes) {
				t.Errorf("fixes = %+v, want %+v", got.EmbedFixes, tt.wantFixes)
			}
			if len(got.EmbedFixes) < len(defaults.EmbedFixes) {
				t.Errorf("rules lost: %+v", got.EmbedFixes)
			}
			if err := got.Validate(); err != nil {
				t.Errorf("result doesn't validate: %v", err)
			}
		})
	}
}

func TestAddEmbedFixReplacesInPlace(t *testing.T) {
	got, _, err := runChange(t, store.DefaultSettings(), addEmbedFix("x.com", "vxtwitter.com", false, nil))
	if err != nil {
		t.Fatal(err)
	}
	if got.EmbedFixes[2] != (store.EmbedFix{Site: "x.com", Host: "vxtwitter.com"}) || len(got.EmbedFixes) != 6 {
		t.Errorf("fixes = %+v, want x.com replaced in place", got.EmbedFixes)
	}
}

func TestAddEmbedFixNotesWhenOff(t *testing.T) {
	s := store.DefaultSettings()
	s.EmbedsEnabled = false
	_, msg, err := runChange(t, s, addEmbedFix("youtube.com", "yt.example", false, nil))
	if err != nil || !strings.Contains(msg, "embed fixes are switched off") {
		t.Errorf("msg = %q, %v; want a note that embed fixes are off", msg, err)
	}
}

func TestAddEmbedFixLimit(t *testing.T) {
	s := store.DefaultSettings()
	s.EmbedFixes = nil
	for i := range 20 {
		s.EmbedFixes = append(s.EmbedFixes, store.EmbedFix{Site: fmt.Sprintf("s%d.test", i), Host: "fix.example"})
	}
	// The change itself goes through; the store's validation refuses it (applyChange).
	got, _, err := runChange(t, s, addEmbedFix("one-more.test", "fix.example", false, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := got.Validate(); err == nil || !strings.Contains(err.Error(), "at most 20 embed-fix sites") {
		t.Errorf("Validate() = %v, want the 20-site limit", err)
	}
}

func TestRemoveEmbedFix(t *testing.T) {
	got, msg, err := runChange(t, store.DefaultSettings(), removeEmbedFix("https://www.instagram.com/p/x"))
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(got.EmbedFixes, func(f store.EmbedFix) bool { return f.Site == "instagram.com" }) || len(got.EmbedFixes) != 5 {
		t.Errorf("fixes = %+v, want instagram.com removed", got.EmbedFixes)
	}
	if msg != "Links to `instagram.com` aren't fixed anymore. 5 embed-fix sites" {
		t.Errorf("msg = %q", msg)
	}

	_, _, err = runChange(t, got, removeEmbedFix("instagram.com"))
	wantUserError(t, err, "`instagram.com` has no embed fix.")
	_, _, err = runChange(t, got, removeEmbedFix("not a domain"))
	wantUserError(t, err, "isn't a domain")
}

func TestRemoveLastEmbedFixLeavesEmptyList(t *testing.T) {
	s := store.DefaultSettings()
	s.EmbedFixes = s.EmbedFixes[:1]
	got, _, err := runChange(t, s, removeEmbedFix("instagram.com"))
	if err != nil || len(got.EmbedFixes) != 0 {
		t.Errorf("fixes = %+v, %v; want none", got.EmbedFixes, err)
	}
}

func TestSetEmbeds(t *testing.T) {
	got, msg, err := runChange(t, store.DefaultSettings(), setChange(setOptions{Embeds: ptrTo(false)}))
	if err != nil || got.EmbedsEnabled || msg != "Saved.\nEmbed fixes: on → off" {
		t.Errorf("got %v, %q, %v", got.EmbedsEnabled, msg, err)
	}
	if !reflect.DeepEqual(got.EmbedFixes, store.DefaultSettings().EmbedFixes) {
		t.Error("switching embed fixes off changed the rules")
	}
}

func TestEmbedFixesList(t *testing.T) {
	s := store.DefaultSettings()
	s.EmbedFixes = []store.EmbedFix{{Site: "instagram.com", Host: "kkinstagram.com", Upload: true}, {Site: "youtube.com", Host: "yt.example", KeepQuery: true}}
	want := "**2 embed-fix sites:**\n- `instagram.com` → `kkinstagram.com` (drops the query, uploads videos)\n- `youtube.com` → `yt.example` (keeps the query)"
	if got := embedFixesList(s).Content; got != want {
		t.Errorf("list =\n%s\nwant\n%s", got, want)
	}

	s.EmbedsEnabled = false
	if got := embedFixesList(s).Content; !strings.HasPrefix(got, "**2 embed-fix sites (switched off):**") {
		t.Errorf("list = %q, want it to say embed fixes are off", got)
	}

	s.EmbedFixes = nil
	if got := embedFixesList(s).Content; got != "No embed fixes. Add one with `/cia-admin embeds add`." {
		t.Errorf("empty list = %q", got)
	}
}

func TestEmbedSiteChoices(t *testing.T) {
	fixes := store.DefaultSettings().EmbedFixes
	names := func(cs []discord.AutocompleteChoice) []string {
		var out []string
		for _, c := range cs {
			out = append(out, c.(discord.AutocompleteChoiceString).Value)
		}
		return out
	}
	if got := names(embedSiteChoices(fixes, " TWIT")); !slices.Equal(got, []string{"twitter.com"}) {
		t.Errorf("choices = %v", got)
	}
	if got := embedSiteChoices(fixes, ""); len(got) != 6 {
		t.Errorf("choices for nothing typed = %d, want all 6", len(got))
	}
	if got := embedSiteChoices(nil, "x"); got == nil || len(got) != 0 {
		t.Errorf("choices with no rules = %#v, want an empty, non-nil list", got)
	}
}
