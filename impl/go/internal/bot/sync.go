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
	"maps"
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
//   - count and record events add up, once per Discord message;
//   - settings, pause, counts, dossier and raads events set one thing, and the newest version wins.
//     An event's version is its sync message's ID, then its place in the message;
//   - a state event, sent by /cia-admin sync push, makes the server exactly like the sender's.
//
// Dossiers here are the spec's opt-in ones (enlist.go). A bot without them skips record and dossier
// events and never pushes: a state event without files would delete them on every other bot.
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

// syncBatch is changes that go in the same messages: the messages counted and recorded, in order,
// then the things set, each once, in the order they first changed.
type syncBatch struct{ adds, sets []store.Change }

// syncer keeps one server in step with the other bots.
type syncer struct {
	st      *store.Store
	guild   snowflake.ID
	self    snowflake.ID
	peers   []snowflake.ID
	hasRole func(snowflake.ID) bool
	// hasSticker reports whether the server has a sticker; nil takes every sticker.
	hasSticker func(context.Context, snowflake.ID) bool
	// dossiers is whether this bot keeps the spec's opt-in dossiers.
	dossiers bool
	// send posts one sync message.
	send func(ctx context.Context, text string, body []byte) error
	log  *slog.Logger

	// mu guards the changes not sent yet.
	mu sync.Mutex
	// batch holds the changes since the last ones that had to go out first, which are in earlier.
	batch   syncBatch
	earlier []syncBatch
	// outbox are the messages built but not sent yet, oldest first: a failed send is tried
	// again first.
	outbox []syncMessage
	// unread are the messages this bot counted or recorded itself, until it reads its own event
	// for them in the sync channel.
	unread map[store.SeenMessage]bool

	// sending keeps one flush or push at a time, applying one sync message at a time, and building
	// one build at a time, so messages stay in order. Take them in that order, with the store's
	// Still before building, and mu last.
	sending  sync.Mutex
	applying sync.Mutex
	building sync.Mutex
}

// syncThing is what a change sets, as remembered with its version (spec section 13.4).
func syncThing(c store.Change) string {
	switch c.Kind {
	case store.ChangeCounts:
		return "counts:" + c.Tally
	case store.ChangeDossier, store.ChangeRaads:
		return string(c.Kind) + ":" + c.User.String()
	}
	return string(c.Kind)
}

// seenOf is how the store remembers the message of a count or record.
func seenOf(c store.Change) store.SeenMessage {
	if c.Kind == store.ChangeRecord {
		return store.SeenMessage{Kind: store.SeenRecord, Message: c.Record.Message}
	}
	return store.SeenMessage{Kind: store.SeenCount, Scope: c.Tally, Message: c.Message}
}

// neededBy reports whether add would do nothing on a bot that hasn't applied set yet: the settings
// may have made the tally counted for, and a file must be open before a message is recorded in it.
//
// Everything else must come after add, because its value, read when it is sent, includes add
// already. That goes for a dossier whose days are sent too.
func neededBy(set, add store.Change) bool {
	switch set.Kind {
	case store.ChangeSettings:
		return add.Kind == store.ChangeCount
	case store.ChangeDossier:
		return add.Kind == store.ChangeRecord && add.Record.User == set.User && !set.Days
	}
	return false
}

// changed is the store's listener (store.SetListener): it queues a change to the synced server.
func (s *syncer) changed(guildID snowflake.ID, c store.Change) {
	if guildID != s.guild {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := &s.batch
	if c.Kind == store.ChangeCount || c.Kind == store.ChangeRecord {
		// In a message, counts and records come first (spec section 13.3), so what this one needs
		// goes in a message before.
		var first, rest []store.Change
		for _, set := range b.sets {
			if neededBy(set, c) {
				first = append(first, set)
			} else {
				rest = append(rest, set)
			}
		}
		if len(first) > 0 {
			s.earlier = append(s.earlier, syncBatch{adds: b.adds, sets: first})
			s.batch = syncBatch{sets: rest}
		}
		b.adds = append(b.adds, c)
		if s.unread == nil {
			s.unread = map[store.SeenMessage]bool{}
		}
		s.unread[seenOf(c)] = true
		return
	}
	thing := syncThing(c)
	i := slices.IndexFunc(b.sets, func(o store.Change) bool { return syncThing(o) == thing })
	if i < 0 {
		b.sets = append(b.sets, c)
		return
	}
	// Once a file's days have to be sent, they do: someone who deleted their file and enlisted
	// again would otherwise get the deleted days back on the other bots.
	c.Days = c.Days || b.sets[i].Days
	b.sets[i] = c
}

// pending reports whether anything waits to be sent.
func (s *syncer) pending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.batch.adds) > 0 || len(s.batch.sets) > 0 || len(s.earlier) > 0 || len(s.outbox) > 0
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
			out[i] = dataCount{User: n.UserID.String(), Count: n.Count, Last: fileTime(n.Last)}
		}
		return map[string]any{"type": "counts", "tally": c.Tally, "counts": out}, true, nil
	case store.ChangeRecord:
		totals := c.Record.Totals
		totals.Add(store.EnlistTotals{}) // no nil maps: they'd be null, which the other bots refuse
		return map[string]any{
			"type":    "record",
			"user":    c.Record.User.String(),
			"message": c.Record.Message.String(),
			"day":     c.Record.Day,
			"totals":  totals,
		}, true, nil
	case store.ChangeDossier:
		e := map[string]any{"type": "dossier", "user": c.User.String(), "enlisted": nil}
		f, err := s.st.EnlistFile(ctx, s.guild, c.User)
		if errors.Is(err, store.ErrNotFound) {
			return e, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		e["enlisted"] = fileTime(f.Enlisted)
		if c.Days {
			e["days"] = dataFileOf(f, now).Days
		}
		return e, true, nil
	case store.ChangeRaads:
		e := map[string]any{"type": "raads", "user": c.User.String(), "score": nil}
		score, err := s.st.Raads(ctx, s.guild, c.User)
		if errors.Is(err, store.ErrNotFound) {
			return e, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		e["score"] = score
		return e, true, nil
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

// messages are the sync messages holding events, as few as fit.
func (s *syncer) messages(events []map[string]any) ([]syncMessage, error) {
	var out []syncMessage
	for chunk := range slices.Chunk(events, maxSyncEvents) {
		m, err := s.payload(chunk)
		if err != nil {
			return nil, err
		}
		switch {
		case len(m.body) <= maxSyncFile:
			out = append(out, m)
		case len(chunk) == 1:
			// The other bots would only ignore it.
			s.log.Error("sync: a change is too big to send, dropped",
				slog.Any("type", chunk[0]["type"]), slog.Int("bytes", len(m.body)))
		default:
			for half := range slices.Chunk(chunk, (len(chunk)+1)/2) {
				ms, err := s.messages(half)
				if err != nil {
					return nil, err
				}
				out = append(out, ms...)
			}
		}
	}
	return out, nil
}

// build turns the changes so far into messages to send (spec section 13.3). If a value can't be
// read, the changes stay queued for the next try.
func (s *syncer) build(ctx context.Context, now time.Time) error {
	s.building.Lock()
	defer s.building.Unlock()
	s.mu.Lock()
	batches := append(s.earlier, s.batch)
	s.earlier, s.batch = nil, syncBatch{}
	s.mu.Unlock()

	built, err := s.buildBatches(ctx, batches, now)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.earlier = append(batches, s.earlier...)
		return err
	}
	s.outbox = append(s.outbox, built...)
	return nil
}

func (s *syncer) buildBatches(ctx context.Context, batches []syncBatch, now time.Time) ([]syncMessage, error) {
	var built []syncMessage
	for _, b := range batches {
		var events []map[string]any
		for _, c := range slices.Concat(b.adds, b.sets) {
			e, ok, err := s.event(ctx, c, now)
			if err != nil {
				return nil, err
			}
			if ok {
				events = append(events, e)
			}
		}
		ms, err := s.messages(events)
		if err != nil {
			return nil, err
		}
		built = append(built, ms...)
	}
	return built, nil
}

// flush sends everything waiting, oldest first. It reports whether all of it went out; what
// didn't is tried again on the next flush.
func (s *syncer) flush(ctx context.Context, now time.Time) bool {
	s.sending.Lock()
	defer s.sending.Unlock()
	return s.flushLocked(ctx, now)
}

func (s *syncer) flushLocked(ctx context.Context, now time.Time) bool {
	if err := s.build(ctx, now); err != nil {
		s.log.Error("sync: build messages, trying again later", slog.Any("err", err))
		return false
	}
	return s.sendOutbox(ctx)
}

// sendOutbox sends the messages built already. Only call it with sending held.
func (s *syncer) sendOutbox(ctx context.Context) bool {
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

// push sends what's waiting, then a state event with everything this bot keeps for the server
// (spec section 13.5). Only call it with dossiers.
func (s *syncer) push(ctx context.Context, now time.Time) error {
	s.sending.Lock()
	defer s.sending.Unlock()
	state, err := s.snapshot(ctx, now)
	if err != nil {
		return err
	}
	// Only what was built with the snapshot: a change made since isn't in the state, so it must go
	// out after it, or the state would undo it on every bot.
	if !s.sendOutbox(ctx) {
		return errSyncUnsent
	}
	if err := s.send(ctx, state.text, state.body); err != nil {
		s.log.Error("sync: send a push", slog.Any("err", safeErr(err)))
		return errSyncUnsent
	}
	return nil
}

var errSyncUnsent = userErrorf("Not sent: the sync channel can't be written to right now. Try again in a minute.")

// snapshot builds the message of a push, and the messages for every change in it, which must go out
// before it: the other bots would count a message twice otherwise. Changes made from here on stay
// queued.
func (s *syncer) snapshot(ctx context.Context, now time.Time) (state syncMessage, err error) {
	// Nor may another bot's changes be applied halfway through it.
	s.applying.Lock()
	defer s.applying.Unlock()
	err = s.st.Still(func() error {
		if err := s.build(ctx, now); err != nil {
			return err
		}
		state, err = s.state(ctx, now)
		return err
	})
	return state, err
}

// markRead marks a count or record event as read from the channel.
func (s *syncer) markRead(m store.SeenMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.unread, m)
}

// unreadMessages are the messages this bot counted or recorded whose events it hasn't read yet.
func (s *syncer) unreadMessages() []store.SeenMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Keys(s.unread))
}

// state is the message of a push. Take it with snapshot.
func (s *syncer) state(ctx context.Context, now time.Time) (syncMessage, error) {
	settings, _, err := s.event(ctx, store.Change{Kind: store.ChangeSettings}, now)
	if err != nil {
		return syncMessage{}, err
	}
	data, err := dumpData(ctx, s.st, s.guild, now, dataDossiers)
	if err != nil {
		return syncMessage{}, err
	}
	m, err := s.payload([]map[string]any{{"type": "state", "settings": settings["file"], "data": json.RawMessage(data)}})
	if err != nil {
		return syncMessage{}, err
	}
	if len(data) > maxDataFile || len(m.body) > maxSyncFile {
		return syncMessage{}, userErrorf("Not sent: this server's data is over %d MB, more than the other bots take.", maxSyncFile/(1024*1024))
	}
	m.text = "CIABot sync: everything"
	return m, nil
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
		return s.set(ctx, "settings", v, now, func() error { return s.importSettings(ctx, file) })
	case "pause":
		r := &fileReader{}
		pause := r.pause(event["pause"])
		if len(r.problems) > 0 {
			return skipf("%s", strings.Join(r.problems, "; "))
		}
		return s.set(ctx, "pause", v, now, func() error {
			_, err := s.st.ImportData(ctx, s.guild, store.DataImport{Pause: pause})
			return err
		})
	case "counts":
		name, ok := event["tally"].(string)
		if !ok {
			return skipf("`tally` must be text")
		}
		r := &fileReader{lateTimes: true}
		var d dataFile
		d.counts = map[string][]store.TallyCount{}
		r.tallyCounts([]any{map[string]any{"name": name, "counts": event["counts"]}}, &d)
		if len(r.problems) > 0 {
			return skipf("%s", strings.Join(r.problems, "; "))
		}
		if err := s.hasTally(ctx, name); err != nil {
			return err
		}
		return s.set(ctx, "counts:"+name, v, now, func() error {
			_, err := s.st.ImportData(ctx, s.guild, store.DataImport{Counts: d.counts})
			return err
		})
	case "raads":
		return s.applyRaads(ctx, event, v, now)
	case "record", "dossier":
		switch {
		case !s.dossiers: // not kept here: skipped quietly
			return nil
		case kind == "record":
			return s.applyRecord(ctx, event, now)
		}
		return s.applyDossier(ctx, event, v, now)
	case "state":
		return s.applyState(ctx, event, v, now)
	}
	// Anything else is from a newer version of the spec: skipped quietly.
	return nil
}

// set applies an event that sets a thing, if it is newer than what was applied before, and
// remembers its version. A change of this bot's own that is still waiting comes later in the
// channel, so it is built now, with its own value rather than the one this sets.
func (s *syncer) set(ctx context.Context, thing string, v store.SyncVersion, now time.Time, apply func() error) error {
	newer, err := s.newer(ctx, thing, v)
	if err != nil || !newer {
		return err
	}
	return s.st.Still(func() error {
		if err := s.build(ctx, now); err != nil {
			return err
		}
		if err := apply(); err != nil {
			return err
		}
		return s.st.SetSyncVersion(ctx, s.guild, thing, v)
	})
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
	s.markRead(store.SeenMessage{Kind: store.SeenCount, Scope: name, Message: message})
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

// applyRaads sets or deletes one person's score. Scores stay out of logs, so a skipped event's
// reason never says what it was.
func (s *syncer) applyRaads(ctx context.Context, event map[string]any, v store.SyncVersion, now time.Time) error {
	user, ok := syncID(event["user"])
	if !ok {
		return skipf("`user` must be an ID, as text")
	}
	value, has := event["score"]
	score, isNumber := wholeNumber(value)
	if !has || value != nil && (!isNumber || score < 0 || score > store.MaxRaadsScore) {
		return skipf("`score` must be null or a whole number from 0 to %d", store.MaxRaadsScore)
	}
	return s.set(ctx, syncThing(store.Change{Kind: store.ChangeRaads, User: user}), v, now, func() error {
		if value != nil {
			return s.st.SetRaads(ctx, s.guild, user, int(score))
		}
		err := s.st.DeleteRaads(ctx, s.guild, user)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	})
}

func (s *syncer) applyRecord(ctx context.Context, event map[string]any, now time.Time) error {
	user, ok := syncID(event["user"])
	if !ok {
		return skipf("`user` must be an ID, as text")
	}
	message, ok := syncID(event["message"])
	if !ok {
		return skipf("`message` must be an ID, as text")
	}
	day, ok := wholeNumber(event["day"])
	if !ok || day < 0 {
		return skipf("`day` must be a whole number, at least 0")
	}
	r := &fileReader{}
	totals, ok := r.enlistTotals("totals", event["totals"])
	if !ok {
		return skipf("%s", strings.Join(r.problems, "; "))
	}
	s.markRead(store.SeenMessage{Kind: store.SeenRecord, Message: message})
	if message.Time().Before(now.Add(-syncRemember)) {
		return nil
	}
	_, err := s.st.RecordEnlisted(ctx, s.guild, store.EnlistRecord{User: user, Message: message, Day: day, Totals: totals}, now)
	return err
}

func (s *syncer) applyDossier(ctx context.Context, event map[string]any, v store.SyncVersion, now time.Time) error {
	user, ok := syncID(event["user"])
	if !ok {
		return skipf("`user` must be an ID, as text")
	}
	thing := syncThing(store.Change{Kind: store.ChangeDossier, User: user})
	enlisted, has := event["enlisted"]
	if has && enlisted == nil {
		return s.set(ctx, thing, v, now, func() error {
			_, err := s.st.DeleteEnlistFile(ctx, s.guild, user)
			return err
		})
	}
	r := &fileReader{lateTimes: true}
	at, ok := r.savedTime(enlisted)
	if !ok {
		return skipf("`enlisted` must be null or a time, in Unix seconds")
	}
	file := store.EnlistFile{User: user, Enlisted: at}
	if days, has := event["days"]; has {
		files := r.enlistFiles([]any{map[string]any{"user": event["user"], "enlisted": enlisted, "days": days}})
		if len(r.problems) > 0 {
			return skipf("%s", strings.Join(r.problems, "; "))
		}
		file = files[0]
		file.DropOldDays(now)
	}
	return s.set(ctx, thing, v, now, func() error { return s.st.SetEnlistFile(ctx, s.guild, file) })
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
// tallies, and its data, with the counts, dossiers and scores the data leaves out deleted.
//
// What this bot changed itself and hasn't read back yet comes after the state in the channel, so
// the state doesn't have it, and it has to survive. Values set are built now, before the state
// replaces them, and set again when read back. Messages counted or recorded are forgotten, so they
// add up again when read back, as they do on the other bots.
func (s *syncer) applyState(ctx context.Context, event map[string]any, v store.SyncVersion, now time.Time) error {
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
	var extra []dataKey
	if s.dossiers {
		extra = []dataKey{dataDossiers}
	}
	data, err := (&fileReader{lateTimes: true}).dataFile(encoded, extra...)
	if err != nil {
		return skipf("`data`: %v", err)
	}
	for _, f := range data.files {
		f.DropOldDays(now)
	}
	return s.st.Still(func() error {
		if err := s.build(ctx, now); err != nil {
			return err
		}
		return syncSettingsError(s.st.ApplySyncState(ctx, s.guild, v, s.settingsChange(file),
			store.DataImport{
				Pause: data.pause, Counts: data.counts, Raads: data.raads, Files: data.files,
				Exact: true, ExactFiles: s.dossiers,
			}, s.unreadMessages()))
	})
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
