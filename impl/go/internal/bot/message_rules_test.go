package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

func TestChangeExclusion(t *testing.T) {
	const user, role snowflake.ID = 7, 8
	s := store.DefaultSettings()
	step := func(target store.Exclusion, add bool, features, want string, refused bool) {
		t.Helper()
		msg, err := changeExclusion(target, add, features)(&s)
		if refused {
			wantUserError(t, err, want)
			return
		}
		if err != nil || !strings.Contains(msg, want) {
			t.Fatalf("got %q, %v; want %q", msg, err, want)
		}
	}
	person, group := store.Exclusion{User: user}, store.Exclusion{Role: role}

	step(person, false, "tallies", "isn't left out of tallies", true)
	step(person, true, "reactions", "<@7> is now left out of: reactions.", false)
	step(person, true, "redaction", "left out of: redaction, reactions.", false)
	step(person, true, "redaction", "already left out of redaction", true)
	step(person, false, "tallies", "isn't left out of tallies", true)
	step(group, true, "", "<@&8> is now left out of: everything.", false)
	step(group, true, "tallies", "already left out of tallies", true)
	step(person, false, "", "no longer left out of anything", false)
	step(person, true, "everyhting", "Unknown feature", true)
	if len(s.Exclusions) != 1 || s.Exclusions[0].Role != role || len(s.Exclusions[0].Features) != len(store.Features()) {
		t.Errorf("exclusions = %+v", s.Exclusions)
	}
	if _, err := exclusionFor(discord.Role{ID: testGuild}, testGuild); err == nil {
		t.Error("@everyone was accepted")
	}
}

// Discord sends a picked server member as a member and a user; the library prefers the member.
func TestExclusionForPickedMember(t *testing.T) {
	var d discord.SlashCommandInteractionData
	if err := json.Unmarshal([]byte(`{"id":"1","name":"cia-admin","type":1,
		"options":[{"name":"exclude","type":2,"options":[{"name":"add","type":1,"options":[{"name":"who","type":9,"value":"7"}]}]}],
		"resolved":{"users":{"7":{"id":"7","username":"someone"}},"members":{"7":{"roles":[],"joined_at":"2026-01-01T00:00:00Z"}}}}`), &d); err != nil {
		t.Fatal(err)
	}
	who, _ := d.OptMentionable("who")
	e, err := exclusionFor(who, testGuild)
	if err != nil || e.User != 7 || e.Role != 0 {
		t.Errorf("%T became %+v, %v", who, e, err)
	}
}

func TestLeaderboardLeavesOutExcluded(t *testing.T) {
	st, ctx := openTestStore(t), t.Context()
	if err := st.CreateTally(ctx, testGuild, store.Tally{Name: "cats", Words: []store.Word{{Text: "cat"}}, Reaction: "🐱"}); err != nil {
		t.Fatal(err)
	}
	var counts []store.TallyCount
	for id := 1; id <= 40; id++ {
		counts = append(counts, store.TallyCount{UserID: snowflake.ID(id), Count: 100 - id, Last: time.Unix(1, 0)})
	}
	if _, err := st.ImportData(ctx, testGuild, store.DataImport{Counts: map[string][]store.TallyCount{"cats": counts}}); err != nil {
		t.Fatal(err)
	}
	exclude := func(e ...store.Exclusion) {
		t.Helper()
		if _, err := applyChange(ctx, st, testGuild, func(s *store.Settings) (string, error) { s.Exclusions = e; return "", nil }); err != nil {
			t.Fatal(err)
		}
	}
	lookups := 0
	excludedRole := func(context.Context, snowflake.ID) ([]snowflake.ID, error) { lookups++; return []snowflake.ID{99}, nil }

	exclude(store.Exclusion{User: 1, Features: []store.Feature{store.FeatureTallies}},
		store.Exclusion{User: 2, Features: []store.Feature{store.FeatureEmbeds}})
	m, err := leaderboard(ctx, st, slog.New(slog.DiscardHandler), testGuild, "cats", nil)
	if err != nil || strings.Contains(m.Content, "<@1>") || !strings.Contains(m.Content, "1. <@2>") || !strings.Contains(m.Content, "10. <@11>") {
		t.Errorf("user exclusion: %v\n%s", err, m.Content)
	}

	exclude(store.Exclusion{Role: 99, Features: []store.Feature{store.FeatureTallies}})
	if _, err := leaderboard(ctx, st, slog.New(slog.DiscardHandler), testGuild, "cats", excludedRole); err != nil || lookups != leaderboardSize+extraLookups {
		t.Errorf("%d lookups, %v; want at most %d", lookups, err, leaderboardSize+extraLookups)
	}
	m, err = leaderboard(ctx, st, slog.New(slog.DiscardHandler), testGuild, "cats", func(_ context.Context, id snowflake.ID) ([]snowflake.ID, error) {
		if id == 3 {
			return []snowflake.ID{99}, nil
		}
		return nil, nil
	})
	if err != nil || strings.Contains(m.Content, "<@3>") || !strings.Contains(m.Content, "10. <@11>") {
		t.Errorf("role exclusion: %v\n%s", err, m.Content)
	}
}

// Someone whose roles can't be looked up stays on the leaderboard, which is logged once, and all the
// lookups together get one budget.
func TestLeaderboardKeepsPeopleItCantLookUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, ctx := openTestStore(t), t.Context()
		if _, err := st.EnsureGuild(ctx, testGuild); err != nil {
			t.Fatal(err)
		}
		var counts []store.TallyCount
		for id := 1; id <= 6; id++ {
			counts = append(counts, store.TallyCount{UserID: snowflake.ID(id), Count: 100 - id, Last: time.Unix(1, 0)})
		}
		if _, err := st.ImportData(ctx, testGuild, store.DataImport{Counts: map[string][]store.TallyCount{"js": counts}}); err != nil {
			t.Fatal(err)
		}
		if _, err := applyChange(ctx, st, testGuild, func(s *store.Settings) (string, error) {
			s.Exclusions = []store.Exclusion{{Role: 99, Features: []store.Feature{store.FeatureTallies}}}
			return "", nil
		}); err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		start := time.Now()
		m, err := leaderboard(ctx, st, slog.New(slog.NewTextHandler(&logs, nil)), testGuild, "js", func(ctx context.Context, id snowflake.ID) ([]snowflake.ID, error) {
			switch id {
			case 1:
				return []snowflake.ID{99}, nil
			case 2:
				return nil, errors.New("rate limited")
			case 3:
				return nil, nil
			}
			<-ctx.Done() // the rest hang
			return nil, ctx.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
		if want := "Biggest JS enjoyers\n1. <@2> · 98\n2. <@3> · 97\n3. <@4> · 96\n4. <@5> · 95\n5. <@6> · 94"; m.Content != want {
			t.Errorf("leaderboard =\n%s\nwant\n%s", m.Content, want)
		}
		if got := time.Since(start); got != lookupTime {
			t.Errorf("the lookups took %v, want %v in all", got, lookupTime)
		}
		if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "people=4") || !strings.Contains(got, "rate limited") {
			t.Errorf("logs = %s", got)
		}
	})
}

// Every matching tally reacts, spelled or not; a person's spelled reaction then stays off.
func TestSpelledTalliesAllReact(t *testing.T) {
	th := newTallyHarness(
		store.Tally{Name: "a", Words: []store.Word{{Text: "js"}}, Reaction: "🇧🇦🇩"},
		store.Tally{Name: "b", Words: []store.Word{{Text: "js"}}, Reaction: "🇳🇴"},
	)
	s := store.DefaultSettings()
	m := message("js")
	s.Reactions = []store.ReactionRule{{User: m.Author.ID, Reaction: "🇱🇴🇱", Chance: 100}}
	in := incoming{GuildID: testGuild, Message: m, settings: &s, spelled: new(bool)}
	th.c.hook(t.Context(), in, outcome{})
	personalReactions(th.api, &fixtureDraws{t: t, draws: []int{0}}, slog.New(slog.DiscardHandler))(t.Context(), in, outcome{})
	if len(th.api.got) != 5 {
		t.Errorf("reactions = %v, want the 5 letters of both tallies", th.api.got)
	}
}

// Someone left out of dossiers isn't recorded in the server's own dossiers either.
func TestExcludedFromDossiers(t *testing.T) {
	st, ctx, now := openTestStore(t), t.Context(), time.Now()
	m := message("a message")
	m.ID = snowflake.New(now)
	if _, err := st.ActivateDossiers(ctx, testGuild, store.DossierSettings{
		Channels: []snowflake.ID{m.ChannelID}, ShareChannel: m.ChannelID,
	}, []snowflake.ID{m.Author.ID}, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	c := &dossierCollector{
		store: st, log: slog.New(slog.DiscardHandler),
		channels: fixedChannel{channelInfo{WebhookChannelID: m.ChannelID}},
	}
	s := store.DefaultSettings()
	in := incoming{GuildID: testGuild, Message: m, settings: &s}
	messages := func() int {
		t.Helper()
		d, err := st.ReadDossier(ctx, testGuild, m.Author.ID, []snowflake.ID{m.ChannelID}, now)
		if err != nil {
			t.Fatal(err)
		}
		return int(d.Messages)
	}
	s.Exclusions = []store.Exclusion{{User: m.Author.ID, Features: store.Features()}}
	c.hook(ctx, in, outcome{})
	if n := messages(); n != 0 {
		t.Errorf("recorded %d messages of an excluded person", n)
	}
	s.Exclusions = nil
	c.hook(ctx, in, outcome{})
	if n := messages(); n != 1 {
		t.Errorf("recorded %d messages, want 1", n)
	}
}

type fixedChannel struct{ info channelInfo }

func (c fixedChannel) channel(context.Context, snowflake.ID, snowflake.ID) (channelInfo, error) {
	return c.info, nil
}

func TestSetShowsOldAndNewValues(t *testing.T) {
	s := store.DefaultSettings()
	msg, err := setChange(setOptions{RandomChance: ptr(1.25), Tallies: ptr(false)})(&s)
	if err != nil || !strings.Contains(msg, "Random chance: 0.5% → 1.25%") || !strings.Contains(msg, "Tallies: on → off") {
		t.Errorf("reply %q, %v", msg, err)
	}
	if s.RandomChance != 125 || s.TalliesEnabled {
		t.Errorf("settings = %d, %t", s.RandomChance, s.TalliesEnabled)
	}
	_, err = setChange(setOptions{RandomChance: ptr(0.123)})(&s)
	var ue userError
	if !errors.As(err, &ue) {
		t.Errorf("three decimals: %v", err)
	}
}

// Discord refuses a command whose names, descriptions and choice values add up to over 8000
// characters, and one with more than 25 options at any level. Refusing one fails them all.
func TestCommandsFitDiscordLimits(t *testing.T) {
	for _, c := range slices.Concat(Commands(config.DossiersRoster), Commands(config.DossiersEnlist)) {
		raw, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		total := 0
		var walk func(map[string]any)
		walk = func(o map[string]any) {
			for _, k := range []string{"name", "description", "value"} {
				if s, ok := o[k].(string); ok {
					total += len([]rune(s))
				}
			}
			for _, k := range []string{"options", "choices"} {
				list, _ := o[k].([]any)
				if len(list) > 25 {
					t.Errorf("%v has %d %s", o["name"], len(list), k)
				}
				var names []string
				optional := false
				for _, e := range list {
					e := e.(map[string]any)
					name := e["name"].(string)
					if slices.Contains(names, name) {
						t.Errorf("%v has two %s", o["name"], name)
					}
					names = append(names, name)
					if required, _ := e["required"].(bool); k == "options" && required && optional {
						t.Errorf("%v: required %s comes after an optional option", o["name"], name)
					} else if !required {
						optional = true
					}
					walk(e)
				}
			}
		}
		walk(v)
		t.Logf("%v: %d characters", v["name"], total)
		if total > 8000 {
			t.Errorf("%v is %d characters, over Discord's 8000", v["name"], total)
		}
	}
}
