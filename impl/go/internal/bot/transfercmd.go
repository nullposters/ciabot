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
	"unicode/utf8"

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
// data file with the extra keys this deployment has. Both files are of the same moment.
func exportMessage(ctx context.Context, st *store.Store, guildID snowflake.ID, server string, data bool, now time.Time, extra ...dataKey) (discord.MessageCreate, error) {
	d, err := st.ServerData(ctx, guildID)
	if err != nil {
		return discord.MessageCreate{}, err
	}
	header := fmt.Sprintf(`CIABot settings for %s, exported %s UTC.
Load them with /%s import, in this server or another. A key you leave out keeps its
current value; a key that's here replaces it whole (all trigger words, all tallies...).
Chances are whole percents, cooldowns seconds, tracking_sticker 0 none. Tally counts, RAADS-R
scores and the pause aren't in this file: export data:true sends them in a data file.`,
		strings.ReplaceAll(server, "\n", " "), now.UTC().Format("2006-01-02 15:04"), adminCommandName)
	settings, err := dumpSettings(d.Settings, d.Tallies, header)
	if err != nil {
		return discord.MessageCreate{}, err
	}
	m := reply(fmt.Sprintf("This server's settings and tallies. Edit the file if you like, and load it with `/%s import`.", adminCommandName))
	m.Files = []*discord.File{discord.NewFile(settingsFileName, "", bytes.NewReader(settings))}
	tooBig := ""
	if len(settings) > maxSettingsFile {
		tooBig = fmt.Sprintf("\n**The settings file can't be imported as it is:** it's %d KB, and an import takes at most %d KB. "+
			"Split it into smaller files first, each with `format = %d` at the top: a key left out of a file keeps its value. "+
			"If one key is too big by itself, shorten it.",
			(len(settings)+1023)/1024, maxSettingsFile/1024, settingsFormat)
	}
	if !data {
		m.Content += tooBig
		return m, nil
	}
	content, err := dumpServerData(d, now, extra...)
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
	m.Content += tooBig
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
		cur, err := im.st.ServerData(ctx, im.guildID)
		if err != nil {
			return nil, nil, err
		}
		changes, notes = describeData(cur, d, now)
		return changes, notes, nil
	}
	raw, err := readSettingsFile(im.content)
	if err != nil {
		return nil, nil, err
	}
	cur, err := im.st.ServerData(ctx, im.guildID)
	if err != nil {
		return nil, nil, err
	}
	loaded, notes, err := im.load(raw, cur.Settings, cur.Tallies)
	if err != nil {
		return nil, nil, err
	}
	return describeSettingsImport(cur.Settings, cur.Tallies, loaded), notes, nil
}

// load applies a settings file over the server's settings, leaving out what the server doesn't have.
func (im importer) load(raw map[string]any, s store.Settings, tallies []store.Tally) (loadedSettings, []string, error) {
	loaded, err := loadServerSettingsFile(raw, s, tallies, im.guildID)
	if err != nil {
		return loadedSettings{}, nil, err
	}
	var notes []string
	if _, ok := raw["exclusions"]; ok {
		if removed := filterExclusionRoles(&loaded.settings, im.guildID, im.hasRole); removed > 0 {
			notes = append(notes, fmt.Sprintf("Left out %s for roles this server doesn't have.", pluralCount(removed, "exclusion")))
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

// apply imports the file into the server's latest saved state, and returns what that changed.
func (im importer) apply(ctx context.Context, now time.Time) (done, notes []string, err error) {
	if isDataFile(im.content) {
		d, err := im.data(now)
		if err != nil {
			return nil, nil, err
		}
		return applyData(ctx, im.st, im.guildID, d, now)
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
func importFailure(log *slog.Logger, guildID snowflake.ID, err error) discord.MessageUpdate {
	var problems fileProblems
	if errors.As(err, &problems) {
		lines := []string{"Not imported, nothing changed:"}
		for _, p := range problems {
			lines = append(lines, "- "+p)
		}
		return importReply(lines, lines, "", "import-problems.txt")
	}
	return importReply([]string{failureReply(log, "/"+adminCommandName+" import", guildID.String(), err).Content}, nil, "", "")
}

// importReply shows lines, then last if it isn't empty. When they don't all fit in one message, it
// shows the first ones and attaches all of them, as plain has them, as a text file. It replaces
// the message's buttons and files.
func importReply(lines, plain []string, last, filename string) discord.MessageUpdate {
	m := discord.MessageUpdate{
		Components:      &[]discord.LayoutComponent{},
		AllowedMentions: noMentions(),
	}
	limit := maxReplyLen
	if last != "" {
		limit -= utf8.RuneCountInString(last) + 1
	}
	shown, all := fitLines(lines, limit)
	if !all {
		m.Files = []*discord.File{textFile(filename, strings.Join(plain, "\n"))}
	}
	if last != "" {
		shown = append(slices.Clip(shown), last)
	}
	content := strings.Join(shown, "\n")
	m.Content = &content
	m.Attachments = uploads(m.Files)
	return m
}

// uploads lists files as the only attachments of an edited message. Discord leaves out an uploaded
// file that isn't listed, and disgo only lists those with a description.
func uploads(files []*discord.File) *[]discord.AttachmentUpdate {
	list := make([]discord.AttachmentUpdate, len(files))
	for i := range files {
		list[i] = discord.NewAttachmentCreate(i)
	}
	return &list
}

// maxListFile is the most a list attached as a text file holds, in bytes: Discord refuses files over
// 10 MB, and the reply with them.
const maxListFile = 8 * 1024 * 1024

// textFile is text as an attached file. When it's over maxListFile, the end is left out.
func textFile(name, text string) *discord.File {
	if len(text) > maxListFile {
		text = strings.ToValidUTF8(text[:maxListFile], "") + "\n…and more, but the list is too long for a file."
	}
	return discord.NewFile(name, "", strings.NewReader(text+"\n"))
}

// fitLines returns lines if they fit in limit characters. If not, it returns as many as fit with a
// note that the rest is in a file, and false.
func fitLines(lines []string, limit int) ([]string, bool) {
	const note = "…and %d more, in the attached file"
	total, fit := 0, 0
	for _, line := range lines {
		total += utf8.RuneCountInString(line) + 1
		if total <= limit-len(note)-10 {
			fit++
		}
	}
	if total-1 <= limit {
		return lines, true
	}
	return append(lines[:fit:fit], fmt.Sprintf(note, len(lines)-fit)), false
}

// changeList is an import's changes and notes under head, as importReply takes them.
func changeList(head string, changes, notes []string) (lines, plain []string) {
	lines = []string{head}
	for _, c := range changes {
		lines = append(lines, "- "+c)
	}
	lines = append(lines, notes...)
	plain = make([]string, len(lines))
	for i, line := range lines {
		plain[i] = plainText(line)
	}
	return lines, plain
}

// pendingImport is an import waiting for its Import button.
type pendingImport struct {
	im      importer
	userID  snowflake.ID
	mod     modRights
	expires time.Time
	// changes and notes are what the preview showed.
	changes, notes []string
	// state is what another press of its buttons gets. The import is kept after a press, so the next
	// one doesn't look like an unknown import.
	state importState
}

// modRights are what let someone use the admin commands: Manage Messages, or roles or a channel the
// server's admins gave the commands to (Server Settings, Integrations).
type modRights struct {
	manage bool
	roles  []snowflake.ID
}

func modRightsOf(m *discord.ResolvedMember) modRights {
	if m == nil {
		return modRights{}
	}
	return modRights{
		manage: m.Permissions.Has(discord.PermissionManageMessages) || m.Permissions.Has(discord.PermissionAdministrator),
		roles:  m.RoleIDs,
	}
}

// keptBy reports whether someone who had r and now has now can still be taken for a mod. Discord
// checked them when they ran the command, but doesn't for its buttons. Someone without Manage
// Messages then was let in by the server's own rules, which a bot isn't told, so they need every
// role they had.
func (r modRights) keptBy(now modRights) bool {
	if now.manage {
		return true
	}
	return !r.manage && !slices.ContainsFunc(r.roles, func(id snowflake.ID) bool { return !slices.Contains(now.roles, id) })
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
		if now.After(v.expires) && v.state != importTaken {
			delete(p.m, k)
		}
	}
	p.m[id] = imp
	return id
}

// importState is whether a button of an import may act.
type importState int

const (
	importReady importState = iota
	// importTaken is an import with a press being handled.
	importTaken
	// importAnswered is one whose last press was handled, with a reply that has no buttons.
	importAnswered
	// importUnanswered is one that was saved, but the reply saying so couldn't be sent.
	importUnanswered
	// importGone is one that expired, isn't known, or is someone else's.
	importGone
)

// take returns the import with this ID if it's ready. Only one call gets it, however many run at
// once: the import is taken until leave.
func (p *pendingImports) take(id string, userID snowflake.ID, now time.Time) (pendingImport, importState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	imp, ok := p.m[id]
	switch {
	case !ok || imp.userID != userID:
		return pendingImport{}, importGone
	case imp.state != importReady:
		return pendingImport{}, imp.state
	case now.After(imp.expires):
		delete(p.m, id)
		return pendingImport{}, importGone
	}
	taken := imp
	taken.state = importTaken
	p.m[id] = taken
	return imp, importReady
}

// leave ends a take: the next press gets state. The file is dropped unless it can be imported again.
func (p *pendingImports) leave(id string, state importState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	imp := p.m[id]
	if state != importReady {
		imp = pendingImport{userID: imp.userID, expires: imp.expires}
	}
	imp.state = state
	p.m[id] = imp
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
	// A big export can take longer to build and upload than Discord waits for a reply.
	if err := e.DeferCreateMessage(true); err != nil {
		return err
	}
	server := guildID.String()
	if g, ok := e.Client().Caches.Guild(*guildID); ok {
		server = g.Name
	}
	m, err := exportMessage(e.Ctx, a.st, *guildID, server, e.SlashCommandInteractionData().Bool("data"), a.now(), a.dataKeys...)
	if err != nil {
		m = failureReply(a.log, "/"+adminCommandName+" export", guildID.String(), err)
	}
	_, err = e.UpdateInteractionResponse(discord.MessageUpdate{
		Content: &m.Content, Files: m.Files, Attachments: uploads(m.Files), AllowedMentions: noMentions(),
	})
	return err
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
	update := func(m discord.MessageUpdate) error {
		_, err := e.UpdateInteractionResponse(m)
		return err
	}
	content, err := a.fetch(e.Ctx, file.URL, maxDataFile)
	if err != nil {
		return update(importFailure(a.log, *guildID, err))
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
		return update(importFailure(a.log, *guildID, err))
	}
	if len(changes) == 0 {
		lines, plain := changeList(fmt.Sprintf("**%s** matches this server's %s. Nothing to import.", im.name, im.what()), nil, notes)
		return update(importReply(lines, plain, "", "import-notes.txt"))
	}
	id := a.pending.add(pendingImport{
		im: im, userID: e.User().ID, mod: modRightsOf(e.Member()), expires: now.Add(importTimeout),
		changes: changes, notes: notes,
	}, now)
	return update(importPreview(im.name, changes, notes, id))
}

// importPreview is the reply that shows what the pending import id would change, above its buttons.
func importPreview(name string, changes, notes []string, id string) discord.MessageUpdate {
	lines, plain := changeList(fmt.Sprintf("Importing **%s** would change:", name), changes, notes)
	m := importReply(lines, plain, "Press **Import** to save all of it, or **Cancel**.", "import-changes.txt")
	*m.Components = importButtons(id)
	return m
}

// importResult is the reply after p was imported, making changes.
func importResult(p pendingImport, changes, notes []string) discord.MessageUpdate {
	head := fmt.Sprintf("Imported **%s**:", p.im.name)
	if !slices.Equal(changes, p.changes) || !slices.Equal(notes, p.notes) {
		head = fmt.Sprintf("Imported **%s**. The server changed after the preview, so this is what it really changed:", p.im.name)
	}
	if len(changes) == 0 {
		changes = []string{"nothing changed"}
	}
	lines, plain := changeList(head, changes, notes)
	return importReply(lines, plain, "", "import-changes.txt")
}

// lateImportPress answers a press of a button of an import that isn't ready.
func lateImportPress(e *handler.ComponentEvent, state importState) error {
	say := fmt.Sprintf("This import has expired. Run `/%s import` again.", adminCommandName)
	switch state {
	case importTaken, importAnswered:
		// The press before this one writes the reply.
		return e.DeferUpdateMessage()
	case importUnanswered:
		say = "This import already ran. Import the file again to see what's left to change."
	}
	return e.UpdateMessage(importReply([]string{say}, nil, "", ""))
}

func (a admin) confirmImport(e *handler.ComponentEvent) error {
	now, id := a.now(), e.Vars["id"]
	p, state := a.pending.take(id, e.User().ID, now)
	if state != importReady {
		return lateImportPress(e, state)
	}
	// A reply that fails leaves the buttons there. Until the file is saved, Import then tries again.
	next := importReady
	defer func() { a.pending.leave(id, next) }()
	answered := func(err error) error {
		if err == nil {
			next = importAnswered
		}
		return err
	}
	if !p.mod.keptBy(modRightsOf(e.Member())) {
		return answered(e.UpdateMessage(importReply([]string{"Not imported, nothing changed: you're no longer allowed to import here."}, nil, "", "")))
	}
	// A big data file can take longer to save than Discord waits for a reply.
	if err := e.DeferUpdateMessage(); err != nil {
		return err
	}
	done := func(m discord.MessageUpdate) error {
		_, err := e.UpdateInteractionResponse(m)
		return err
	}
	changes, notes, err := p.im.apply(e.Ctx, now)
	if err != nil {
		return answered(done(importFailure(a.log, p.im.guildID, err)))
	}
	a.log.Info("imported a file",
		slog.String("kind", p.im.what()),
		slog.String("guild_id", p.im.guildID.String()),
		slog.String("user_id", e.User().ID.String()),
	)
	next = importUnanswered
	return answered(done(importResult(p, changes, notes)))
}

func (a admin) cancelImport(e *handler.ComponentEvent) error {
	id := e.Vars["id"]
	if _, state := a.pending.take(id, e.User().ID, a.now()); state != importReady {
		return lateImportPress(e, state)
	}
	next := importReady
	defer func() { a.pending.leave(id, next) }()
	if err := e.UpdateMessage(importReply([]string{"Not imported. Nothing changed."}, nil, "", "")); err != nil {
		return err
	}
	next = importAnswered
	return nil
}
