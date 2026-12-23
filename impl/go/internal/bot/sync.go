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
// What keeps the bots the same. Call the records a bot would have from the channel alone, reading it
// in order with no changes of its own, the channel's records. They are equal on every bot that has
// read as far. This bot's own changes are first queued, then sent, then read back:
//
//  1. Its records are always the channel's, as far as it has read, with its own changes that it
//     hasn't read back on top, sent ones first, in order. So an older event, this bot's own too,
//     never replaces a newer change, and with everything read back every bot holds the same. One
//     exception: if two bots record the same message with different totals, each keeps its own,
//     because an event for a message already recorded does nothing.
//  2. A message is remembered as counted if the channel's records count it, or if it counts in this
//     bot's own changes on top. If what holds it is replaced before it in that order, it is
//     forgotten and added again.
//  3. The value of a thing set is read when it is sent, while nothing changes, and every message
//     counted in it has its event earlier in the channel. A change that can't be sent goes back
//     in the queue without its value.
//  4. Which tallies and dossiers the channel's records have is kept apart from this bot's own
//     (syncKnown): a count for a tally only this bot has made or deleted does here what it does
//     on the others.
//
// This file queues and sends, and syncapply.go applies. The syncer knows nothing about Discord:
// syncrun.go reads and sends the messages.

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

// syncEvent is the event for a change, with the value the thing has when it is made. event is nil
// for a change that needs none now, but may if its message can't be sent and is made again.
type syncEvent struct {
	change store.Change
	event  map[string]any
}

// syncMessage is one message to send in the sync channel, and the changes in it.
type syncMessage struct {
	text    string
	body    []byte
	changes []store.Change
}

// syncSet is a queued change that sets a thing.
type syncSet struct {
	store.Change
	// opened is set once the opening of a dossier whose days are queued went to an earlier batch.
	opened bool
}

// syncBatch is changes that go in the same messages: the messages counted and recorded, in order,
// then the things set, each once, in the order they first changed.
type syncBatch struct {
	adds []store.Change
	sets []syncSet
}

func (b syncBatch) empty() bool { return len(b.adds) == 0 && len(b.sets) == 0 }

// sentSyncMessage is a message this bot sent and hasn't read back.
type sentSyncMessage struct {
	id     snowflake.ID
	events []any
}

// syncKnown is which tallies and dossiers the channel's records have.
type syncKnown struct {
	tallies map[string]bool
	files   map[snowflake.ID]bool
}

func (k syncKnown) clone() syncKnown {
	return syncKnown{tallies: maps.Clone(k.tallies), files: maps.Clone(k.files)}
}

// syncer keeps one server in step with the other bots.
type syncer struct {
	st    *store.Store
	guild snowflake.ID
	self  snowflake.ID
	peers []snowflake.ID
	// hasRole and hasChannel report whether the server has a role or channel; nil takes them all.
	hasRole    func(snowflake.ID) bool
	hasChannel func(snowflake.ID) bool
	// hasSticker reports whether the server has a sticker; nil takes every sticker.
	hasSticker func(context.Context, snowflake.ID) bool
	// dossiers is whether this bot keeps the spec's opt-in dossiers.
	dossiers bool
	// send posts one sync message, and returns its ID.
	send func(ctx context.Context, text string, body []byte) (snowflake.ID, error)
	log  *slog.Logger

	// turn keeps one flush, push or sync message applied at a time. Take it first, then the store's
	// Still, then mu.
	turn sync.Mutex
	// sent are the messages sent and not read back yet, oldest first. turn guards it.
	sent []sentSyncMessage
	// known is nil until start. turn guards it.
	known *syncKnown

	// mu guards the changes below.
	mu sync.Mutex
	// batch holds the queued changes since the last ones that had to go out first, which are in
	// earlier.
	batch   syncBatch
	earlier []syncBatch
	// unread are the messages this bot counted or recorded itself that the channel's records don't
	// count yet.
	unread map[store.SeenMessage]bool
}

// start notes what the records hold before anything is read. Call it while nothing changes, and
// before this bot changes anything itself.
func (s *syncer) start(ctx context.Context) error {
	held, err := s.st.SyncHolders(ctx)
	if err != nil {
		return err
	}
	s.startFrom(held)
	return nil
}

func (s *syncer) startFrom(held map[snowflake.ID]store.SyncHolders) {
	known := syncKnown{tallies: map[string]bool{}, files: map[snowflake.ID]bool{}}
	maps.Copy(known.tallies, held[s.guild].Tallies)
	if !held[s.guild].SetUp {
		// Every bot begins with these, so none of them tells the others.
		for _, t := range store.DefaultTallies() {
			known.tallies[t.Name] = true
		}
	}
	if s.dossiers {
		maps.Copy(known.files, held[s.guild].Files)
	}
	s.known = &known
}

// unsettled is how many messages this bot sent and hasn't read back.
func (s *syncer) unsettled() int {
	s.turn.Lock()
	defer s.turn.Unlock()
	return len(s.sent)
}

// oldestUnread is the oldest message this bot counted that the channel's records don't count yet,
// or the given one if that is older.
func (s *syncer) oldestUnread(before snowflake.ID) snowflake.ID {
	s.mu.Lock()
	defer s.mu.Unlock()
	for m := range s.unread {
		before = min(before, m.Message)
	}
	return before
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
// already (valueCounts).
func neededBy(set, add store.Change) bool {
	switch set.Kind {
	case store.ChangeSettings:
		return add.Kind == store.ChangeCount
	case store.ChangeDossier:
		return add.Kind == store.ChangeRecord && add.Record.User == set.User && !set.Days
	}
	return false
}

// valueCounts reports whether the value a change sets includes messages counted or recorded.
func valueCounts(c store.Change) bool {
	return c.Kind == store.ChangeCounts || c.Kind == store.ChangeDossier && c.Days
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
		var first, rest []syncSet
		for _, set := range b.sets {
			switch {
			case neededBy(set.Change, c):
				first = append(first, set)
				continue
			case c.Kind == store.ChangeRecord && set.Kind == store.ChangeDossier && set.User == c.Record.User && !set.opened:
				// The days come after the record, but the file has to be open before it.
				first = append(first, syncSet{Change: store.Change{Kind: set.Kind, User: set.User}})
				set.opened = true
			}
			rest = append(rest, set)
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
	i := slices.IndexFunc(b.sets, func(o syncSet) bool { return syncThing(o.Change) == thing })
	if i < 0 {
		b.sets = append(b.sets, syncSet{Change: c})
		return
	}
	// Once a file's days have to be sent, they do: someone who deleted their file and enlisted
	// again would otherwise get the deleted days back on the other bots.
	c.Days = c.Days || b.sets[i].Days
	b.sets[i] = syncSet{Change: c}
}

// requeue puts back the changes of messages that couldn't be sent, before what was queued since.
func (s *syncer) requeue(unsent []syncMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var back []syncBatch
	var late []syncSet
	opened := map[snowflake.ID]bool{} // whose dossier back opens already
	for _, m := range unsent {
		var b syncBatch
		for _, c := range m.changes {
			switch {
			case c.Kind == store.ChangeCount || c.Kind == store.ChangeRecord:
				b.adds = append(b.adds, c)
			case valueCounts(c):
				// Its value is read again, with the messages counted since in it, so it has to come
				// after them now.
				late = append(late, syncSet{Change: c, opened: true})
				if c.Kind == store.ChangeDossier && !opened[c.User] {
					opened[c.User] = true
					c.Days = false
					b.sets = append(b.sets, syncSet{Change: c})
				}
			default:
				if c.Kind == store.ChangeDossier {
					opened[c.User] = true
				}
				b.sets = append(b.sets, syncSet{Change: c})
			}
		}
		if !b.empty() {
			back = append(back, b)
		}
	}
	s.earlier = append(back, s.earlier...)
	for _, set := range slices.Backward(late) {
		thing := syncThing(set.Change)
		i := slices.IndexFunc(s.batch.sets, func(o syncSet) bool { return syncThing(o.Change) == thing })
		if i < 0 {
			s.batch.sets = slices.Insert(s.batch.sets, 0, set)
			continue
		}
		s.batch.sets[i].Days = s.batch.sets[i].Days || set.Days
		s.batch.sets[i].opened = true
	}
}

// queued are the batches waiting to be sent, oldest first.
func (s *syncer) queued() []syncBatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.earlier)
	if !s.batch.empty() {
		out = append(out, s.batch)
	}
	return out
}

// pending reports whether anything waits to be sent.
func (s *syncer) pending() bool { return len(s.queued()) > 0 }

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

// event is the event for a change, with the value the thing has now, or nil for a change that needs
// no event.
func (s *syncer) event(ctx context.Context, c store.Change, now time.Time) (map[string]any, error) {
	switch c.Kind {
	case store.ChangeCount:
		return map[string]any{
			"type":    "count",
			"tally":   c.Tally,
			"user":    c.User.String(),
			"message": c.Message.String(),
			"at":      c.At.Unix(),
		}, nil
	case store.ChangeSettings:
		settings, err := s.st.Settings(ctx, s.guild)
		if err != nil {
			return nil, err
		}
		tallies, err := s.st.Tallies(ctx, s.guild)
		if err != nil {
			return nil, err
		}
		file, err := dumpSettings(settings, tallies, "")
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "settings", "file": string(file)}, nil
	case store.ChangePause:
		settings, err := s.st.Settings(ctx, s.guild)
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "pause", "pause": pauseValue(settings, now)}, nil
	case store.ChangeCounts:
		counts, err := s.st.TallyCounts(ctx, s.guild, c.Tally)
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil // deleted: the settings say so
		}
		if err != nil {
			return nil, err
		}
		out := make([]dataCount, len(counts))
		for i, n := range counts {
			out[i] = dataCount{User: n.UserID.String(), Count: n.Count, Last: fileTime(n.Last)}
		}
		return map[string]any{"type": "counts", "tally": c.Tally, "counts": out}, nil
	case store.ChangeRecord:
		totals := c.Record.Totals
		totals.Add(store.EnlistTotals{}) // no nil maps: they'd be null, which the other bots refuse
		return map[string]any{
			"type":    "record",
			"user":    c.Record.User.String(),
			"message": c.Record.Message.String(),
			"day":     c.Record.Day,
			"totals":  totals,
		}, nil
	case store.ChangeDossier:
		e := map[string]any{"type": "dossier", "user": c.User.String(), "enlisted": nil}
		f, err := s.st.EnlistFile(ctx, s.guild, c.User)
		if errors.Is(err, store.ErrNotFound) {
			return e, nil
		}
		if err != nil {
			return nil, err
		}
		e["enlisted"] = fileTime(f.Enlisted)
		if c.Days {
			e["days"] = dataFileOf(f, now).Days
		}
		return e, nil
	case store.ChangeRaads:
		e := map[string]any{"type": "raads", "user": c.User.String(), "score": nil}
		score, err := s.st.Raads(ctx, s.guild, c.User)
		if errors.Is(err, store.ErrNotFound) {
			return e, nil
		}
		if err != nil {
			return nil, err
		}
		e["score"] = score
		return e, nil
	}
	return nil, nil
}

// payload is a sync message holding events, without a body if no change in it needs one.
func (s *syncer) payload(events []syncEvent) (syncMessage, error) {
	raw := []map[string]any{}
	changes := make([]store.Change, len(events))
	for i, e := range events {
		changes[i] = e.change
		if e.event != nil {
			raw = append(raw, e.event)
		}
	}
	if len(raw) == 0 {
		return syncMessage{changes: changes}, nil
	}
	body, err := json.Marshal(map[string]any{syncKind: syncFormat, "server": s.guild.String(), "events": raw})
	if err != nil {
		return syncMessage{}, err
	}
	text := fmt.Sprintf("CIABot sync: %d changes", len(raw))
	if len(raw) == 1 {
		text = "CIABot sync: 1 change"
	}
	return syncMessage{text: text, body: body, changes: changes}, nil
}

// messages are the sync messages holding events, as few as fit.
func (s *syncer) messages(events []syncEvent) ([]syncMessage, error) {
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
				slog.Any("type", chunk[0].event["type"]), slog.Int("bytes", len(m.body)))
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

// remade puts queued settings in a message before the counts they would otherwise follow, when the
// channel's records lack a tally counted for: another bot's settings deleted it, and these make it
// again. Their value is the same wherever they go.
func remade(batches [][]syncEvent, known syncKnown) [][]syncEvent {
	lacking := false
	for i, b := range batches {
		for j, e := range b {
			switch {
			case e.change.Kind == store.ChangeCount && !known.tallies[e.change.Tally]:
				lacking = true
			case e.change.Kind == store.ChangeSettings && !lacking:
				return batches
			case e.change.Kind == store.ChangeSettings:
				out := slices.Insert(slices.Clone(batches), 0, []syncEvent{e})
				out[i+1] = slices.Delete(slices.Clone(b), j, j+1)
				return out
			}
		}
	}
	return batches
}

// events are the events for the queued changes, a list for each batch, with the values things have
// now. Call it only while nothing changes, or a message could be in a value and in an event after it.
func (s *syncer) events(ctx context.Context, now time.Time) ([][]syncEvent, error) {
	var out [][]syncEvent
	for _, b := range s.queued() {
		changes := b.adds[:len(b.adds):len(b.adds)]
		// The settings first: they make the tallies the counts are for.
		for _, settings := range []bool{true, false} {
			for _, set := range b.sets {
				if (set.Kind == store.ChangeSettings) == settings {
					changes = append(changes, set.Change)
				}
			}
		}
		var events []syncEvent
		for _, c := range changes {
			e, err := s.event(ctx, c, now)
			if err != nil {
				return nil, err
			}
			events = append(events, syncEvent{change: c, event: e})
		}
		out = append(out, events)
	}
	return out, nil
}

// take empties the queue into messages to send (spec section 13.3), then runs also, if not nil,
// before anything else can change. If either fails, the queue stays as it was.
func (s *syncer) take(ctx context.Context, now time.Time, also func() error) ([]syncMessage, error) {
	var out []syncMessage
	err := s.st.Still(func() error {
		batches, err := s.events(ctx, now)
		if err != nil {
			return err
		}
		if s.known != nil {
			batches = remade(batches, *s.known)
		}
		for _, events := range batches {
			ms, err := s.messages(events)
			if err != nil {
				return err
			}
			out = append(out, ms...)
		}
		if also != nil {
			if err := also(); err != nil {
				return err
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.earlier, s.batch = nil, syncBatch{}
		return nil
	})
	return out, err
}

// flush sends everything queued, oldest first. It reports whether all of it went out; what didn't
// is tried again on the next flush.
func (s *syncer) flush(ctx context.Context, now time.Time) bool {
	s.turn.Lock()
	defer s.turn.Unlock()
	ms, err := s.take(ctx, now, nil)
	if err != nil {
		s.log.Error("sync: build messages, trying again later", slog.Any("err", err))
		return false
	}
	return s.sendAll(ctx, ms)
}

// sendAll sends messages in order. From the first that fails on, their changes are queued again.
func (s *syncer) sendAll(ctx context.Context, ms []syncMessage) bool {
	for i, m := range ms {
		if err := s.post(ctx, m); err != nil {
			s.log.Error("sync: send a message, trying again later", slog.Any("err", safeErr(err)))
			s.requeue(ms[i:])
			return false
		}
	}
	return true
}

// post sends one message, and notes it as sent and not read back.
func (s *syncer) post(ctx context.Context, m syncMessage) error {
	if m.body == nil {
		return nil
	}
	id, err := s.send(ctx, m.text, m.body)
	if err != nil {
		return err
	}
	events, _ := s.read(m.body)
	s.sent = append(s.sent, sentSyncMessage{id: id, events: events})
	return nil
}

// push sends what's queued, then a state event with everything this bot keeps for the server
// (spec section 13.5). Only call it with dossiers.
func (s *syncer) push(ctx context.Context, now time.Time) error {
	s.turn.Lock()
	defer s.turn.Unlock()
	// The state has every change in the messages before it and no other: the other bots would count a
	// message twice, or the state would undo a change on every bot.
	var state syncMessage
	ms, err := s.take(ctx, now, func() (err error) {
		state, err = s.state(ctx, now)
		return err
	})
	if err != nil {
		return err
	}
	if !s.sendAll(ctx, ms) {
		return errSyncUnsent
	}
	if err := s.post(ctx, state); err != nil {
		s.log.Error("sync: send a push", slog.Any("err", safeErr(err)))
		return errSyncUnsent
	}
	return nil
}

var errSyncUnsent = userErrorf("Not sent: the sync channel can't be written to right now. Try again in a minute.")

// state is the message of a push. Call it only while nothing changes.
func (s *syncer) state(ctx context.Context, now time.Time) (syncMessage, error) {
	settings, err := s.event(ctx, store.Change{Kind: store.ChangeSettings}, now)
	if err != nil {
		return syncMessage{}, err
	}
	data, err := dumpData(ctx, s.st, s.guild, now, dataDossiers)
	if err != nil {
		return syncMessage{}, err
	}
	m, err := s.payload([]syncEvent{{event: map[string]any{"type": "state", "settings": settings["file"], "data": json.RawMessage(data)}}})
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
	obj, err := decodeSync(data)
	if err != nil {
		return nil, false
	}
	if format, isNumber := wholeNumber(obj[syncKind]); !isNumber || format != syncFormat {
		return nil, false
	}
	if server, _ := obj["server"].(string); server != s.guild.String() {
		return nil, false
	}
	events, ok = obj["events"].([]any)
	return events, ok
}

// decodeSync reads the JSON object of a sync.json.
func decodeSync(data []byte) (map[string]any, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) {
		return nil, errors.New("not UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("more than one JSON value")
	}
	obj, _ := raw.(map[string]any)
	return obj, nil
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
