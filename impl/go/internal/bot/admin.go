package bot

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/omit"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// maxReplyLen is Discord's message content limit. Longer lists go in a file.
const maxReplyLen = 2000

// channelTypes are the channels the allow and deny lists take: anything people
// post messages in, except threads.
var channelTypes = []discord.ChannelType{
	discord.ChannelTypeGuildText,
	discord.ChannelTypeGuildNews,
	discord.ChannelTypeGuildVoice,
	discord.ChannelTypeGuildStageVoice,
	discord.ChannelTypeGuildForum,
	discord.ChannelTypeGuildMedia,
}

func newAdmin(st *store.Store, log *slog.Logger, dossiers string) admin {
	return admin{
		st: st, log: log, now: time.Now, pending: &pendingImports{}, fetch: fetchAttachment,
		dataKeys: dataKeys(dossiers),
	}
}

func adminCommand(st *store.Store, log *slog.Logger, dossiers string, synced *syncedGuild, model *topicModel) slashCommand {
	a := newAdmin(st, log, dossiers)
	return slashCommand{
		create: adminCommandCreate(),
		routes: func(r handler.Router) {
			r.Command("/sync/push", syncPushHandler(synced, log))
			r.Command("/pause", a.mutate("pause", func(d discord.SlashCommandInteractionData, now time.Time) settingsChange {
				return pauseChange(d.String("duration"), now)
			}))
			r.Command("/resume", a.mutate("resume", func(_ discord.SlashCommandInteractionData, now time.Time) settingsChange {
				return resumeChange(now)
			}))
			r.Command("/words/add", a.mutate("words add", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				return addWord(d.String("text"), d.String("match"))
			}))
			r.Command("/words/add-bulk", a.mutate("words add-bulk", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				return addBulkWords(d.String("words"), d.String("match"))
			}))
			r.Command("/channels/scope", a.mutate("channels scope", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				return func(s *store.Settings) (string, error) {
					s.ChannelsCover = d.String("covers")
					return scopeReply(*s), nil
				}
			}))
			a.messageRuleRoutes(r)
			r.Route("/tally", tallyAdmin{st: st, log: log, model: model}.routes)
			r.Command("/words/remove", a.mutate("words remove", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				return removeWord(d.String("text"))
			}))
			r.Command("/words/list", a.view("words list", wordsList))
			r.Command("/styles/add", a.mutate("styles add", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				return addStyle(d.String("text"))
			}))
			r.Command("/styles/remove", a.mutate("styles remove", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				return removeStyle(d.String("text"))
			}))
			r.Command("/styles/list", a.view("styles list", stylesList))
			r.Command("/set", a.mutate("set", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				o := setOptionsFrom(d)
				if o.RandomMode != nil && *o.RandomMode == "keywords" {
					o.ModelState = model.state(context.Background())
				}
				return setChange(o)
			}))
			r.Command("/channels/allow", a.mutate("channels allow", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				return listChannel(store.ChannelsAllow, d.Snowflake("channel"))
			}))
			r.Command("/channels/deny", a.mutate("channels deny", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				return listChannel(store.ChannelsDeny, d.Snowflake("channel"))
			}))
			r.Command("/channels/clear", a.mutate("channels clear", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				id, _ := d.OptSnowflake("channel")
				return clearChannels(id)
			}))
			r.Command("/channels/list", a.view("channels list", channelsList))
			r.Command("/embeds/add", a.mutate("embeds add", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				var upload *bool
				if v, ok := d.OptBool("upload"); ok {
					upload = &v
				}
				return addEmbedFix(d.String("site"), d.String("host"), d.Bool("keep_query"), upload)
			}))
			r.Command("/embeds/remove", a.mutate("embeds remove", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
				return removeEmbedFix(d.String("site"))
			}))
			r.Command("/embeds/list", a.view("embeds list", embedFixesList))
			r.Command("/embeds/sticker", a.embedsSticker)
			r.Autocomplete("/embeds/remove", embedSiteAutocomplete(st, log))
			r.Autocomplete("/embeds/sticker", stickerAutocomplete(log))
			r.Command("/export", a.export)
			r.Command("/import", a.importFile)
			r.Component("/import-confirm/{id}", a.confirmImport)
			r.Component("/import-cancel/{id}", a.cancelImport)
		},
	}
}

func adminCommandCreate() discord.SlashCommandCreate {
	str := func(name, desc string, required bool, maxLen int) discord.ApplicationCommandOptionString {
		return discord.ApplicationCommandOptionString{Name: name, Description: desc, Required: required, MaxLength: &maxLen}
	}
	percent := func(name, desc string) discord.ApplicationCommandOptionInt {
		lo, hi := 0, 100
		return discord.ApplicationCommandOptionInt{Name: name, Description: desc, MinValue: &lo, MaxValue: &hi}
	}
	channel := func(desc string, required bool) discord.ApplicationCommandOptionChannel {
		return discord.ApplicationCommandOptionChannel{Name: "channel", Description: desc, Required: required, ChannelTypes: channelTypes}
	}
	sub := func(name, desc string, opts ...discord.ApplicationCommandOption) discord.ApplicationCommandOptionSubCommand {
		return discord.ApplicationCommandOptionSubCommand{Name: name, Description: desc, Options: opts}
	}

	return discord.SlashCommandCreate{
		Name:        adminCommandName,
		Description: "Agency settings for this server (mods)",
		Contexts:    guildOnly,
		// Mods only by default; server admins can re-assign it per role or channel
		// in Server Settings > Integrations.
		DefaultMemberPermissions: omit.NewPtr(discord.PermissionManageMessages),
		Options: []discord.ApplicationCommandOption{
			tallyAdminOptions(),
			reactionOptions(),
			exclusionOptions(),
			sub("export", "Send this server's settings and tallies as a file to edit or import",
				discord.ApplicationCommandOptionBool{Name: "data", Description: "Also send the data file, to move the server to another bot account"}),
			sub("import", "Load settings and tallies, or data, after showing what changes",
				discord.ApplicationCommandOptionAttachment{Name: "file", Description: "A settings (.toml) or data (.json) file from " + adminCmd + " export", Required: true}),
			sub("pause", "Pause redaction for a while, or forever",
				str("duration", "How long: 30m, 2h, 1d12h, 2w, or forever", true, 50)),
			sub("resume", "End a pause"),
			discord.ApplicationCommandOptionSubCommandGroup{
				Name:        "sync",
				Description: "Keeps the other bots in this server in step",
				Options: []discord.ApplicationCommandOptionSubCommand{
					sub("push", "Makes every synced bot in this server exactly like this one"),
				},
			},
			discord.ApplicationCommandOptionSubCommandGroup{
				Name:        "words",
				Description: "Trigger words",
				Options: []discord.ApplicationCommandOptionSubCommand{
					sub("add", "Add a trigger word or phrase",
						str("text", "The word or phrase", true, store.MaxWordLen),
						discord.ApplicationCommandOptionString{
							Name:        "match",
							Description: "Whole words only (default) or anywhere, inside other words too",
							Choices: []discord.ApplicationCommandOptionChoiceString{
								{Name: "whole word", Value: string(store.MatchWord)},
								{Name: "substring", Value: string(store.MatchSubstring)},
							},
						}),
					sub("add-bulk", "Add comma-separated trigger words or phrases",
						str("words", "Comma-separated words or phrases", true, maxBulkInput), choice("match", "How to match", "word", "substring")),
					sub("remove", "Remove a trigger word or phrase",
						str("text", "The word or phrase", true, store.MaxWordLen)),
					sub("list", "List the trigger words"),
				},
			},
			discord.ApplicationCommandOptionSubCommandGroup{
				Name:        "styles",
				Description: "Redaction styles (what a redacted word is replaced with)",
				Options: []discord.ApplicationCommandOptionSubCommand{
					sub("add", "Add a redaction style",
						str("text", "The replacement text, e.g. [REDACTED BY CIA]", true, store.MaxStyleLen)),
					sub("remove", "Remove a redaction style",
						str("text", "The replacement text", true, store.MaxStyleLen)),
					sub("list", "List the redaction styles"),
				},
			},
			sub("set", "Change chances, the bypass prefix, or switch redaction or embed fixes on or off",
				discord.ApplicationCommandOptionFloat{Name: "random_chance", Description: "Chance (%) to randomly redact a message without a trigger", MinValue: ptr(0.0), MaxValue: ptr(100.0)},
				discord.ApplicationCommandOptionFloat{Name: "random_word_chance", Description: "Chance (%) to redact each word in a randomly picked message", MinValue: ptr(0.0), MaxValue: ptr(100.0)},
				choice("random_mode", "Random words, or the message's key words when the topic model is ready", "words", "keywords"),
				discord.ApplicationCommandOptionBool{Name: "tallies", Description: "Switch tally counting and reactions on or off"},
				discord.ApplicationCommandOptionBool{Name: "reactions", Description: "Switch reactions to people on or off"},
				percent("base_chance", "Chance (%) the first trigger word in a message is redacted"),
				percent("escalation", "Added to the chance (%) for each further trigger word"),
				percent("max_chance", "Highest chance (%) for any one word"),
				str("bypass_prefix", "Messages starting with this are never redacted; off turns it off", false, store.MaxBypassPrefix),
				discord.ApplicationCommandOptionBool{Name: "enabled", Description: "Switch redaction on or off"},
				discord.ApplicationCommandOptionBool{Name: "embeds", Description: "Switch embed fixes on or off (the sites are kept)"},
				choice("embeds_mode", "Fix links by replying, or by replacing the message", store.EmbedsReply, store.EmbedsReplace)),
			discord.ApplicationCommandOptionSubCommandGroup{
				Name:        "channels",
				Description: "Where the agency works",
				Options: []discord.ApplicationCommandOptionSubCommand{
					sub("allow", "Work only in the listed channels; adds a channel to the list",
						channel("Channel to add", true)),
					sub("deny", "Work everywhere except the listed channels; adds a channel to the list",
						channel("Channel to add", true)),
					sub("clear", "Remove one channel from the list, or empty it",
						channel("Channel to remove; leave out to empty the list", false)),
					sub("list", "Show where the agency works"),
					sub("scope", "Set what the channel list covers", requiredChoice("covers", "Features covered by this list", "redaction", "everything")),
				},
			},
			discord.ApplicationCommandOptionSubCommandGroup{
				Name:        "embeds",
				Description: "Embed fixes: links that preview properly",
				Options: []discord.ApplicationCommandOptionSubCommand{
					sub("add", "Fix a site's links with an embed fixer, or change its fixer",
						str("site", "The site whose links to fix, like instagram.com (a pasted link works too)", true, maxDomainInput),
						str("host", "The embed fixer, like kkinstagram.com", true, maxDomainInput),
						discord.ApplicationCommandOptionBool{Name: "keep_query", Description: "Keep what comes after ? in links (default: no, it's usually tracking, so it's faked)"},
						discord.ApplicationCommandOptionBool{Name: "upload", Description: "Post the video itself when it can, the link if not (default: keep as is; off for a new site)"}),
					sub("remove", "Stop fixing a site's links",
						discord.ApplicationCommandOptionString{
							Name: "site", Description: "The site", Required: true, Autocomplete: true,
							MaxLength: ptr(maxDomainInput),
						}),
					sub("list", "List the embed fixes"),
					sub("sticker", "Pick a sticker for links with tracking junk; no options turns it off",
						discord.ApplicationCommandOptionString{
							Name: "sticker", Description: "One of this server's stickers", Autocomplete: true, MaxLength: ptr(100),
						},
						discord.ApplicationCommandOptionInt{Name: "chance", Description: "How often it's sent, in percent", MinValue: ptr(1), MaxValue: ptr(100)},
						str("cooldown", "Before the same person gets it again: 30m, 1d, or off", false, 50)),
				},
			},
		},
	}
}

// admin holds what the /cia-admin handlers need.
type admin struct {
	st  *store.Store
	log *slog.Logger
	now func() time.Time
	// pending are the imports waiting for their Import button.
	pending *pendingImports
	// fetch downloads an attached file of at most max bytes.
	fetch func(ctx context.Context, url string, max int) ([]byte, error)
	// dataKeys are the data file keys this deployment has besides the ones every bot does.
	dataKeys []dataKey
}

// settingsChange edits a server's settings in place and returns the reply for
// the mod. A userError rejects the change with that text.
type settingsChange func(s *store.Settings) (string, error)

// applyChange runs change on the server's latest settings in one transaction.
// The result must pass the store's validation; if it doesn't, or change fails,
// nothing is saved. Validation problems come back as a userError.
func applyChange(ctx context.Context, st *store.Store, guildID snowflake.ID, change settingsChange) (string, error) {
	var msg string
	_, err := st.UpdateSettings(ctx, guildID, func(s *store.Settings) error {
		m, err := change(s)
		if err != nil {
			return err
		}
		if err := s.Validate(); err != nil {
			return rejected(err)
		}
		msg = m
		return nil
	})
	return msg, err
}

// rejected turns validation errors into a userError listing each problem once.
func rejected(err error) error {
	problems := withoutRepeats(strings.Split(err.Error(), "\n"))
	if len(problems) == 1 {
		return userErrorf("Not saved: %s.", escapeMarkdown(problems[0]))
	}
	var b strings.Builder
	b.WriteString("Not saved:")
	for _, p := range problems {
		b.WriteString("\n- " + escapeMarkdown(p))
	}
	return userError{msg: b.String()}
}

// reply is the reply saying e. When that's too long for one message, it shows the first lines and
// attaches the whole text as a file.
func (e userError) reply() discord.MessageCreate {
	lines, all := fitLines(strings.Split(e.msg, "\n"), maxReplyLen)
	if all {
		return reply(e.msg)
	}
	if len(lines) == 1 {
		lines = []string{"The agency can't do that. The attached file says why."}
	}
	m := reply(strings.Join(lines, "\n"))
	m.Files = []*discord.File{discord.NewFile("problems.txt", "", strings.NewReader(plainText(e.msg)+"\n"))}
	return m
}

// mutate handles a settings-changing subcommand.
func (a admin) mutate(what string, mk func(discord.SlashCommandInteractionData, time.Time) settingsChange) handler.CommandHandler {
	return func(e *handler.CommandEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return e.CreateMessage(errorMessage())
		}
		return a.change(e, what, *guildID, mk(e.SlashCommandInteractionData(), a.now()))
	}
}

// change applies a settings change and replies with what it did.
func (a admin) change(e *handler.CommandEvent, what string, guildID snowflake.ID, change settingsChange) error {
	msg, err := applyChange(e.Ctx, a.st, guildID, change)
	if err != nil {
		return e.CreateMessage(failureReply(a.log, adminCmd+" "+what, guildID.String(), err))
	}
	a.log.Info("settings changed",
		slog.String("command", what),
		slog.String("guild_id", guildID.String()),
		slog.String("user_id", e.User().ID.String()),
	)
	return e.CreateMessage(reply(msg))
}

// view handles a read-only subcommand.
func (a admin) view(what string, render func(store.Settings) discord.MessageCreate) handler.CommandHandler {
	return func(e *handler.CommandEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return e.CreateMessage(errorMessage())
		}
		s, err := a.st.Settings(e.Ctx, *guildID)
		if err != nil {
			return e.CreateMessage(failureReply(a.log, adminCmd+" "+what, guildID.String(), err))
		}
		return e.CreateMessage(render(s))
	}
}

// pauseChange pauses redaction for the duration in arg (see parsePause).
func pauseChange(arg string, now time.Time) settingsChange {
	return func(s *store.Settings) (string, error) {
		d, forever, err := parsePause(arg)
		if err != nil {
			return "", err
		}
		var msg string
		if forever {
			s.PausedForever, s.PausedUntil = true, time.Time{}
			msg = "Redaction paused until someone runs `" + adminCmd + " resume`."
		} else {
			until := now.Add(d)
			s.PausedForever, s.PausedUntil = false, until
			msg = fmt.Sprintf("Redaction paused until <t:%d:f> (<t:%d:R>).", until.Unix(), until.Unix())
		}
		return msg + offNote(*s), nil
	}
}

// resumeChange ends any pause.
func resumeChange(now time.Time) settingsChange {
	return func(s *store.Settings) (string, error) {
		was := s.Paused(now)
		s.PausedForever, s.PausedUntil = false, time.Time{}
		if !was {
			return "Redaction wasn't paused." + offNote(*s), nil
		}
		return "Redaction resumed." + offNote(*s), nil
	}
}

// offNote reminds the mod that redaction is switched off altogether.
func offNote(s store.Settings) string {
	if s.Enabled {
		return ""
	}
	return " Note: redaction is switched off (`" + adminCmd + " set enabled:True` turns it on)."
}

// normalizeWord trims a word and collapses inner whitespace, as matching does.
func normalizeWord(text string) string { return strings.Join(strings.Fields(text), " ") }

func addWord(text, match string) settingsChange {
	return func(s *store.Settings) (string, error) {
		text := normalizeWord(text)
		if text == "" {
			return "", userErrorf("The word can't be empty.")
		}
		var mode store.MatchMode
		switch store.MatchMode(match) {
		case "", store.MatchWord:
		case store.MatchSubstring:
			mode = store.MatchSubstring
		default:
			return "", userErrorf("Unknown match mode %q: use whole word or substring.", match)
		}
		if i := findWord(s.Words, text); i >= 0 {
			return "", userErrorf("**%s** is already a trigger word.", escapeMarkdown(s.Words[i].Text))
		}
		s.Words = append(s.Words, store.Word{Text: text, Mode: mode})
		how := "whole word"
		if mode == store.MatchSubstring {
			how = "substring"
		}
		return fmt.Sprintf("Added trigger word **%s** (%s). %s", escapeMarkdown(text), how, pluralCount(len(s.Words), "trigger word")), nil
	}
}

func removeWord(text string) settingsChange {
	return func(s *store.Settings) (string, error) {
		i := findWord(s.Words, normalizeWord(text))
		if i < 0 {
			return "", userErrorf("**%s** isn't a trigger word. `"+adminCmd+" words list` shows them.", escapeMarkdown(normalizeWord(text)))
		}
		removed := s.Words[i].Text
		s.Words = slices.Delete(s.Words, i, i+1)
		return fmt.Sprintf("Removed trigger word **%s**. %s", escapeMarkdown(removed), pluralCount(len(s.Words), "trigger word")), nil
	}
}

// findWord returns the index of text in words, compared as settings are checked and messages
// matched, or -1.
func findWord(words []store.Word, text string) int {
	text = store.FoldWord(text)
	return slices.IndexFunc(words, func(w store.Word) bool { return store.FoldWord(normalizeWord(w.Text)) == text })
}

func addStyle(text string) settingsChange {
	return func(s *store.Settings) (string, error) {
		text = strings.TrimSpace(text)
		if slices.Contains(s.Styles, text) {
			return "", userErrorf("%s is already a style.", styleSpan(text))
		}
		s.Styles = append(s.Styles, text)
		return fmt.Sprintf("Added style %s. %s", styleSpan(text), pluralCount(len(s.Styles), "style")), nil
	}
}

func removeStyle(text string) settingsChange {
	return func(s *store.Settings) (string, error) {
		text = strings.TrimSpace(text)
		i := slices.Index(s.Styles, text)
		if i < 0 {
			return "", userErrorf("%s isn't a style. `"+adminCmd+" styles list` shows them.", styleSpan(text))
		}
		if len(s.Styles) == 1 {
			return "", userErrorf("That's the last style, and at least one is needed. Add another first.")
		}
		s.Styles = slices.Delete(s.Styles, i, i+1)
		return fmt.Sprintf("Removed style %s. %s", styleSpan(text), pluralCount(len(s.Styles), "style")), nil
	}
}

// setOptions are the /cia-admin set options; nil means not given.
type setOptions struct {
	BaseChance, Escalation, MaxChance *int
	BypassPrefix                      *string
	Enabled, Embeds                   *bool
	Tallies, Reactions, Dossiers      *bool
	RandomChance, RandomWordChance    *float64
	RandomMode, EmbedsMode            *string
	// ModelState is the topic model's state, read when RandomMode is keywords.
	ModelState string
}

func setOptionsFrom(d discord.SlashCommandInteractionData) setOptions {
	var o setOptions
	if v, ok := d.OptInt("base_chance"); ok {
		o.BaseChance = &v
	}
	if v, ok := d.OptInt("escalation"); ok {
		o.Escalation = &v
	}
	if v, ok := d.OptInt("max_chance"); ok {
		o.MaxChance = &v
	}
	if v, ok := d.OptString("bypass_prefix"); ok {
		o.BypassPrefix = &v
	}
	if v, ok := d.OptBool("enabled"); ok {
		o.Enabled = &v
	}
	if v, ok := d.OptBool("embeds"); ok {
		o.Embeds = &v
	}
	if v, ok := d.OptBool("tallies"); ok {
		o.Tallies = &v
	}
	if v, ok := d.OptBool("reactions"); ok {
		o.Reactions = &v
	}
	if v, ok := d.OptBool("dossiers"); ok {
		o.Dossiers = &v
	}
	if v, ok := d.OptFloat("random_chance"); ok {
		o.RandomChance = &v
	}
	if v, ok := d.OptFloat("random_word_chance"); ok {
		o.RandomWordChance = &v
	}
	if v, ok := d.OptString("random_mode"); ok {
		o.RandomMode = &v
	}
	if v, ok := d.OptString("embeds_mode"); ok {
		o.EmbedsMode = &v
	}
	return o
}

// setChange applies the given options. A bypass prefix of "off" (any case)
// turns the bypass off.
func setChange(o setOptions) settingsChange {
	return func(s *store.Settings) (string, error) {
		var lines []string
		pct := func(name string, field *int, v *int) {
			if v != nil {
				lines = append(lines, fmt.Sprintf("%s: %d%% → %d%%", name, *field, *v))
				*field = *v
			}
		}
		pct("Base chance", &s.BaseChance, o.BaseChance)
		pct("Escalation", &s.Escalation, o.Escalation)
		pct("Max chance", &s.MaxChance, o.MaxChance)
		if o.BypassPrefix != nil {
			p := strings.TrimSpace(*o.BypassPrefix)
			if strings.EqualFold(p, "off") {
				p = ""
			}
			lines = append(lines, fmt.Sprintf("Bypass prefix: %s → %s", bypassText(s.BypassPrefix), bypassText(p)))
			s.BypassPrefix = p
		}
		if o.Enabled != nil {
			lines = append(lines, fmt.Sprintf("Redaction: %s → %s", onOffText(s.Enabled), onOffText(*o.Enabled)))
			s.Enabled = *o.Enabled
		}
		if o.Embeds != nil {
			lines = append(lines, fmt.Sprintf("Embed fixes: %s → %s", onOffText(s.EmbedsEnabled), onOffText(*o.Embeds)))
			s.EmbedsEnabled = *o.Embeds
		}
		if o.EmbedsMode != nil {
			lines = append(lines, fmt.Sprintf("Embeds mode: %s → %s", s.EmbedsMode, *o.EmbedsMode))
			s.EmbedsMode = *o.EmbedsMode
		}
		for _, opt := range []struct {
			name  string
			value *float64
			field *int
		}{
			{"Random chance", o.RandomChance, &s.RandomChance},
			{"Random word chance", o.RandomWordChance, &s.RandomWordChance},
		} {
			if opt.value == nil {
				continue
			}
			v := *opt.value * 100
			if math.IsNaN(v) || v < 0 || v > 10000 || math.Abs(v-math.Round(v)) > 1e-8 {
				return "", userErrorf("%s must be a percent from 0 to 100 with at most two decimal places.", opt.name)
			}
			lines = append(lines, fmt.Sprintf("%s: %g%% → %g%%", opt.name, float64(*opt.field)/100, math.Round(v)/100))
			*opt.field = int(math.Round(v))
		}
		for _, opt := range []struct {
			name  string
			value *bool
			field *bool
		}{
			{"Tallies", o.Tallies, &s.TalliesEnabled}, {"Reactions to people", o.Reactions, &s.ReactionsEnabled},
			{"Dossiers", o.Dossiers, &s.DossiersEnabled},
		} {
			if opt.value != nil {
				lines = append(lines, fmt.Sprintf("%s: %s → %s", opt.name, onOffText(*opt.field), onOffText(*opt.value)))
				*opt.field = *opt.value
			}
		}
		if o.RandomMode != nil {
			line := fmt.Sprintf("Random mode: %s → %s", cmp.Or(s.RandomMode, "words"), *o.RandomMode)
			if *o.RandomMode == "keywords" && o.ModelState != "ready" {
				line += " (the topic model is " + o.ModelState + ", so random words are picked until it's ready)"
			}
			lines = append(lines, line)
			s.RandomMode = *o.RandomMode
		}
		if len(lines) == 0 {
			return "", userErrorf("Nothing to change: pick at least one option.")
		}
		return "Saved.\n" + strings.Join(lines, "\n"), nil
	}
}

func bypassText(p string) string {
	if p == "" {
		return "off"
	}
	return styleSpan(p)
}

func onOffText(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// listChannel adds id to the channel list in mode (allow or deny). It won't mix
// modes: switching needs the other list cleared first, so nothing is lost by
// accident.
func listChannel(mode store.ChannelMode, id snowflake.ID) settingsChange {
	return func(s *store.Settings) (string, error) {
		if id == 0 {
			return "", userErrorf("Pick a channel.")
		}
		if s.ChannelMode != mode && len(s.Channels) > 0 {
			return "", userErrorf("The channel list is %s list right now. Empty it with `"+adminCmd+" channels clear` first.", modeName(s.ChannelMode))
		}
		if slices.Contains(s.Channels, id) {
			return "", userErrorf("<#%s> is already on the list.", id)
		}
		s.ChannelMode = mode
		s.Channels = append(s.Channels, id)
		if mode == store.ChannelsAllow {
			return fmt.Sprintf("Added <#%s>. The agency now works only in %s.", id, pluralCount(len(s.Channels), "listed channel")), nil
		}
		return fmt.Sprintf("Added <#%s>. The agency now ignores %s.", id, pluralCount(len(s.Channels), "listed channel")), nil
	}
}

// clearChannels removes id from the channel list, or empties it when id is 0.
// An empty list means the agency works everywhere.
func clearChannels(id snowflake.ID) settingsChange {
	return func(s *store.Settings) (string, error) {
		if id == 0 {
			s.ChannelMode, s.Channels = store.ChannelsAll, nil
			return "Channel list emptied. The agency works in every channel.", nil
		}
		i := slices.Index(s.Channels, id)
		if i < 0 {
			return "", userErrorf("<#%s> isn't on the list.", id)
		}
		s.Channels = slices.Delete(s.Channels, i, i+1)
		if len(s.Channels) == 0 {
			s.ChannelMode, s.Channels = store.ChannelsAll, nil
			return fmt.Sprintf("Removed <#%s>. The list is empty, so the agency works in every channel.", id), nil
		}
		return fmt.Sprintf("Removed <#%s>. %s left on the %s list.", id, pluralCount(len(s.Channels), "channel"), s.ChannelMode), nil
	}
}

func modeName(m store.ChannelMode) string {
	if m == store.ChannelsAllow {
		return "an allow"
	}
	return "a deny"
}

func wordsList(s store.Settings) discord.MessageCreate {
	items := make([]string, len(s.Words))
	plain := make([]string, len(s.Words))
	for i, w := range s.Words {
		items[i], plain[i] = escapeMarkdown(w.Text), w.Text
		if w.Mode == store.MatchSubstring {
			items[i] += " (substring)"
			plain[i] += " (substring)"
		}
	}
	return listMessage(pluralCount(len(s.Words), "trigger word"), items, plain, "No trigger words yet. Add one with `"+adminCmd+" words add`.", "trigger-words.txt")
}

func stylesList(s store.Settings) discord.MessageCreate {
	items := make([]string, len(s.Styles))
	for i, st := range s.Styles {
		items[i] = styleSpan(st)
	}
	return listMessage(pluralCount(len(s.Styles), "style"), items, s.Styles, "No styles.", "styles.txt")
}

func channelsList(s store.Settings) discord.MessageCreate {
	if s.ChannelMode == store.ChannelsAll || len(s.Channels) == 0 {
		return reply("The agency works in every channel.")
	}
	items := make([]string, len(s.Channels))
	plain := make([]string, len(s.Channels))
	for i, id := range s.Channels {
		items[i], plain[i] = "<#"+id.String()+">", id.String()
	}
	title := "The agency works only in these channels"
	if s.ChannelMode == store.ChannelsDeny {
		title = "The agency works everywhere except these channels"
	}
	return listMessage(title, items, plain, "", "channels.txt")
}

// listMessage shows a titled bullet list, or the empty text when there are no
// items. If the list doesn't fit in one message, it's attached as a text file
// of the plain items instead.
func listMessage(title string, items, plain []string, empty, filename string) discord.MessageCreate {
	if len(items) == 0 {
		return reply(empty)
	}
	content := "**" + title + ":**\n- " + strings.Join(items, "\n- ")
	if len([]rune(content)) <= maxReplyLen {
		return reply(content)
	}
	m := reply("**" + title + "** (attached, too long for one message)")
	m.Files = []*discord.File{discord.NewFile(filename, "", bytes.NewReader([]byte(strings.Join(plain, "\n")+"\n")))}
	return m
}

func ptr[T any](v T) *T { return &v }

// pluralCount is "1 thing" or "n things".
func pluralCount(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

// markdownChars are escaped by escapeMarkdown.
const markdownChars = "\\*_~`|>#-[]()<:"

// escapeMarkdown backslash-escapes Discord markdown so user text shows as typed.
func escapeMarkdown(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(markdownChars, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// plainText is a reply's text without the backslashes of escapeMarkdown, to go in a file. Text in
// backticks has none.
func plainText(s string) string {
	var b strings.Builder
	escaped, code := false, false
	for _, r := range s {
		switch {
		case escaped:
			if !strings.ContainsRune(markdownChars, r) {
				b.WriteByte('\\')
			}
			escaped = false
		case r == '\\' && !code:
			escaped = true
			continue
		case r == '`':
			code = !code
		}
		b.WriteRune(r)
	}
	if escaped {
		b.WriteByte('\\')
	}
	return b.String()
}

// styleSpan shows a style the way a replay does, in backticks. Styles can't
// contain backticks (store validation), so the span can't break.
func styleSpan(s string) string {
	if s == "" || strings.Contains(s, "`") {
		return escapeMarkdown(s)
	}
	return "`" + s + "`"
}
