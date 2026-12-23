package bot

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// /cia-admin export and import (spec section 6.1): settings files (settingsfile.go) and data
// files (datafile.go).

const (
	settingsFileName = "cia-settings.toml"
	dataFileName     = "cia-data.json"
	// importTimeout is how long an import's Import and Cancel buttons work.
	importTimeout = 10 * time.Minute
	// attachmentTimeout bounds downloading an attached file.
	attachmentTimeout = 30 * time.Second
)

// exportMessage is the /cia-admin export reply: the server's settings file, and with data its
// data file with the extra keys this deployment has.
func exportMessage(ctx context.Context, st *store.Store, guildID snowflake.ID, server string, data bool, now time.Time, extra ...dataKey) (discord.MessageCreate, error) {
	s, err := st.Settings(ctx, guildID)
	if err != nil {
		return discord.MessageCreate{}, err
	}
	tallies, err := st.Tallies(ctx, guildID)
	if err != nil {
		return discord.MessageCreate{}, err
	}
	header := fmt.Sprintf(`CIABot settings for %s, exported %s UTC.
Load them with /%s import, in this server or another. A key you leave out keeps its
current value; a key that's here replaces it whole (all trigger words, all tallies...).
Chances are whole percents, cooldowns seconds, tracking_sticker 0 none. Tally counts, RAADS-R
scores and the pause aren't in this file: export data:true sends them in a data file.`,
		strings.ReplaceAll(server, "\n", " "), now.UTC().Format("2006-01-02 15:04"), adminCommandName)
	settings, err := dumpSettings(s, tallies, header)
	if err != nil {
		return discord.MessageCreate{}, err
	}
	m := reply(fmt.Sprintf("This server's settings and tallies. Edit the file if you like, and load it with `/%s import`.", adminCommandName))
	m.Files = []*discord.File{discord.NewFile(settingsFileName, "", bytes.NewReader(settings))}
	if !data {
		return m, nil
	}
	content, err := dumpData(ctx, st, guildID, now, extra...)
	if err != nil {
		return discord.MessageCreate{}, err
	}
	if len(content) > maxDataFile {
		return discord.MessageCreate{}, userErrorf("The data file would be over %d MB, more than an import takes.", maxDataFile/(1024*1024))
	}
	m.Content = fmt.Sprintf("This server's settings and tallies, and its data: the pause, tally counts and RAADS-R scores. "+
		"To move the server to another bot account, import the settings file there first, then the data file, each with `/%s import`. "+
		"The data file holds people's activity and scores: only give it to whoever runs the bot for this server.",
		adminCommandName)
	if slices.Contains(extra, dataDossiers) {
		m.Content = strings.Replace(m.Content, "tally counts and RAADS-R scores", "tally counts, RAADS-R scores and dossiers", 1)
	}
	m.Files = append(m.Files, discord.NewFile(dataFileName, "", bytes.NewReader(content)))
	return m, nil
}

// importer is one attached file, as an import of it into a server.
type importer struct {
	st      *store.Store
	guildID snowflake.ID
	// name is the file's name, escaped for the reply.
	name    string
	content []byte
	// hasChannel reports whether the server has a channel.
	hasChannel func(snowflake.ID) bool
	hasRole    func(snowflake.ID) bool
	// hasSticker reports whether the server has a sticker; nil when that isn't known.
	hasSticker func(snowflake.ID) bool
	// dataKeys are the data file keys this deployment has besides the ones every bot does.
	dataKeys []dataKey
}

// data reads the file as a data file, without the dossier days that are over at now.
func (im importer) data(now time.Time) (dataFile, error) {
	d, err := loadDataFile(im.content, im.dataKeys...)
	for _, f := range d.files {
		f.DropOldDays(now)
	}
	return d, err
}

// what the file holds, for the replies.
func (im importer) what() string {
	if isDataFile(im.content) {
		return "data"
	}
	return "settings"
}

// preview lists what importing the file would change now, against the server's latest saved
// state, and notes on what it ignores or leaves out. A file that can't be imported is
// fileProblems.
func (im importer) preview(ctx context.Context, now time.Time) (changes, notes []string, err error) {
	if isDataFile(im.content) {
		d, err := im.data(now)
		if err != nil {
			return nil, nil, err
		}
		return describeData(ctx, im.st, im.guildID, d, now)
	}
	raw, err := readSettingsFile(im.content)
	if err != nil {
		return nil, nil, err
	}
	s, err := im.st.Settings(ctx, im.guildID)
	if err != nil {
		return nil, nil, err
	}
	tallies, err := im.st.Tallies(ctx, im.guildID)
	if err != nil {
		return nil, nil, err
	}
	loaded, notes, err := im.load(raw, s, tallies)
	if err != nil {
		return nil, nil, err
	}
	return describeSettingsImport(s, tallies, loaded), notes, nil
}

// load applies a settings file over the server's settings, leaving out what the server doesn't have.
func (im importer) load(raw map[string]any, s store.Settings, tallies []store.Tally) (loadedSettings, []string, error) {
	loaded, err := loadSettingsFile(raw, s, tallies)
	if err != nil {
		return loadedSettings{}, nil, err
	}
	var notes []string
	if _, ok := raw["exclusions"]; ok {
		if removed := filterExclusionRoles(&loaded.settings, im.guildID, im.hasRole); removed > 0 {
			notes = append(notes, fmt.Sprintf("Omitted %s for roles this server can't exclude.", pluralCount(removed, "entry")))
		}
	}
	if len(loaded.ignored) > 0 {
		notes = append(notes, ignoredNote(loaded.ignored))
	}
	if _, ok := raw["channels"]; ok && im.hasChannel != nil {
		if note := dropMissingChannels(&loaded.settings, im.hasChannel); note != "" {
			notes = append(notes, note)
		}
	}
	if _, ok := raw["tracking_sticker"]; ok && im.hasSticker != nil {
		if note := dropMissingSticker(&loaded.settings, im.hasSticker); note != "" {
			notes = append(notes, note)
		}
	}
	if _, ok := raw["dossier_channels"]; ok && im.hasChannel != nil {
		if note := dropMissingDossierChannels(&loaded.settings, im.hasChannel); note != "" {
			notes = append(notes, note)
		}
	}
	for _, key := range loaded.leftOut {
		notes = append(notes, fmt.Sprintf("Left out entries of `%s` for interests this server won't have.", key))
	}
	return loaded, notes, nil
}

// apply imports the file into the server's latest saved state, and returns what changed.
func (im importer) apply(ctx context.Context, now time.Time) (done, notes []string, err error) {
	if isDataFile(im.content) {
		d, err := im.data(now)
		if err != nil {
			return nil, nil, err
		}
		if done, notes, err = describeData(ctx, im.st, im.guildID, d, now); err != nil {
			return nil, nil, err
		}
		return done, notes, applyData(ctx, im.st, im.guildID, d)
	}
	raw, err := readSettingsFile(im.content)
	if err != nil {
		return nil, nil, err
	}
	err = im.st.ImportSettings(ctx, im.guildID, func(s *store.Settings, tallies *[]store.Tally) error {
		loaded, n, err := im.load(raw, *s, *tallies)
		if err != nil {
			return err
		}
		done, notes = describeSettingsImport(*s, *tallies, loaded), n
		*s = loaded.settings
		if loaded.hasTallies {
			*tallies = loaded.tallies
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return done, notes, nil
}

// importFailure is the reply for a failed import: every problem of a file that can't be
// imported, or the reply for any other error.
func importFailure(log *slog.Logger, guildID snowflake.ID, err error) string {
	var problems fileProblems
	if errors.As(err, &problems) {
		lines := []string{"Not imported, nothing changed:"}
		for _, p := range problems {
			lines = append(lines, "- "+p)
		}
		return strings.Join(fitLines(lines, maxReplyLen), "\n")
	}
	return failureReply(log, "/"+adminCommandName+" import", guildID.String(), err).Content
}

// fitLines keeps as many lines as fit in limit characters, with a note for the rest.
func fitLines(lines []string, limit int) []string {
	const note = "…and %d more"
	size := 0
	for i, line := range lines {
		size += len([]rune(line)) + 1
		if size > limit-len(note)-10 {
			return append(lines[:i:i], fmt.Sprintf(note, len(lines)-i))
		}
	}
	return lines
}

// pendingImport is an import waiting for its Import button.
type pendingImport struct {
	im      importer
	userID  snowflake.ID
	expires time.Time
	// used: one of its buttons was pressed. It's kept without its file until it expires.
	used bool
}

// pendingImports holds the imports waiting for their buttons, by ID.
type pendingImports struct {
	mu sync.Mutex
	m  map[string]pendingImport
}

// add stores p and returns its ID. Expired imports are dropped.
func (p *pendingImports) add(imp pendingImport, now time.Time) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]pendingImport{}
	}
	for k, v := range p.m {
		if now.After(v.expires) {
			delete(p.m, k)
		}
	}
	p.m[id] = imp
	return id
}

// take returns the import with this ID, once, if it's there, not expired, and userID's.
func (p *pendingImports) take(id string, userID snowflake.ID, now time.Time) (pendingImport, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	imp, ok := p.m[id]
	if !ok || imp.used || imp.userID != userID {
		return pendingImport{}, false
	}
	if now.After(imp.expires) {
		delete(p.m, id)
		return pendingImport{}, false
	}
	p.m[id] = pendingImport{userID: imp.userID, expires: imp.expires, used: true}
	return imp, true
}

// putBack undoes take, for a press that Discord didn't let the bot answer: the buttons still work.
func (p *pendingImports) putBack(id string, imp pendingImport) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.m[id] = imp
}

// used reports whether a button of the import with this ID was pressed before.
func (p *pendingImports) used(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.m[id].used
}

// fetchAttachment downloads an attached file of at most max bytes.
func fetchAttachment(ctx context.Context, url string, max int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, attachmentTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download attachment: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download attachment: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(max)+1))
	if err != nil {
		return nil, fmt.Errorf("download attachment: %w", err)
	}
	if len(data) > max {
		return nil, fileProblems{fmt.Sprintf("the file is over %d MB", max/(1024*1024))}
	}
	return data, nil
}

func (a admin) export(e *handler.CommandEvent) error {
	guildID := e.GuildID()
	if guildID == nil {
		return e.CreateMessage(errorMessage())
	}
	server := guildID.String()
	if g, ok := e.Client().Caches.Guild(*guildID); ok {
		server = g.Name
	}
	m, err := exportMessage(e.Ctx, a.st, *guildID, server, e.SlashCommandInteractionData().Bool("data"), a.now(), a.dataKeys...)
	if err != nil {
		return e.CreateMessage(failureReply(a.log, "/"+adminCommandName+" export", guildID.String(), err))
	}
	return e.CreateMessage(m)
}

// importButtons are the Import and Cancel buttons of the pending import id.
func importButtons(id string) []discord.LayoutComponent {
	return []discord.LayoutComponent{discord.NewActionRow(
		discord.NewDangerButton("Import", "/"+adminCommandName+"/import-confirm/"+id),
		discord.NewSecondaryButton("Cancel", "/"+adminCommandName+"/import-cancel/"+id),
	)}
}

func (a admin) importFile(e *handler.CommandEvent) error {
	guildID := e.GuildID()
	if guildID == nil {
		return e.CreateMessage(errorMessage())
	}
	file := e.SlashCommandInteractionData().Attachment("file")
	if file.Size > maxDataFile {
		return e.CreateMessage(reply(fmt.Sprintf("Not imported: the file is over %d MB.", maxDataFile/(1024*1024))))
	}
	// Downloading can take longer than Discord waits for a reply.
	if err := e.DeferCreateMessage(true); err != nil {
		return err
	}
	update := func(content string, components []discord.LayoutComponent) error {
		_, err := e.UpdateInteractionResponse(discord.MessageUpdate{
			Content:         &content,
			Components:      &components,
			AllowedMentions: noMentions(),
		})
		return err
	}
	content, err := a.fetch(e.Ctx, file.URL, maxDataFile)
	if err != nil {
		return update(importFailure(a.log, *guildID, err), nil)
	}
	im := importer{
		st:       a.st,
		guildID:  *guildID,
		name:     escapeMarkdown(file.Filename),
		content:  content,
		dataKeys: a.dataKeys,
		hasRole: func(id snowflake.ID) bool {
			_, ok := e.Client().Caches.Role(*guildID, id)
			return ok
		},
		hasChannel: func(id snowflake.ID) bool {
			c, ok := e.Client().Caches.Channel(id)
			return ok && c.GuildID() == *guildID
		},
	}
	if !isDataFile(content) {
		if im.hasSticker, err = stickerCheck(e.Ctx, e.Client().Rest, *guildID); err != nil {
			a.log.Warn("import: list the server's stickers, keeping the file's", slog.Any("err", safeErr(err)))
		}
	}
	now := a.now()
	changes, notes, err := im.preview(e.Ctx, now)
	if err != nil {
		return update(importFailure(a.log, *guildID, err), nil)
	}
	if len(changes) == 0 {
		lines := append([]string{fmt.Sprintf("**%s** matches this server's %s. Nothing to import.", im.name, im.what())}, notes...)
		return update(strings.Join(fitLines(lines, maxReplyLen), "\n"), nil)
	}
	id := a.pending.add(pendingImport{im: im, userID: e.User().ID, expires: now.Add(importTimeout)}, now)
	return update(importPreview(im.name, changes, notes), importButtons(id))
}

// importPreview is the reply that shows what an import would change, above its buttons.
func importPreview(name string, changes, notes []string) string {
	const last = "Press **Import** to save all of it, or **Cancel**."
	lines := []string{fmt.Sprintf("Importing **%s** would change:", name)}
	for _, c := range changes {
		lines = append(lines, "- "+c)
	}
	lines = append(lines, notes...)
	return strings.Join(append(fitLines(lines, maxReplyLen-len(last)-1), last), "\n")
}

func (a admin) confirmImport(e *handler.ComponentEvent) error {
	done := func(content string) error {
		return e.UpdateMessage(discord.MessageUpdate{
			Content:         &content,
			Components:      &[]discord.LayoutComponent{},
			AllowedMentions: noMentions(),
		})
	}
	now := a.now()
	p, ok := a.pending.take(e.Vars["id"], e.User().ID, now)
	if !ok && a.pending.used(e.Vars["id"]) {
		return e.DeferUpdateMessage() // the first press says how it went
	}
	if !ok {
		return done(fmt.Sprintf("Not imported: this import has expired. Run `/%s import` again.", adminCommandName))
	}
	// A big data file can take longer to save than Discord waits for a reply.
	if err := e.DeferUpdateMessage(); err != nil {
		a.pending.putBack(e.Vars["id"], p)
		return err
	}
	done = func(content string) error {
		_, err := e.UpdateInteractionResponse(discord.MessageUpdate{
			Content:         &content,
			Components:      &[]discord.LayoutComponent{},
			AllowedMentions: noMentions(),
		})
		return err
	}
	changes, notes, err := p.im.apply(e.Ctx, now)
	if err != nil {
		return done(importFailure(a.log, p.im.guildID, err))
	}
	a.log.Info("imported a file",
		slog.String("kind", p.im.what()),
		slog.String("guild_id", p.im.guildID.String()),
		slog.String("user_id", e.User().ID.String()),
	)
	if len(changes) == 0 {
		changes = []string{"nothing changed"}
	}
	lines := []string{fmt.Sprintf("Imported **%s**:", p.im.name)}
	for _, c := range changes {
		lines = append(lines, "- "+c)
	}
	lines = append(lines, notes...)
	return done(strings.Join(fitLines(lines, maxReplyLen), "\n"))
}

func (a admin) cancelImport(e *handler.ComponentEvent) error {
	p, ok := a.pending.take(e.Vars["id"], e.User().ID, a.now())
	if !ok && a.pending.used(e.Vars["id"]) {
		return e.DeferUpdateMessage() // it may be importing: the first press says how it went
	}
	content := "Not imported. Nothing changed."
	err := e.UpdateMessage(discord.MessageUpdate{Content: &content, Components: &[]discord.LayoutComponent{}})
	if err != nil && ok {
		a.pending.putBack(e.Vars["id"], p)
	}
	return err
}
