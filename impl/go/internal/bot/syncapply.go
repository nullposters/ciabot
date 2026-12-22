package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// Applying sync messages (spec section 13.4). See sync.go for what has to stay true.
//
// Reading a message applies its events to the records, then this bot's own unread changes again on
// top, in order: the messages it sent, then what it has queued. Doing that again changes only what
// the events replaced. It all happens in one transaction, while nothing else changes.

// syncSkip is why an event was skipped: it is invalid, or names a tally the server doesn't have.
// The rest of its message still applies.
type syncSkip struct{ why string }

func (e syncSkip) Error() string { return e.why }

func skipf(format string, args ...any) error { return syncSkip{fmt.Sprintf(format, args...)} }

// syncAdd is a count or record event.
type syncAdd struct {
	key    store.SeenMessage
	user   snowflake.ID
	at     time.Time          // of a count
	record store.EnlistRecord // of a record
}

// holder is the thing that holds what the event adds (syncThing).
func (a *syncAdd) holder() string {
	if a.key.Kind == store.SeenRecord {
		return syncThing(store.Change{Kind: store.ChangeDossier, User: a.user})
	}
	return syncThing(store.Change{Kind: store.ChangeCounts, Tally: a.key.Scope})
}

// syncStep is one event to apply: from the message being read, or one of this bot's own changes to
// put back on top.
type syncStep struct {
	kind  string
	event map[string]any
	add   *syncAdd // for a count or record
	bad   error    // why it can't be applied
}

// setsThing reports whether the event replaces something, rather than adding to it.
func (st syncStep) setsThing() bool {
	return slices.Contains([]string{"settings", "pause", "counts", "dossier", "raads", "state"}, st.kind)
}

func (s *syncer) steps(events []any) []syncStep {
	out := make([]syncStep, len(events))
	for i, raw := range events {
		event, ok := raw.(map[string]any)
		if !ok {
			out[i].bad = skipf("an event must be an object")
			continue
		}
		kind, _ := event["type"].(string)
		if !s.dossiers && (kind == "record" || kind == "dossier") {
			continue // not kept here: skipped quietly
		}
		out[i].kind, out[i].event = kind, event
		switch kind {
		case "count":
			out[i].add, out[i].bad = countEventOf(event)
		case "record":
			out[i].add, out[i].bad = recordEventOf(event)
		}
	}
	return out
}

func countEventOf(event map[string]any) (*syncAdd, error) {
	name, ok := event["tally"].(string)
	if !ok {
		return nil, skipf("`tally` must be text")
	}
	user, ok := syncID(event["user"])
	if !ok {
		return nil, skipf("`user` must be an ID, as text")
	}
	message, ok := syncID(event["message"])
	if !ok {
		return nil, skipf("`message` must be an ID, as text")
	}
	at, ok := unixTime(event["at"])
	if !ok {
		return nil, skipf("`at` must be a time, in Unix seconds")
	}
	return &syncAdd{key: store.SeenMessage{Kind: store.SeenCount, Scope: name, Message: message}, user: user, at: at}, nil
}

func recordEventOf(event map[string]any) (*syncAdd, error) {
	user, ok := syncID(event["user"])
	if !ok {
		return nil, skipf("`user` must be an ID, as text")
	}
	message, ok := syncID(event["message"])
	if !ok {
		return nil, skipf("`message` must be an ID, as text")
	}
	day, ok := wholeNumber(event["day"])
	if !ok || day < 0 {
		return nil, skipf("`day` must be a whole number, at least 0")
	}
	r := &fileReader{}
	totals, ok := r.enlistTotals("totals", event["totals"])
	if !ok {
		return nil, skipf("%s", strings.Join(r.problems, "; "))
	}
	return &syncAdd{
		key: store.SeenMessage{Kind: store.SeenRecord, Message: message}, user: user,
		record: store.EnlistRecord{User: user, Message: message, Day: day, Totals: totals},
	}, nil
}

// apply applies a sync message once: its events in order, skipping the ones that are wrong. An
// error means the store failed; nothing changed then, and the message can be applied again.
func (s *syncer) apply(ctx context.Context, author, messageID snowflake.ID, events []any, now time.Time) error {
	s.turn.Lock()
	defer s.turn.Unlock()
	return s.applyNext(ctx, author, messageID, events, now)
}

func (s *syncer) applyNext(ctx context.Context, author, messageID snowflake.ID, events []any, now time.Time) error {
	// Messages are read in the order of their IDs, so an older one of this bot's own isn't coming any
	// more. The other bots may have read it: it applies from what was sent.
	for len(s.sent) > 0 && s.sent[0].id < messageID {
		m := s.sent[0]
		s.log.Warn("sync: one of this bot's own messages is missing from the sync channel",
			slog.String("message_id", m.id.String()))
		if err := s.applyLocked(ctx, s.self, m.id, m.events, now); err != nil {
			return err
		}
	}
	return s.applyLocked(ctx, author, messageID, events, now)
}

// applyUnread applies one of this bot's own messages that can't be read back, from what it sent. One
// that isn't there looked unsent. Its changes went out again in another, which is enough unless it was
// a push, or something replaced them between the two.
func (s *syncer) applyUnread(ctx context.Context, messageID snowflake.ID, now time.Time) error {
	s.turn.Lock()
	defer s.turn.Unlock()
	i := slices.IndexFunc(s.sent, func(m sentSyncMessage) bool { return m.id == messageID })
	if i < 0 {
		s.log.Warn("sync: gave up on a message of this bot's own that looked unsent. The other bots may have it, so this one may end up different from them. If it does, push again",
			slog.String("message_id", messageID.String()))
		return nil
	}
	return s.applyNext(ctx, s.self, messageID, s.sent[i].events, now)
}

func (s *syncer) applyLocked(ctx context.Context, author, messageID snowflake.ID, events []any, now time.Time) error {
	a := &syncApplier{s: s, now: now, message: messageID, own: author == s.self, steps: s.steps(events)}
	a.read = len(a.steps)
	a.noSticker = s.missingStickers(ctx, a.steps)
	sent := s.sent
	if a.own {
		sent = slices.DeleteFunc(slices.Clone(sent), func(m sentSyncMessage) bool { return m.id <= messageID })
	}
	return s.st.Still(func() error {
		if s.known == nil {
			if err := s.start(ctx); err != nil {
				return err
			}
		}
		for _, m := range sent {
			a.steps = append(a.steps, s.steps(m.events)...)
		}
		a.again = map[store.SeenMessage]bool{}
		for _, step := range a.steps[a.read:] {
			if step.add != nil {
				a.again[step.add.key] = true
			}
		}
		for _, b := range s.queued() {
			for _, c := range b.adds {
				a.again[seenOf(c)] = true
			}
		}
		// Messages only add up, whatever order they come in, unless something is replaced.
		if slices.ContainsFunc(a.steps, syncStep.setsThing) {
			if err := a.addQueued(ctx); err != nil {
				return err
			}
		} else {
			a.steps = a.steps[:a.read]
		}
		a.known = s.known.clone()
		s.mu.Lock()
		a.unread = maps.Clone(s.unread)
		s.mu.Unlock()
		if err := s.st.ApplySync(ctx, s.guild, a.run); err != nil {
			return fmt.Errorf("sync message %s: %w", messageID, err)
		}
		if a.seen {
			s.sent = sent
			return nil
		}
		s.sent, s.known = slices.Clone(sent), &a.channel
		s.mu.Lock()
		s.unread = a.unread
		s.mu.Unlock()
		for _, name := range a.dropped {
			s.changed(s.guild, store.Change{Kind: store.ChangeCounts, Tally: name})
		}
		return nil
	})
}

// syncApplier applies one message.
type syncApplier struct {
	s       *syncer
	tx      *store.SyncTx
	now     time.Time
	message snowflake.ID
	// own is whether this bot sent the message.
	own bool
	// seen is set if the message was applied before.
	seen bool
	// steps are the message's events, the first read of them, then this bot's own changes.
	steps []syncStep
	read  int
	// at is the step under way.
	at int
	// known is what the records have at this step, and channel what the channel's have after the
	// message.
	known, channel syncKnown
	unread         map[store.SeenMessage]bool
	noSticker      map[snowflake.ID]bool
	// again are the messages with an event still to be read or sent after this message: one that
	// looked unsent but arrived is sent twice.
	again map[store.SeenMessage]bool
	// queued are the queued changes, whose steps are the last ones, from queuedAt on.
	queued   [][]syncEvent
	queuedAt int
	// dropped are the tallies the queued settings delete. Should this bot make one again before they
	// go out, they no longer say so, and its counts have to be sent.
	dropped []string
	// queuedValues are the things with a queued change whose value counts messages, and added the
	// events of the message that added something new.
	queuedValues map[string]bool
	added        []*syncAdd
}

// addQueued adds the queued changes to the steps, with the values things have before the message.
func (a *syncApplier) addQueued(ctx context.Context) error {
	batches, err := a.s.events(ctx, a.now)
	if err != nil {
		return err
	}
	a.queued, a.queuedAt = batches, len(a.steps)
	a.queuedValues = map[string]bool{}
	for _, batch := range batches {
		for _, e := range batch {
			if e.event != nil && valueCounts(e.change) {
				a.queuedValues[syncThing(e.change)] = true
			}
		}
	}
	return a.queuedSteps(batches)
}

// queuedSteps makes the last steps those of the queued changes, in this order.
func (a *syncApplier) queuedSteps(batches [][]syncEvent) error {
	a.steps = a.steps[:a.queuedAt]
	for _, batch := range batches {
		m, err := a.s.payload(batch)
		if err != nil {
			return err
		}
		if m.body == nil {
			continue
		}
		// As sent and read, so a change put back is exactly the change the others get.
		raw, err := decodeSync(m.body)
		if err != nil {
			return err
		}
		events, _ := raw["events"].([]any)
		a.steps = append(a.steps, a.s.steps(events)...)
	}
	return nil
}

func (a *syncApplier) run(tx *store.SyncTx) error {
	a.tx = tx
	applied := store.SeenMessage{Kind: store.SeenSync, Message: a.message}
	if seen, err := tx.Seen(applied); err != nil || seen {
		a.seen = seen
		return err
	}
	var before map[string]bool
	for i := 0; i < len(a.steps); i++ {
		if i == a.read {
			a.channel = a.known.clone()
			// They go out in the order the records after this message need.
			if batches := remade(a.queued, a.channel); len(batches) != len(a.queued) {
				if err := a.queuedSteps(batches); err != nil {
					return err
				}
			}
		}
		if a.queued != nil && i == a.queuedAt {
			before = a.known.tallies
		}
		a.at = i
		err := a.step(a.steps[i])
		if store.BadValue(err) {
			err = skipf("it has a value that can't be saved: %v", err)
		}
		var skip syncSkip
		switch {
		case errors.As(err, &skip):
			// This bot's own changes are skipped quietly: they say so when they are read.
			if a.reading() {
				a.s.log.Warn("sync: skipped an event",
					slog.String("message_id", a.message.String()), slog.Int("position", i), slog.String("why", skip.why))
			}
		case err != nil:
			return fmt.Errorf("event %d: %w", i, err)
		}
	}
	if len(a.steps) == a.read {
		a.channel = a.known
	}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if !a.known.tallies[name] {
			a.dropped = append(a.dropped, name)
		}
	}
	// A queued change's value is read when it is sent, so it includes what the message added.
	for _, add := range a.added {
		if !a.queuedValues[add.holder()] {
			continue
		}
		if err := tx.Forget(add.key); err != nil {
			return err
		}
		if _, err := a.count(add); err != nil {
			return err
		}
	}
	return tx.Remember(applied)
}

// reading reports whether the step is one of the message's events, not one of this bot's own
// changes put back.
func (a *syncApplier) reading() bool { return a.at < a.read }

func (a *syncApplier) step(step syncStep) error {
	switch {
	case step.bad != nil:
		return step.bad
	case step.add != nil && a.reading():
		return a.tx.Try(func() error { return a.add(step.add) })
	case step.add != nil:
		return a.add(step.add)
	}
	// Anything else is from a newer version of the spec: skipped quietly.
	if !step.setsThing() {
		return nil
	}
	return a.tx.Try(func() error {
		switch step.kind {
		case "settings":
			return a.set("settings", func() error { return a.settings(step.event["file"], "file") })
		case "pause":
			return a.pause(step.event)
		case "counts":
			return a.counts(step.event)
		case "raads":
			return a.raads(step.event)
		case "dossier":
			return a.dossier(step.event)
		}
		return a.state(step.event)
	})
}

// add applies a count or record event.
func (a *syncApplier) add(add *syncAdd) error {
	held := a.known.tallies[add.key.Scope]
	if add.key.Kind == store.SeenRecord {
		held = a.known.files[add.user]
	}
	unread := a.unread[add.key]
	if !a.reading() {
		switch {
		case !unread: // the channel's records count it already
			return nil
		case !held:
			return a.tx.Forget(add.key)
		}
		_, err := a.count(add)
		return err
	}
	old := add.key.Message.Time().Before(a.now.Add(-syncRemember))
	if held && !old {
		delete(a.unread, add.key)
		added, err := a.count(add)
		if added && !unread {
			a.added = append(a.added, add)
		}
		return err
	}
	if a.own && unread && !a.again[add.key] {
		// It never counts for the channel, so without what held it, it isn't remembered here either.
		delete(a.unread, add.key)
		if !held {
			if err := a.tx.Forget(add.key); err != nil {
				return err
			}
		}
	}
	if !held && add.key.Kind == store.SeenCount {
		return skipf("this server has no tally %s", add.key.Scope)
	}
	return nil
}

// count adds a message to the records, once, and reports whether it added something. If this bot
// has deleted what holds it, the message is only remembered, as on the other bots.
func (a *syncApplier) count(add *syncAdd) (added bool, err error) {
	if add.key.Kind == store.SeenRecord {
		added, err = a.tx.Record(add.record, a.now)
	} else {
		added, err = a.tx.AddCount(add.key.Scope, add.user, add.at, add.key.Message)
	}
	if errors.Is(err, store.ErrNotFound) {
		return false, a.tx.Remember(add.key)
	}
	return added, err
}

// replaced notes that what holds some messages was replaced: the unread ones that come after this
// step add up again.
func (a *syncApplier) replaced(match func(*syncAdd) bool) error {
	for _, step := range a.steps[a.at+1:] {
		if step.add == nil || !a.unread[step.add.key] || !match(step.add) {
			continue
		}
		if err := a.tx.Forget(step.add.key); err != nil {
			return err
		}
	}
	return nil
}

func (a *syncApplier) replacedThing(thing string) error {
	return a.replaced(func(add *syncAdd) bool { return add.holder() == thing })
}

// set applies an event that sets a thing. One from the channel applies if it is newer than what was
// applied before to the thing, and than the last state event, and its version is remembered.
func (a *syncApplier) set(thing string, apply func() error) error {
	if !a.reading() {
		return apply()
	}
	v := store.SyncVersion{Message: a.message, Position: a.at}
	for _, t := range []string{thing, store.SyncFloor} {
		if known, ok, err := a.tx.Version(t); err != nil || ok && !v.After(known) {
			return err
		}
	}
	if err := apply(); err != nil {
		return err
	}
	return a.tx.SetVersion(thing, v)
}

// settings imports a settings file as /cia-admin import would, except that the server's tallies
// become exactly the file's: a file without tallies leaves none (spec section 13.4).
func (a *syncApplier) settings(v any, key string) error {
	raw, err := syncSettingsFile(v, key)
	if err != nil {
		return err
	}
	if id, _ := raw["tracking_sticker"].(int64); a.noSticker[snowflake.ID(id)] {
		raw["tracking_sticker"] = int64(0)
	}
	if err := a.tx.ImportSettings(a.s.settingsChange(raw)); err != nil {
		return syncSettingsError(err)
	}
	tallies, err := a.tx.Tallies()
	if err != nil {
		return err
	}
	now, fresh := map[string]bool{}, map[string][]store.TallyCount{}
	for _, t := range tallies {
		now[t.Name] = true
		if !a.known.tallies[t.Name] {
			fresh[t.Name] = nil // made by this event, so any counts it has here come later
		}
	}
	if err := a.tx.ImportData(store.DataImport{Counts: fresh}); err != nil {
		return err
	}
	before := a.known.tallies
	if err := a.replaced(func(add *syncAdd) bool {
		return add.key.Kind == store.SeenCount && !(before[add.key.Scope] && now[add.key.Scope])
	}); err != nil {
		return err
	}
	a.known.tallies = now
	return nil
}

// syncSettingsFile reads an event's settings file.
func syncSettingsFile(v any, key string) (map[string]any, error) {
	text, ok := v.(string)
	if !ok {
		return nil, skipf("`%s` must be a settings file, as text", key)
	}
	raw, err := readSettingsFile([]byte(text))
	if err != nil {
		return nil, skipf("`%s`: %v", key, err)
	}
	return raw, nil
}

// missingStickers are the tracking stickers in the events' settings that the server doesn't have.
// It asks Discord, so it is done before anything applies.
func (s *syncer) missingStickers(ctx context.Context, steps []syncStep) map[snowflake.ID]bool {
	out := map[snowflake.ID]bool{}
	for _, step := range steps {
		key, ok := map[string]string{"settings": "file", "state": "settings"}[step.kind]
		if !ok || s.hasSticker == nil {
			continue
		}
		raw, err := syncSettingsFile(step.event[key], key)
		if err != nil {
			continue // skipped when it applies
		}
		if id, _ := raw["tracking_sticker"].(int64); id != 0 && !s.hasSticker(ctx, snowflake.ID(id)) {
			out[snowflake.ID(id)] = true
		}
	}
	return out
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
		if _, ok := raw["channels"]; ok && s.hasChannel != nil {
			dropMissingChannels(&loaded.settings, s.hasChannel)
		}
		if _, ok := raw["dossier_channels"]; ok && s.hasChannel != nil {
			dropMissingDossierChannels(&loaded.settings, s.hasChannel)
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

func (a *syncApplier) pause(event map[string]any) error {
	r := &fileReader{}
	pause := r.pause(event["pause"])
	if len(r.problems) > 0 {
		return skipf("%s", strings.Join(r.problems, "; "))
	}
	return a.set("pause", func() error { return a.tx.ImportData(store.DataImport{Pause: pause}) })
}

func (a *syncApplier) counts(event map[string]any) error {
	name, ok := event["tally"].(string)
	if !ok {
		return skipf("`tally` must be text")
	}
	r := &fileReader{}
	d := dataFile{counts: map[string][]store.TallyCount{}}
	r.tallyCounts([]any{map[string]any{"name": name, "counts": event["counts"]}}, &d)
	if len(r.problems) > 0 {
		return skipf("%s", strings.Join(r.problems, "; "))
	}
	if !a.known.tallies[name] {
		return skipf("this server has no tally %s", name)
	}
	thing := syncThing(store.Change{Kind: store.ChangeCounts, Tally: name})
	return a.set(thing, func() error {
		if err := a.tx.ImportData(store.DataImport{Counts: d.counts}); err != nil {
			return err
		}
		return a.replacedThing(thing)
	})
}

// raads sets or deletes one person's score. Scores stay out of logs, so a skipped event's reason
// never says what it was.
func (a *syncApplier) raads(event map[string]any) error {
	user, ok := syncID(event["user"])
	if !ok {
		return skipf("`user` must be an ID, as text")
	}
	value, has := event["score"]
	score, isNumber := wholeNumber(value)
	if !has || value != nil && (!isNumber || score < 0 || score > store.MaxRaadsScore) {
		return skipf("`score` must be null or a whole number from 0 to %d", store.MaxRaadsScore)
	}
	return a.set(syncThing(store.Change{Kind: store.ChangeRaads, User: user}), func() error {
		if value == nil {
			return a.tx.DeleteRaads(user)
		}
		return a.tx.SetRaads(user, int(score))
	})
}

func (a *syncApplier) dossier(event map[string]any) error {
	user, ok := syncID(event["user"])
	if !ok {
		return skipf("`user` must be an ID, as text")
	}
	thing := syncThing(store.Change{Kind: store.ChangeDossier, User: user})
	enlisted, has := event["enlisted"]
	if has && enlisted == nil {
		return a.set(thing, func() error {
			if err := a.tx.DeleteFile(user); err != nil {
				return err
			}
			delete(a.known.files, user)
			return a.replacedThing(thing)
		})
	}
	at, ok := unixTime(enlisted)
	if !ok {
		return skipf("`enlisted` must be null or a time, in Unix seconds")
	}
	file := store.EnlistFile{User: user, Enlisted: at}
	if days, has := event["days"]; has {
		r := &fileReader{}
		files := r.enlistFiles([]any{map[string]any{"user": event["user"], "enlisted": enlisted, "days": days}})
		if len(r.problems) > 0 {
			return skipf("%s", strings.Join(r.problems, "; "))
		}
		file = files[0]
		file.DropOldDays(a.now)
	}
	return a.set(thing, func() error {
		if file.Days == nil {
			if a.known.files[user] {
				return a.tx.SetFile(file)
			}
			// Opened by this event, so any days the file has here come later.
			file.Days = map[int64]store.EnlistTotals{}
		}
		if err := a.tx.SetFile(file); err != nil {
			return err
		}
		a.known.files[user] = true
		return a.replacedThing(thing)
	})
}

// state makes the server exactly like the sender's (spec section 13.5): its settings and tallies,
// and its data, with the counts, dossiers and scores the data leaves out deleted.
func (a *syncApplier) state(event map[string]any) error {
	obj, ok := event["data"].(map[string]any)
	if !ok {
		return skipf("`data` must be a data file, as an object")
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return skipf("`data`: %v", err)
	}
	var extra []dataKey
	if a.s.dossiers {
		extra = []dataKey{dataDossiers}
	}
	data, err := loadDataFile(encoded, extra...)
	if err != nil {
		return skipf("`data`: %v", err)
	}
	return a.set(store.SyncFloor, func() error {
		before := a.known.clone()
		if err := a.settings(event["settings"], "settings"); err != nil {
			return err
		}
		a.known.files = map[snowflake.ID]bool{}
		for _, f := range data.files {
			f.DropOldDays(a.now)
			a.known.files[f.User] = true
		}
		err := a.tx.ImportData(store.DataImport{
			Pause: data.pause, Counts: data.counts, Raads: data.raads, Files: data.files,
			Exact: true, ExactFiles: a.s.dossiers,
		})
		if err != nil {
			a.known = before
			return err
		}
		return a.replaced(func(*syncAdd) bool { return true })
	})
}
