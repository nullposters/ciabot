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
	"testing"
	"testing/synctest"
	"time"

	"github.com/nullposters/ciabot/impl/go/internal/dossiertopics"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// fakeAnalyzer scores topics by name. It takes delay for each request.
type fakeAnalyzer struct {
	scores map[string]float64
	asked  []string
	delay  time.Duration
	down   bool
}

func (f *fakeAnalyzer) Ready(context.Context) bool { return !f.down }

func (f *fakeAnalyzer) Analyze(ctx context.Context, _ string, topics []dossiertopics.Topic, keys []string) (dossiertopics.Analysis, error) {
	if f.down {
		return dossiertopics.Analysis{}, errors.New("down")
	}
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return dossiertopics.Analysis{}, ctx.Err()
	}
	var a dossiertopics.Analysis
	for _, t := range topics {
		f.asked = append(f.asked, t.Name)
		a.Scores = append(a.Scores, f.scores[t.Name])
	}
	for i := range keys {
		a.Rank = append(a.Rank, i)
	}
	return a, nil
}

func fakeModel(f *fakeAnalyzer) *topicModel {
	return &topicModel{client: f, slot: make(chan struct{}, 1), log: slog.New(slog.DiscardHandler)}
}

type topicCaseTally struct {
	Name      string
	Words     []struct{ Text, Mode string }
	Topic     []string
	Threshold *int
	SkipURLs  bool `json:"skip_urls"`
}

func (c topicCaseTally) tally() store.Tally {
	t := store.Tally{Name: c.Name, Reaction: "🐾", Topic: c.Topic, SkipURLs: c.SkipURLs}
	for _, w := range c.Words {
		t.Words = append(t.Words, store.Word{Text: w.Text, Mode: store.MatchMode(w.Mode)})
	}
	if c.Threshold != nil {
		t.TopicThreshold = *c.Threshold
	}
	return t
}

func TestSharedTopicCountingCases(t *testing.T) {
	var file struct {
		Counting []struct {
			Name, Text string
			Tallies    []topicCaseTally
			Scores     map[string]float64
			Want       []string
		}
	}
	readTopicCases(t, &file)
	if len(file.Counting) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range file.Counting {
		t.Run(c.Name, func(t *testing.T) {
			f := &fakeAnalyzer{scores: c.Scores, down: c.Scores == nil}
			var tallies []store.Tally
			for _, ct := range c.Tallies {
				tallies = append(tallies, ct.tally())
			}
			got := []string{}
			for _, tally := range matchWithTopics(t.Context(), fakeModel(f), tallies, c.Text) {
				got = append(got, tally.Name)
			}
			if !slices.Equal(got, c.Want) {
				t.Errorf("counted %q, want %q", got, c.Want)
			}
			asked := slices.Sorted(maps.Keys(c.Scores))
			if spans, _ := textForTopics(c.Text); len(spans) < 2 {
				asked = nil
			}
			slices.Sort(f.asked)
			if !slices.Equal(f.asked, asked) {
				t.Errorf("scored %q, want %q", f.asked, asked)
			}
		})
	}
}

func TestSharedTopicSettingsCases(t *testing.T) {
	type tallyCase struct {
		Name  string
		Tally topicCaseTally
	}
	var file struct {
		Invalid []tallyCase `json:"invalid_tallies"`
		Valid   []tallyCase `json:"valid_tallies"`
		Files   []struct {
			Name, File string
			Invalid    bool
			Want       struct {
				Settings map[string]any
				Tallies  *[]any
				Ignored  []string
			}
		} `json:"settings_files"`
	}
	readTopicCases(t, &file)
	for _, c := range file.Valid {
		t.Run(c.Name, func(t *testing.T) {
			if err := c.Tally.tally().Validate(); err != nil {
				t.Error(err)
			}
		})
	}
	for _, c := range file.Invalid {
		t.Run(c.Name, func(t *testing.T) {
			if c.Tally.Threshold != nil && *c.Tally.Threshold == 0 {
				t.Skip("0 means the default in store.Tally; the option and the file reader refuse it")
			}
			if c.Tally.tally().Validate() == nil {
				t.Error("accepted")
			}
		})
	}
	for _, c := range file.Files {
		t.Run(c.Name, func(t *testing.T) {
			raw, err := readSettingsFile([]byte(c.File))
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := loadSettingsFile(raw, store.DefaultSettings(), store.DefaultTallies())
			if (err != nil) != c.Invalid {
				t.Fatalf("error %v, want invalid %t", err, c.Invalid)
			}
			if !c.Invalid {
				checkLoaded(t, loaded, c.Want.Settings, c.Want.Tallies, c.Want.Ignored)
			}
		})
	}
	raw, err := readSettingsFile([]byte("format = 1\n[[tallies]]\nname = \"x\"\nreaction = \"🐾\"\ntopic = [\"cat\"]\ntopic_threshold = 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loadSettingsFile(raw, store.DefaultSettings(), nil); err == nil {
		t.Error("a file with threshold 0 was accepted")
	}
}

func TestStopwordsMatchSharedCases(t *testing.T) {
	var file struct{ Stopwords []string }
	readTopicCases(t, &file)
	if len(file.Stopwords) != len(stopwords) {
		t.Errorf("%d stopwords, want %d", len(stopwords), len(file.Stopwords))
	}
	for _, w := range file.Stopwords {
		if !stopwords[w] {
			t.Errorf("%q isn't a stopword", w)
		}
	}
}

func TestTopicModelStates(t *testing.T) {
	var off *topicModel
	if s := off.state(t.Context()); s != "off" {
		t.Errorf("no model: %s", s)
	}
	if s := fakeModel(&fakeAnalyzer{}).state(t.Context()); s != "ready" {
		t.Errorf("up: %s", s)
	}
	if s := fakeModel(&fakeAnalyzer{down: true}).state(t.Context()); s != "not available" {
		t.Errorf("down: %s", s)
	}
	if off.rank(t.Context(), "pizza tonight") != nil {
		t.Error("ranked without a model")
	}
}

// Messages that arrive together wait for the worker instead of dropping to words only, but not
// longer than topicTimeout.
func TestTopicModelQueues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := fakeModel(&fakeAnalyzer{scores: map[string]float64{"pets": 1}, delay: topicTimeout * 2 / 5})
		tallies := []store.Tally{{Name: "pets", Topic: []string{"cat"}}}
		done := make(chan int)
		for range 4 {
			go func() { done <- len(matchWithTopics(t.Context(), m, tallies, "my kitten bit me")) }()
		}
		counted := 0
		for range 4 {
			counted += <-done
		}
		if counted != 2 {
			t.Errorf("%d of 4 messages counted, want the 2 that fit in the timeout", counted)
		}
	})
}

func TestTopicChanges(t *testing.T) {
	words := store.Tally{Name: "pets", Words: []store.Word{{Text: "cat"}}, Reaction: "🐾"}
	both := words
	both.Topic, both.TopicThreshold = []string{"cat"}, 50
	only := both
	only.Words = nil

	got, msg, err := runTallyChange(words, changeTopic(" big  dog, cat,,cat ", true, 0, false, "off"))
	if err != nil || !slices.Equal(got.Topic, []string{"big dog", "cat"}) ||
		msg != "**pets** now counts messages about big dog, cat (threshold 35%). The topic model is off, so only words count until it's ready." {
		t.Errorf("set: %+v, %q, %v", got, msg, err)
	}
	got, msg, err = runTallyChange(both, changeTopic("", false, 60, true, "ready"))
	if err != nil || got.TopicThreshold != 60 || msg != "**pets** now counts messages about cat (threshold 60%)." {
		t.Errorf("threshold: %+v, %q, %v", got, msg, err)
	}
	got, _, err = runTallyChange(both, changeTopic("", false, 0, false, "ready"))
	if err != nil || len(got.Topic) != 0 || got.TopicThreshold != 50 {
		t.Errorf("remove: %+v, %v", got, err)
	}
	_, _, err = runTallyChange(only, changeTopic("", false, 0, false, "ready"))
	wantUserError(t, err, "has no words, so it needs its topic")
	_, _, err = runTallyChange(words, changeTopic("", false, 60, true, "ready"))
	wantUserError(t, err, "has no topic yet")
	_, _, err = runTallyChange(words, changeTopic(" , ", true, 0, false, "ready"))
	wantUserError(t, err, "at least one topic example")
}

func TestCreateTopicTally(t *testing.T) {
	st, ctx := openTestStore(t), t.Context()
	msg, err := createTally(ctx, st, testGuild, "pets", "", "🐾", "", tallyTopicInput{examples: []string{"cat", "dog"}, threshold: 40})
	if err != nil || !strings.HasPrefix(msg, "Created tally **pets**: messages about cat, dog (threshold 40%) get 🐾.") {
		t.Errorf("%q, %v", msg, err)
	}
	got, err := st.Tally(ctx, testGuild, "pets")
	if err != nil || len(got.Words) != 0 || !slices.Equal(got.Topic, []string{"cat", "dog"}) || got.TopicThreshold != 40 {
		t.Errorf("stored %+v, %v", got, err)
	}
	_, err = createTally(ctx, st, testGuild, "x", "a", "🐾", "", tallyTopicInput{threshold: 40})
	wantUserError(t, err, "needs a `topic`")
	_, err = createTally(ctx, st, testGuild, "x", "", "🐾", "", tallyTopicInput{})
	wantUserError(t, err, "Give at least one word")
}

func TestSetRandomMode(t *testing.T) {
	s := store.DefaultSettings()
	msg, err := setChange(setOptions{RandomMode: ptr("keywords"), ModelState: "off"})(&s)
	if err != nil || s.RandomMode != "keywords" || !strings.Contains(msg, "Random mode: words → keywords (the topic model is off, so random words are picked until it's ready)") {
		t.Errorf("%q, %v", msg, err)
	}
	msg, err = setChange(setOptions{RandomMode: ptr("keywords"), ModelState: "ready"})(&s)
	if err != nil || strings.Contains(msg, "until") {
		t.Errorf("%q, %v", msg, err)
	}
	raw, err := json.Marshal(s)
	if err != nil || !strings.Contains(string(raw), `"random_mode":"keywords"`) {
		t.Errorf("stored %s, %v", raw, err)
	}
}

// The longest topic fits in the replies that confirm it, and stays whole in the list of tallies.
func TestLongTopicsStayUnderTheMessageLimit(t *testing.T) {
	var examples []string
	for i := range store.MaxTopicExamples {
		examples = append(examples, fmt.Sprintf("%s%02d", strings.Repeat("_", store.MaxTopicExample-2), i)) // escaping doubles these
	}
	topic := strings.Join(examples, ",")
	short := func(name, msg string) {
		t.Helper()
		if n := len([]rune(msg)); n > maxReplyLen || !strings.Contains(msg, "and 19 more") {
			t.Errorf("%s: %d characters, want at most %d and a summary:\n%s", name, n, maxReplyLen, msg)
		}
	}
	base := store.Tally{Name: "long", Words: []store.Word{{Text: "seed"}}, Reaction: "👀"}
	changed, msg, err := runTallyChange(base, changeTopic(topic, true, 0, false, "loading"))
	if err != nil || len(changed.Topic) != store.MaxTopicExamples {
		t.Fatalf("topic has %d examples, %v", len(changed.Topic), err)
	}
	short("changed", msg)

	created := base
	created.Topic = changed.Topic
	short("created", tallyCriteria(created))

	if got := topicSummary(changed); strings.Contains(got, "more") {
		t.Errorf("the list leaves examples out: %s", got)
	}
}
