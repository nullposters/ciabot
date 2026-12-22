package bot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// Sync with other bots in a shared server (spec section 13). Each bot, run by its own operator,
// posts its changes to the shared server's records as sync.json attachments in a private sync
// channel, and applies every sync message from itself and its peers:
//
//   - count events add up, once per Discord message;
//   - settings, pause and counts events set one thing, and the newest version wins. An event's
//     version is its sync message's ID, then its place in the message;
//   - a state event, sent by another bot's /cia-admin sync push, makes this server exactly like
//     the sender's.
//
// This bot keeps no dossiers as spec section 10 describes them, and doesn't sync its RAADS-R
// scores yet, so it applies none of the record, dossier and raads events, and never sends a state event: one
// without them would delete them on every other bot.
//
// The syncer knows nothing about Discord: syncrun.go reads and sends the messages.

const (
	syncKind     = "ciabot_sync"
	syncFormat   = 1
	syncFileName = "sync.json"
	// maxSyncFile is the largest sync.json a bot sends or reads.
	maxSyncFile = maxDataFile
	// maxSyncEvents is the most events in one sync message.
	maxSyncEvents = 1000
	// syncRemember is how long counted messages are remembered; events for older messages do
	// nothing (spec section 13.4).
	syncRemember = 14 * 24 * time.Hour
)

// syncScore is a candidate's score for a message (spec section 13.6): the first 8 bytes of the
// SHA-256 of "<message ID>:<user ID>", big-endian.
func syncScore(message, user snowflake.ID) uint64 {
	sum := sha256.Sum256([]byte(message.String() + ":" + user.String()))
	return binary.BigEndian.Uint64(sum[:8])
}

// actingBot picks the bot that acts on a message (spec section 13.6): the candidate with the
// highest score, the lower user ID on a tie. ok is false with no candidates.
func actingBot(message snowflake.ID, candidates []snowflake.ID) (bot snowflake.ID, ok bool) {
	var best uint64
	for _, c := range candidates {
		score := syncScore(message, c)
		if !ok || score > best || (score == best && c < bot) {
			bot, best, ok = c, score, true
		}
	}
	return bot, ok
}

// syncMessage is one message to send in the sync channel.
type syncMessage struct {
	text string
	body []byte
}

// syncer keeps one server in step with the other bots.
type syncer struct {
	st      *store.Store
	guild   snowflake.ID
	self    snowflake.ID
	peers   []snowflake.ID
	hasRole func(snowflake.ID) bool
	// hasSticker reports whether the server has a sticker; nil takes every sticker.
	hasSticker func(context.Context, snowflake.ID) bool
	// send posts one sync message.
	send func(ctx context.Context, text string, body []byte) error
	log  *slog.Logger

	// mu guards the changes not sent yet.
	mu sync.Mutex
	// adds are the messages counted, in order; sets the things set, each once, oldest first.
	adds []store.Change
	sets []store.Change
	// outbox are the messages built but not sent yet, oldest first: a failed send is tried
	// again first.
	outbox []syncMessage

	// sending keeps one flush at a time, and applying one sync message at a time.
	sending  sync.Mutex
	applying sync.Mutex
}

// syncThing is what a change sets, as remembered with its version (spec section 13.4).
func syncThing(c store.Change) string {
	if c.Kind == store.ChangeCounts {
		return "counts:" + c.Tally
	}
	return string(c.Kind)
}

// changed is the store's listener (store.SetListener): it queues a change to the synced server.
func (s *syncer) changed(guildID snowflake.ID, c store.Change) {
	if guildID != s.guild {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Kind == store.ChangeCount {
		s.adds = append(s.adds, c)
		return
	}
	thing := syncThing(c)
	s.sets = slices.DeleteFunc(s.sets, func(o store.Change) bool { return syncThing(o) == thing })
	s.sets = append(s.sets, c)
}

// pending reports whether anything waits to be sent.
func (s *syncer) pending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.adds) > 0 || len(s.sets) > 0 || len(s.outbox) > 0
}

// pauseValue is a pause as data files and sync events write it: nil, "forever", or Unix seconds.
func pauseValue(s store.Settings, now time.Time) any {
	switch {
	case s.PausedForever:
		return "forever"
	case s.Paused(now):
		return s.PausedUntil.Unix()
	}
	return nil
}

// event is the event for a change, with the value the thing has now. ok is false for a change
// that needs no event.
func (s *syncer) event(ctx context.Context, c store.Change, now time.Time) (event map[string]any, ok bool, err error) {
	switch c.Kind {
	case store.ChangeCount:
		return map[string]any{
			"type":    "count",
			"tally":   c.Tally,
			"user":    c.User.String(),
			"message": c.Message.String(),
			"at":      c.At.Unix(),
		}, true, nil
	case store.ChangeSettings:
		settings, err := s.st.Settings(ctx, s.guild)
		if err != nil {
			return nil, false, err
		}
		tallies, err := s.st.Tallies(ctx, s.guild)
		if err != nil {
			return nil, false, err
		}
		file, err := dumpSettings(settings, tallies, "")
		if err != nil {
			return nil, false, err
		}
		return map[string]any{"type": "settings", "file": string(file)}, true, nil
	case store.ChangePause:
		settings, err := s.st.Settings(ctx, s.guild)
		if err != nil {
			return nil, false, err
		}
		return map[string]any{"type": "pause", "pause": pauseValue(settings, now)}, true, nil
	case store.ChangeCounts:
		counts, err := s.st.TallyCounts(ctx, s.guild, c.Tally)
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, nil // deleted: the settings say so
		}
		if err != nil {
			return nil, false, err
		}
		out := make([]dataCount, len(counts))
		for i, n := range counts {
			out[i] = dataCount{User: n.UserID.String(), Count: n.Count, Last: n.Last.Unix()}
		}
		return map[string]any{"type": "counts", "tally": c.Tally, "counts": out}, true, nil
	}
	return nil, false, nil
}

// payload is a sync message holding events.
func (s *syncer) payload(events []map[string]any) (syncMessage, error) {
	body, err := json.Marshal(map[string]any{syncKind: syncFormat, "server": s.guild.String(), "events": events})
	if err != nil {
		return syncMessage{}, err
	}
	text := fmt.Sprintf("CIABot sync: %d changes", len(events))
	if len(events) == 1 {
		text = "CIABot sync: 1 change"
	}
	return syncMessage{text: text, body: body}, nil
}

// build turns the changes so far into messages to send: counted messages first, then the things
// set (spec section 13.3). If a value can't be read, the changes stay queued for the next try.
func (s *syncer) build(ctx context.Context, now time.Time) error {
	s.mu.Lock()
	adds, sets := s.adds, s.sets
	s.adds, s.sets = nil, nil
	s.mu.Unlock()

	requeue := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.adds = append(adds, s.adds...)
		// A thing set again meanwhile keeps its newer place.
		kept := slices.DeleteFunc(sets, func(c store.Change) bool {
			return slices.ContainsFunc(s.sets, func(o store.Change) bool { return syncThing(o) == syncThing(c) })
		})
		s.sets = append(kept, s.sets...)
	}

	var events []map[string]any
	for _, c := range slices.Concat(adds, sets) {
		e, ok, err := s.event(ctx, c, now)
		if err != nil {
			requeue()
			return err
		}
		if ok {
			events = append(events, e)
		}
	}
	var built []syncMessage
	for chunk := range slices.Chunk(events, maxSyncEvents) {
		m, err := s.payload(chunk)
		if err != nil {
			requeue()
			return err
		}
		if len(m.body) > maxSyncFile {
			// Nothing this bot sends comes near the limit; sending it would only be ignored.
			s.log.Error("sync: a message would be too big to send, dropped", slog.Int("bytes", len(m.body)))
			continue
		}
		built = append(built, m)
	}
	s.mu.Lock()
	s.outbox = append(s.outbox, built...)
	s.mu.Unlock()
	return nil
}

// flush sends everything waiting, oldest first. It reports whether all of it went out; what
// didn't is tried again on the next flush.
func (s *syncer) flush(ctx context.Context, now time.Time) bool {
	s.sending.Lock()
	defer s.sending.Unlock()
	if err := s.build(ctx, now); err != nil {
		s.log.Error("sync: build messages, trying again later", slog.Any("err", err))
		return false
	}
	for {
		s.mu.Lock()
		if len(s.outbox) == 0 {
			s.mu.Unlock()
			return true
		}
		m := s.outbox[0]
		s.mu.Unlock()
		if err := s.send(ctx, m.text, m.body); err != nil {
			s.log.Error("sync: send a message, trying again later", slog.Any("err", safeErr(err)))
			return false
		}
		s.mu.Lock()
		s.outbox = s.outbox[1:]
		s.mu.Unlock()
	}
}

// accepts reports whether sync messages from this author are applied: this bot's own and its
// peers'.
func (s *syncer) accepts(author snowflake.ID) bool {
	return author == s.self || slices.Contains(s.peers, author)
}

// read returns the events of a sync.json for this server. ok is false for anything else: too big,
// not JSON, another format or another server.
func (s *syncer) read(data []byte) (events []any, ok bool) {
	if len(data) > maxSyncFile {
		return nil, false
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	obj, _ := raw.(map[string]any)
	if format, isNumber := wholeNumber(obj[syncKind]); !isNumber || format != syncFormat {
		return nil, false
	}
	if server, _ := obj["server"].(string); server != s.guild.String() {
		return nil, false
	}
	events, ok = obj["events"].([]any)
	return events, ok
}

// syncSkip is why an event was skipped: it is invalid, or names a tally the server doesn't have.
// The rest of its message still applies.
type syncSkip struct{ why string }

func (e syncSkip) Error() string { return e.why }

func skipf(format string, args ...any) error { return syncSkip{fmt.Sprintf(format, args...)} }

// apply applies a sync message once: its events in order, skipping the ones that are wrong. An
// error means the store failed; the message isn't remembered then, and applying it again is
// safe.
func (s *syncer) apply(ctx context.Context, messageID snowflake.ID, events []any, now time.Time) error {
	s.applying.Lock()
	defer s.applying.Unlock()
	// What sync applies is never sent again (spec section 13.3).
	ctx = store.Quiet(ctx)
	seen, err := s.st.Seen(ctx, s.guild, store.SeenSync, "", messageID)
	if err != nil || seen {
		return err
	}
	for i, event := range events {
		err := s.applyEvent(ctx, event, store.SyncVersion{Message: messageID, Position: i}, now)
		var skip syncSkip
		switch {
		case errors.As(err, &skip):
			s.log.Warn("sync: skipped an event",
				slog.String("message_id", messageID.String()), slog.Int("position", i), slog.String("why", skip.why))
		case err != nil:
			return fmt.Errorf("event %d of sync message %s: %w", i, messageID, err)
		}
	}
	return s.st.Remember(ctx, s.guild, store.SeenSync, "", messageID)
}

// newer reports whether an event with version v applies to a thing: it must be newer than the
// last one applied to it, and than the last state event.
func (s *syncer) newer(ctx context.Context, thing string, v store.SyncVersion) (bool, error) {
	for _, t := range []string{thing, store.SyncFloor} {
		known, ok, err := s.st.SyncVersionOf(ctx, s.guild, t)
		if err != nil {
			return false, err
		}
		if ok && !v.After(known) {
			return false, nil
		}
	}
	return true, nil
}

func (s *syncer) applyEvent(ctx context.Context, raw any, v store.SyncVersion, now time.Time) error {
	event, ok := raw.(map[string]any)
	if !ok {
		return skipf("an event must be an object")
	}
	kind, _ := event["type"].(string)
	switch kind {
	case "count":
		return s.applyCount(ctx, event, now)
	case "settings":
		file, err := s.settingsFile(ctx, event["file"], "file")
		if err != nil {
			return err
		}
		return s.set(ctx, "settings", v, func() error { return s.importSettings(ctx, file) })
	case "pause":
		r := &fileReader{}
		pause := r.pause(event["pause"])
		if len(r.problems) > 0 {
			return skipf("%s", strings.Join(r.problems, "; "))
		}
		return s.set(ctx, "pause", v, func() error {
			_, err := s.st.ImportData(ctx, s.guild, store.DataImport{Pause: pause})
			return err
		})
	case "counts":
		name, ok := event["tally"].(string)
		if !ok {
			return skipf("`tally` must be text")
		}
		r := &fileReader{}
		var d dataFile
		d.counts = map[string][]store.TallyCount{}
		r.tallyCounts([]any{map[string]any{"name": name, "counts": event["counts"]}}, &d)
		if len(r.problems) > 0 {
			return skipf("%s", strings.Join(r.problems, "; "))
		}
		if err := s.hasTally(ctx, name); err != nil {
			return err
		}
		return s.set(ctx, "counts:"+name, v, func() error {
			_, err := s.st.ImportData(ctx, s.guild, store.DataImport{Counts: d.counts})
			return err
		})
	case "state":
		return s.applyState(ctx, event, v)
	}
	// record, dossier and raads: this bot doesn't sync those. Anything else is from a newer version
	// of the spec. Both are skipped quietly.
	return nil
}

// set applies an event that sets a thing, if it is newer than what was applied before, and
// remembers its version.
func (s *syncer) set(ctx context.Context, thing string, v store.SyncVersion, apply func() error) error {
	newer, err := s.newer(ctx, thing, v)
	if err != nil || !newer {
		return err
	}
	if err := apply(); err != nil {
		return err
	}
	return s.st.SetSyncVersion(ctx, s.guild, thing, v)
}

// hasTally returns a syncSkip if the server has no tally by that name.
func (s *syncer) hasTally(ctx context.Context, name string) error {
	_, err := s.st.Tally(ctx, s.guild, name)
	if errors.Is(err, store.ErrNotFound) {
		return skipf("this server has no tally %s", name)
	}
	return err
}

func (s *syncer) applyCount(ctx context.Context, event map[string]any, now time.Time) error {
	name, ok := event["tally"].(string)
	if !ok {
		return skipf("`tally` must be text")
	}
	user, ok := syncID(event["user"])
	if !ok {
		return skipf("`user` must be an ID, as text")
	}
	message, ok := syncID(event["message"])
	if !ok {
		return skipf("`message` must be an ID, as text")
	}
	at, ok := unixTime(event["at"])
	if !ok {
		return skipf("`at` must be a time, in Unix seconds")
	}
	if err := s.hasTally(ctx, name); err != nil {
		return err
	}
	if message.Time().Before(now.Add(-syncRemember)) {
		return nil
	}
	_, err := s.st.AddCount(ctx, s.guild, name, user, at, message)
	if errors.Is(err, store.ErrNotFound) {
		return skipf("this server has no tally %s", name)
	}
	return err
}

// settingsFile reads an event's settings file and checks that this bot would import it. What it
// returns is applied later against the settings as they are then.
func (s *syncer) settingsFile(ctx context.Context, v any, key string) (map[string]any, error) {
	text, ok := v.(string)
	if !ok {
		return nil, skipf("`%s` must be a settings file, as text", key)
	}
	raw, err := readSettingsFile([]byte(text))
	if err != nil {
		return nil, skipf("`%s`: %v", key, err)
	}
	settings, err := s.st.Settings(ctx, s.guild)
	if err != nil {
		return nil, err
	}
	tallies, err := s.st.Tallies(ctx, s.guild)
	if err != nil {
		return nil, err
	}
	if _, err := loadSettingsFile(raw, settings, tallies); err != nil {
		return nil, skipf("`%s`: %v", key, err)
	}
	// Here rather than in settingsChange, which runs in a transaction: this asks Discord.
	if id, _ := raw["tracking_sticker"].(int64); id != 0 && s.hasSticker != nil && !s.hasSticker(ctx, snowflake.ID(id)) {
		raw["tracking_sticker"] = int64(0)
	}
	return raw, nil
}

// importSettings imports a settings file as /cia-admin import would, except that the server's
// tallies become exactly the file's: a file without tallies leaves none (spec section 13.4).
func (s *syncer) importSettings(ctx context.Context, raw map[string]any) error {
	return syncSettingsError(s.st.ImportSettings(ctx, s.guild, s.settingsChange(raw)))
}

func (s *syncer) settingsChange(raw map[string]any) func(*store.Settings, *[]store.Tally) error {
	return func(cur *store.Settings, tallies *[]store.Tally) error {
		loaded, err := loadSettingsFile(raw, *cur, *tallies)
		if err != nil {
			return err
		}
		if _, ok := raw["exclusions"]; ok {
			filterExclusionRoles(&loaded.settings, s.guild, s.hasRole)
		}
		*cur = loaded.settings
		*tallies = nil
		if loaded.hasTallies {
			*tallies = loaded.tallies
		}
		return nil
	}
}

func syncSettingsError(err error) error {
	var problems fileProblems
	if errors.As(err, &problems) || errors.Is(err, store.ErrTooManyTallies) || errors.Is(err, store.ErrExists) {
		return skipf("settings file: %v", err)
	}
	return err
}

// applyState makes the server exactly like the sender's (spec section 13.5): its settings and
// tallies, its pause, and its counts, with the counts of tallies the data leaves out cleared.
func (s *syncer) applyState(ctx context.Context, event map[string]any, v store.SyncVersion) error {
	newer, err := s.newer(ctx, store.SyncFloor, v)
	if err != nil || !newer {
		return err
	}
	file, err := s.settingsFile(ctx, event["settings"], "settings")
	if err != nil {
		return err
	}
	obj, ok := event["data"].(map[string]any)
	if !ok {
		return skipf("`data` must be a data file, as an object")
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return skipf("`data`: %v", err)
	}
	data, err := loadDataFile(encoded)
	if err != nil {
		return skipf("`data`: %v", err)
	}
	return syncSettingsError(s.st.ApplySyncState(ctx, s.guild, v, s.settingsChange(file),
		store.DataImport{Pause: data.pause, Counts: data.counts, Exact: true}))
}

// syncID is a Discord ID written as a decimal string: not zero, and small enough to store.
func syncID(v any) (snowflake.ID, bool) {
	s, ok := v.(string)
	if !ok || s == "" || strings.TrimLeft(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 63)
	if err != nil || n == 0 {
		return 0, false
	}
	return snowflake.ID(n), true
}
