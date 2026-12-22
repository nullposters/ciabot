package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// runTallyChange applies change to a copy of tally and returns the copy, the reply and the error.
func runTallyChange(tally store.Tally, change tallyChange) (store.Tally, string, error) {
	tally.Words = slices.Clone(tally.Words)
	msg, err := change(&tally)
	return tally, msg, err
}

func TestTallyCommandCreate(t *testing.T) {
	c := tallyCommandCreate()
	if c.Name != "tally" || !slices.Equal(c.Contexts, guildOnly) {
		t.Errorf("Name = %q, Contexts = %v", c.Name, c.Contexts)
	}
	perms := c.DefaultMemberPermissions.Value
	if perms == nil || *perms != discord.PermissionManageMessages {
		t.Errorf("DefaultMemberPermissions = %v, want Manage Messages", perms)
	}

	var subs []string
	for _, opt := range c.Options {
		sub := opt.(discord.ApplicationCommandOptionSubCommand)
		subs = append(subs, sub.Name)
		for _, o := range sub.Options {
			if s, ok := o.(discord.ApplicationCommandOptionString); ok && s.Name == "tally" {
				if !s.Autocomplete || !s.Required {
					t.Errorf("/tally %s: tally option must be required and autocompleted", sub.Name)
				}
				if !slices.Contains(tallySubcommands, sub.Name) {
					t.Errorf("/tally %s has a tally option but no autocomplete route", sub.Name)
				}
			}
		}
	}
	want := []string{"create", "delete", "reset", "list", "words-add", "words-remove", "reaction", "header", "cooldown", "skip-urls"}
	if !slices.Equal(subs, want) {
		t.Errorf("subcommands = %v, want %v", subs, want)
	}
}

func TestLeaderboardCommandIsForEveryone(t *testing.T) {
	c := leaderboardCommand(nil, nil).create
	if c.Name != "leaderboard" || !slices.Equal(c.Contexts, guildOnly) {
		t.Errorf("Name = %q, Contexts = %v", c.Name, c.Contexts)
	}
	if !c.DefaultMemberPermissions.IsZero() {
		t.Errorf("DefaultMemberPermissions = %v, want unset", c.DefaultMemberPermissions)
	}
	if len(c.Options) != 1 {
		t.Fatalf("options = %v, want just tally", c.Options)
	}
	if o, ok := c.Options[0].(discord.ApplicationCommandOptionString); !ok || o.Name != "tally" || !o.Autocomplete || !o.Required {
		t.Errorf("option = %+v, want a required, autocompleted tally", c.Options[0])
	}
}

func TestRouterHandlesTallyCommands(t *testing.T) {
	r := router(nil, slog.New(slog.DiscardHandler))
	slash := int(discord.ApplicationCommandTypeSlash)
	for _, p := range []string{
		"/tally/create", "/tally/delete", "/tally/reset", "/tally/list", "/tally/words-add", "/tally/words-remove",
		"/tally/reaction", "/tally/header", "/tally/cooldown", "/tally/skip-urls", "/leaderboard",
	} {
		if !r.Match(p, discord.InteractionTypeApplicationCommand, slash) {
			t.Errorf("router has no command handler for %s", p)
		}
	}
	for _, sub := range tallySubcommands {
		if !r.Match("/tally/"+sub, discord.InteractionTypeAutocomplete, 0) {
			t.Errorf("router has no autocomplete handler for /tally/%s", sub)
		}
	}
	if !r.Match("/leaderboard", discord.InteractionTypeAutocomplete, 0) {
		t.Error("router has no autocomplete handler for /leaderboard")
	}
	if r.Match("/tally/nope", discord.InteractionTypeApplicationCommand, slash) {
		t.Error("router matched an unknown subcommand")
	}
}

func TestCreateTally(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	const guild = snowflake.ID(42)

	t.Run("creates with normalized name and words", func(t *testing.T) {
		msg, err := createTally(ctx, st, guild, " DotNet ", " .net ,  dot   net,,", " <:dotnet:77> ", "")
		if err != nil {
			t.Fatal(err)
		}
		want := "Created tally **dotnet**: messages with **.net**, **dot net** get <:dotnet:77>. `/leaderboard tally:dotnet` shows the counts."
		if msg != want {
			t.Errorf("msg = %q\nwant  %q", msg, want)
		}
		got, err := st.Tally(ctx, guild, "dotnet")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, store.Tally{Name: "dotnet", Words: []store.Word{{Text: ".net"}, {Text: "dot net"}}, Reaction: "<:dotnet:77>"}) {
			t.Errorf("stored %+v", got)
		}
	})
	t.Run("substring mode", func(t *testing.T) {
		if _, err := createTally(ctx, st, guild, "py", "py", bad, "substring"); err != nil {
			t.Fatal(err)
		}
		got, _ := st.Tally(ctx, guild, "py")
		if !reflect.DeepEqual(got.Words, []store.Word{{Text: "py", Mode: store.MatchSubstring}}) {
			t.Errorf("words = %v", got.Words)
		}
	})
	t.Run("rejects", func(t *testing.T) {
		for name, args := range map[string]struct{ name, words, reaction, match, want string }{
			"existing name":   {"dotnet", "x", bad, "", "There's already a tally called **dotnet**."},
			"bad name":        {"no spaces", "x", bad, "", "Not saved: tally name \"no spaces\" must be"},
			"no words":        {"new", " , ", bad, "", "Give at least one word"},
			"duplicate words": {"new", "a, A", bad, "", "Not saved: word \"A\" is listed twice."},
			"bad reaction":    {"new", "a", "bad", "", "doesn't look like an emoji"},
			"bad match":       {"new", "a", bad, "regex", "Unknown match mode"},
		} {
			t.Run(name, func(t *testing.T) {
				_, err := createTally(ctx, st, guild, args.name, args.words, args.reaction, args.match)
				wantUserError(t, err, args.want)
			})
		}
		if _, err := st.Tally(ctx, guild, "new"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("a rejected tally was stored: %v", err)
		}
	})
	t.Run("tally limit", func(t *testing.T) {
		const full = snowflake.ID(43)
		for i := range store.MaxTallies {
			if _, err := createTally(ctx, st, full, fmt.Sprintf("t%d", i), "x", bad, ""); err != nil {
				t.Fatal(err)
			}
		}
		_, err := createTally(ctx, st, full, "one-more", "x", bad, "")
		wantUserError(t, err, "already has 25 tallies")
	})
}

func TestApplyTallyChange(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	const guild = snowflake.ID(42)
	if _, err := createTally(ctx, st, guild, "js", "js", bad, "substring"); err != nil {
		t.Fatal(err)
	}

	t.Run("saves", func(t *testing.T) {
		if _, err := applyTallyChange(ctx, st, guild, "js", setTallyHeader("  Biggest JS enjoyers ")); err != nil {
			t.Fatal(err)
		}
		got, _ := st.Tally(ctx, guild, "js")
		if got.Header != "Biggest JS enjoyers" {
			t.Errorf("header = %q", got.Header)
		}
	})
	t.Run("unknown tally", func(t *testing.T) {
		_, err := applyTallyChange(ctx, st, guild, "nope", setTallyHeader("x"))
		wantUserError(t, err, "There's no tally called **nope**.")
	})
	t.Run("validation failure saves nothing", func(t *testing.T) {
		var words []string // 50 more words: 51 in all
		for i := range store.MaxTallyWords {
			words = append(words, fmt.Sprintf("w%d", i))
		}
		_, err := applyTallyChange(ctx, st, guild, "js", addTallyWords(strings.Join(words, ","), ""))
		wantUserError(t, err, "Not saved: at most 50 words, got 51.")
		got, _ := st.Tally(ctx, guild, "js")
		if len(got.Words) != 1 {
			t.Errorf("words = %v, want unchanged", got.Words)
		}
	})
	t.Run("change error saves nothing", func(t *testing.T) {
		_, err := applyTallyChange(ctx, st, guild, "js", setTallyCooldown("soon"))
		wantUserError(t, err, "as a cooldown")
	})
}

func TestTallyWordChanges(t *testing.T) {
	base := store.Tally{Name: "dotnet", Words: []store.Word{{Text: ".net"}, {Text: "dotnet"}}, Reaction: "<:d:1>"}

	t.Run("add", func(t *testing.T) {
		got, msg, err := runTallyChange(base, addTallyWords("c#, f  sharp", "substring"))
		if err != nil {
			t.Fatal(err)
		}
		want := []store.Word{{Text: ".net"}, {Text: "dotnet"}, {Text: "c#", Mode: store.MatchSubstring}, {Text: "f sharp", Mode: store.MatchSubstring}}
		if !reflect.DeepEqual(got.Words, want) {
			t.Errorf("words = %v", got.Words)
		}
		if msg != "Added **c\\#** (substring), **f sharp** (substring) to **dotnet**. It has 4 words." {
			t.Errorf("msg = %q", msg)
		}
	})
	t.Run("add refuses a listed word", func(t *testing.T) {
		_, _, err := runTallyChange(base, addTallyWords("new, DOTNET", ""))
		wantUserError(t, err, "**dotnet** is already a word of **dotnet**.")
	})
	t.Run("remove", func(t *testing.T) {
		got, msg, err := runTallyChange(base, removeTallyWords(" .NET "))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Words, []store.Word{{Text: "dotnet"}}) {
			t.Errorf("words = %v", got.Words)
		}
		if msg != "Removed **.net** from **dotnet**. It has 1 word." {
			t.Errorf("msg = %q", msg)
		}
	})
	t.Run("remove refuses an unknown word", func(t *testing.T) {
		_, _, err := runTallyChange(base, removeTallyWords("dotnet, java"))
		wantUserError(t, err, "**java** isn't a word of **dotnet**.")
	})
	t.Run("remove refuses to empty the tally", func(t *testing.T) {
		_, _, err := runTallyChange(base, removeTallyWords("dotnet, .net"))
		wantUserError(t, err, "would leave **dotnet** with no words")
	})
}

func TestTallySettingChanges(t *testing.T) {
	base := jsTally()
	tests := []struct {
		name    string
		change  tallyChange
		check   func(store.Tally) bool
		wantMsg string
	}{
		{"reaction", setTallyReaction(" <:dotnet:77> "), func(t store.Tally) bool { return t.Reaction == "<:dotnet:77>" },
			"**js** now reacts with <:dotnet:77>."},
		{"header", setTallyHeader("Top JS fans"), func(t store.Tally) bool { return t.Header == "Top JS fans" },
			"The leaderboard of **js** now starts with: Top JS fans"},
		{"clear header", setTallyHeader("  "), func(t store.Tally) bool { return t.Header == "" },
			"Cleared the leaderboard header of **js**."},
		{"cooldown", setTallyCooldown("1h30m"), func(t store.Tally) bool { return t.Cooldown == 90*time.Minute },
			"**js** now counts a user's message only if their last counted one was at least 1h 30m ago."},
		{"cooldown off", setTallyCooldown("OFF"), func(t store.Tally) bool { return t.Cooldown == 0 },
			"**js** has no cooldown: every matching message counts."},
		{"stop skipping URLs", setTallySkipURLs(false), func(t store.Tally) bool { return !t.SkipURLs },
			"Messages with a link count for **js** too."},
		{"skip URLs", setTallySkipURLs(true), func(t store.Tally) bool { return t.SkipURLs },
			"Messages with a link no longer count for **js**."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := base
			if tt.name == "cooldown off" {
				b.Cooldown = time.Hour
			}
			got, msg, err := runTallyChange(b, tt.change)
			if err != nil || msg != tt.wantMsg || !tt.check(got) {
				t.Errorf("got %+v, %q, %v; want msg %q", got, msg, err, tt.wantMsg)
			}
		})
	}
	t.Run("bad reaction", func(t *testing.T) {
		_, _, err := runTallyChange(base, setTallyReaction("lol"))
		wantUserError(t, err, "doesn't look like an emoji")
	})
	t.Run("cooldown too long", func(t *testing.T) {
		_, _, err := runTallyChange(base, setTallyCooldown("8d"))
		wantUserError(t, err, "A cooldown can be at most 1w.")
	})
}

func TestTalliesList(t *testing.T) {
	if got := talliesList(nil).Content; got != "No tallies yet. Create one with `/tally create`." {
		t.Errorf("empty = %q", got)
	}
	d := dotnetTally()
	d.Cooldown = 5 * time.Minute
	m := talliesList([]store.Tally{d, jsTally()})
	want := "**2 tallies:**\n" +
		"- **dotnet** <:dotnet:77>: **.net**, **dotnet** · cooldown 5m\n" +
		"- **js** " + bad + ": **js** (substring) · skips messages with links"
	if m.Content != want {
		t.Errorf("list =\n%s\nwant\n%s", m.Content, want)
	}
	if m.Flags != discord.MessageFlagEphemeral {
		t.Error("list is not ephemeral")
	}
}

func TestLeaderboardMessage(t *testing.T) {
	entries := []store.LeaderboardEntry{{UserID: 11, Count: 9}, {UserID: 22, Count: 3}}

	m := leaderboardMessage(jsTally(), entries)
	if want := "**Biggest JS enjoyers**\n1. <@11> · 9\n2. <@22> · 3"; m.Content != want {
		t.Errorf("content =\n%s\nwant\n%s", m.Content, want)
	}
	if m.Flags.Has(discord.MessageFlagEphemeral) {
		t.Error("leaderboard is ephemeral, want it visible to the channel")
	}
	// Discord needs "parse": [] (not null) to ping nobody.
	if raw, err := json.Marshal(m.AllowedMentions); err != nil || !strings.Contains(string(raw), `"parse":[]`) || strings.Contains(string(raw), `"users":[1`) {
		t.Errorf("AllowedMentions = %s, %v; want an empty parse list", raw, err)
	}

	plain := store.Tally{Name: "dot_net"}
	if got := leaderboardMessage(plain, nil).Content; got != "**dot\\_net leaderboard**\nNobody yet." {
		t.Errorf("no header, no entries = %q", got)
	}
}

func TestLeaderboard(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	const guild = snowflake.ID(42)
	if _, err := st.EnsureGuild(ctx, guild); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1000, 0)
	for i := range leaderboardSize + 2 {
		user := snowflake.ID(100 + i)
		for range i + 1 {
			if _, _, err := st.Increment(ctx, guild, "js", user, at, 0); err != nil {
				t.Fatal(err)
			}
		}
	}

	m, err := leaderboard(ctx, st, guild, "js", nil)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(m.Content, "\n")
	if len(lines) != 1+leaderboardSize || lines[0] != "**Biggest JS enjoyers**" || lines[1] != "1. <@111> · 12" || lines[10] != "10. <@102> · 3" {
		t.Errorf("leaderboard =\n%s", m.Content)
	}

	_, err = leaderboard(ctx, st, guild, "nope", nil)
	wantUserError(t, err, "There's no tally called **nope**.")
}

func TestTallyChoices(t *testing.T) {
	var tallies []store.Tally
	for i := range 30 {
		tallies = append(tallies, store.Tally{Name: fmt.Sprintf("t%02d", i)})
	}
	tallies = append(tallies, store.Tally{Name: "js"})

	names := func(cs []discord.AutocompleteChoice) []string {
		out := []string{}
		for _, c := range cs {
			s := c.(discord.AutocompleteChoiceString)
			if s.Name != s.Value {
				t.Errorf("choice %+v: name and value differ", s)
			}
			out = append(out, s.Value)
		}
		return out
	}
	if got := names(tallyChoices(tallies, " J")); !slices.Equal(got, []string{"js"}) {
		t.Errorf("choices for J = %v", got)
	}
	if got := tallyChoices(tallies, ""); len(got) != maxAutocompleteChoices {
		t.Errorf("got %d choices, want at most %d", len(got), maxAutocompleteChoices)
	}
	if got := names(tallyChoices(tallies, "zzz")); len(got) != 0 {
		t.Errorf("choices for zzz = %v", got)
	}
}

func TestReplyPingsNobody(t *testing.T) {
	raw, err := json.Marshal(reply("<@1> @everyone").AllowedMentions)
	if err != nil || !strings.Contains(string(raw), `"parse":[]`) {
		t.Errorf("AllowedMentions = %s, %v; want an empty parse list", raw, err)
	}
}

func TestLongWordListsStayUnderTheMessageLimit(t *testing.T) {
	base := store.Tally{Name: "long", Words: []store.Word{{Text: "seed"}}, Reaction: bad}
	var words []string
	for i := range store.MaxTallyWords - 1 {
		words = append(words, fmt.Sprintf("a_b-c_d-e_f-g_h-i%02d", i)) // escaping doubles most of these
	}
	got, msg, err := runTallyChange(base, addTallyWords(strings.Join(words, ","), "substring"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Words) != store.MaxTallyWords {
		t.Errorf("words = %d, want %d", len(got.Words), store.MaxTallyWords)
	}
	if n := len([]rune(msg)); n > maxReplyLen || !strings.Contains(msg, "and 39 more") {
		t.Errorf("reply is %d characters, want at most %d and a summary:\n%s", n, maxReplyLen, msg)
	}
	_, msg, err = runTallyChange(got, removeTallyWords(strings.Join(words, ",")))
	if err != nil || len([]rune(msg)) > maxReplyLen || !strings.Contains(msg, "and 39 more") {
		t.Errorf("remove reply = %q, %v", msg, err)
	}
}
