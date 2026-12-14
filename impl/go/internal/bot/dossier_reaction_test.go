package bot

import (
	"encoding/json"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/dossiertopics"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

func TestDossierTopicReactsOnFirstHit(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, t.TempDir()+"/dossier.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const guild, user, parent, thread snowflake.ID = 1, 2, 3, 4
	cfg := store.DossierSettings{Channels: []snowflake.ID{parent}, ShareChannel: parent}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := st.ActivateDossiers(ctx, guild, cfg, []snowflake.ID{user}, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	topics := []store.DossierTopic{{Name: "Cheese", Examples: []string{"sharp cheddar", "aged gouda"}, Emoji: "🧀"}}
	if err := st.SetDossierTopics(ctx, guild, topics); err != nil {
		t.Fatal(err)
	}
	api := &fakeReactions{}
	c := &dossierCollector{
		store: st, api: api, channels: fakeChannels{info: channelInfo{ID: thread, ThreadID: thread, WebhookChannelID: parent}},
		guilds: []snowflake.ID{guild}, client: dossiertopics.NewClient("unused"), log: slog.New(slog.DiscardHandler),
		queue: make(chan dossierScoreTask, 1),
	}
	send := func(offset time.Duration, out outcome) dossierScoreTask {
		t.Helper()
		message := discord.Message{
			ID: snowflake.New(now.Add(offset)), ChannelID: thread, Author: discord.User{ID: user}, Content: "I love Gouda",
		}
		c.hook(ctx, incoming{GuildID: guild, Message: message}, out)
		select {
		case task := <-c.queue:
			return task
		default:
			t.Fatal("eligible message did not queue a dossier score")
			return dossierScoreTask{}
		}
	}

	original := send(0, outcome{})
	c.recordScore(ctx, original, "Cheese")
	c.recordScore(ctx, original, "Cheese") // Repeated result does not react twice.
	want := []reacted{{thread, original.activity.Message, apiEmoji("🧀")}}
	if !slices.Equal(api.got, want) {
		t.Fatalf("first hit reactions = %v, want %v", api.got, want)
	}
	replay := discord.Message{ID: 99, ChannelID: thread}
	c.recordScore(ctx, send(time.Second, outcome{Replay: &replay}), "Cheese")
	want = append(want, reacted{thread, replay.ID, apiEmoji("🧀")})
	c.recordScore(ctx, send(2*time.Second, outcome{}), "") // No topic cleared the threshold.

	pending := send(3*time.Second, outcome{})
	topics[0].Emoji = ""
	if err := st.SetDossierTopics(ctx, guild, topics); err != nil {
		t.Fatal(err)
	}
	c.recordScore(ctx, pending, "Cheese") // Clearing the emoji also affects a result still queued.
	if !slices.Equal(api.got, want) {
		t.Fatalf("reactions = %v, want %v", api.got, want)
	}
	summary, err := st.ReadDossier(ctx, guild, user, []snowflake.ID{parent}, now)
	if err != nil || summary.Scored != 4 || summary.Topics["Cheese"] != 3 {
		t.Fatalf("summary = %+v, err = %v", summary, err)
	}
}

func TestDossierTopicEmojiEditsOnlyReaction(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, t.TempDir()+"/dossier.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const guild snowflake.ID = 7
	if _, err := st.ActivateDossiers(ctx, guild, store.DossierSettings{}, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	commands := &dossierCommands{st: st}
	event := func(name, value string) *handler.CommandEvent {
		option := func(name, value string) discord.SlashCommandOption {
			encoded, _ := json.Marshal(value)
			return discord.SlashCommandOption{Name: name, Type: discord.ApplicationCommandOptionTypeString, Value: encoded}
		}
		data := discord.SlashCommandInteractionData{Options: map[string]discord.SlashCommandOption{
			"name": option("name", "Cheese"), name: option(name, value),
		}}
		return &handler.CommandEvent{ApplicationCommandInteractionCreate: &events.ApplicationCommandInteractionCreate{
			ApplicationCommandInteraction: discord.ApplicationCommandInteraction{Data: data},
		}}
	}
	check := func(wantEmoji string, wantExamples []string) {
		t.Helper()
		settings, err := st.DossierSettings(ctx, guild)
		if err != nil || len(settings.Topics) != 1 {
			t.Fatalf("read topics: %+v, %v", settings.Topics, err)
		}
		topic := settings.Topics[0]
		if topic.Emoji != wantEmoji || !slices.Equal(topic.Examples, wantExamples) {
			t.Fatalf("topic = %+v, want emoji %q and examples %v", topic, wantEmoji, wantExamples)
		}
	}
	if _, err := commands.setTopic(ctx, event("examples", "sharp cheddar | aged gouda"), guild); err != nil {
		t.Fatal(err)
	}
	if _, err := commands.topicEmoji(ctx, event("emoji", "🧀"), guild); err != nil {
		t.Fatal(err)
	}
	check("🧀", []string{"sharp cheddar", "aged gouda"})
	if _, err := commands.setTopic(ctx, event("examples", "cheese board | melted brie"), guild); err != nil {
		t.Fatal(err)
	}
	check("🧀", []string{"cheese board", "melted brie"})
	if _, err := commands.topicEmoji(ctx, event("emoji", "off"), guild); err != nil {
		t.Fatal(err)
	}
	check("", []string{"cheese board", "melted brie"})
}

func TestParseDossierTopicEmoji(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{" 🧀 ", "🧀"}, {"<:gouda:1234>", "<:gouda:1234>"}, {" OFF ", ""},
	} {
		got, err := parseDossierTopicEmoji(tc.input)
		if err != nil || got != tc.want {
			t.Errorf("parse %q = %q, %v; want %q", tc.input, got, err, tc.want)
		}
	}
	for _, input := range []string{"", "cheese", "🧀 🎶", bad} {
		if got, err := parseDossierTopicEmoji(input); err == nil {
			t.Errorf("parse %q = %q, expected an error", input, got)
		}
	}
}
