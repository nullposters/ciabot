package bot

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/nullposters/ciabot/impl/go/internal/dossiertopics"
	"github.com/nullposters/ciabot/impl/go/internal/match"
	"github.com/nullposters/ciabot/impl/go/internal/redact"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

const (
	// topicTimeout bounds how long a message waits for the topic model, other messages' turns
	// included, before it goes by words only.
	topicTimeout = 3 * time.Second
	// stateTimeout bounds asking for the model's state, which commands do before they answer.
	stateTimeout = 750 * time.Millisecond
)

// analyzer is what the bot needs of the local topic worker.
type analyzer interface {
	Analyze(ctx context.Context, text string, topics []dossiertopics.Topic, keys []string) (dossiertopics.Analysis, error)
	Ready(ctx context.Context) bool
}

// topicModel is the optional local topic model (spec section 11). A nil one is off. The worker
// takes one request at a time, so slot makes callers wait for their turn.
type topicModel struct {
	client analyzer
	slot   chan struct{}
	log    *slog.Logger
}

func newTopicModel(path string, log *slog.Logger) *topicModel {
	if path == "" {
		return nil
	}
	return &topicModel{client: dossiertopics.NewClient(path), slot: make(chan struct{}, 1), log: log}
}

type keyword struct {
	key   string
	spans []match.Match
}

func textForTopics(text string) ([]match.Match, string) {
	spans := redact.Words(text)
	var words []string
	for _, span := range spans {
		words = append(words, text[span.Start:span.End])
	}
	return spans, strings.Join(words, " ")
}

func keywords(text string, spans []match.Match) []keyword {
	var candidates []keyword
	index := map[string]int{}
	for _, span := range spans {
		span = redact.TrimWord(text, span, func(r rune) bool {
			return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r)
		})
		key := strings.ReplaceAll(strings.ToLower(text[span.Start:span.End]), "’", "'")
		letters := 0
		for _, r := range key {
			if unicode.IsLetter(r) {
				letters++
			}
		}
		if letters < 3 || stopwords[key] {
			continue
		}
		i, ok := index[key]
		if !ok {
			i = len(candidates)
			index[key] = i
			candidates = append(candidates, keyword{key: key})
		}
		candidates[i].spans = append(candidates[i].spans, span)
	}
	return candidates
}

func (m *topicModel) analyze(ctx context.Context, plain string, topics []dossiertopics.Topic, keys []string) (dossiertopics.Analysis, bool) {
	if m == nil || plain == "" || (len(topics) == 0 && len(keys) == 0) {
		return dossiertopics.Analysis{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, topicTimeout)
	defer cancel()
	select {
	case m.slot <- struct{}{}:
		defer func() { <-m.slot }()
	case <-ctx.Done():
		m.log.Warn("topics: no time to score a message, others were waiting", slog.Any("err", ctx.Err()))
		return dossiertopics.Analysis{}, false
	}
	result, err := m.client.Analyze(ctx, plain, topics, keys)
	if errors.Is(err, context.DeadlineExceeded) {
		m.log.Warn("topics: the model took too long to score a message", slog.Any("err", err))
	}
	return result, err == nil
}

func (m *topicModel) rank(ctx context.Context, text string) [][]match.Match {
	if m == nil {
		return nil
	}
	spans, plain := textForTopics(text)
	candidates := keywords(text, spans)
	keys := make([]string, len(candidates))
	for i, c := range candidates {
		keys[i] = c.key
	}
	result, ok := m.analyze(ctx, plain, nil, keys)
	if !ok {
		return nil
	}
	out := make([][]match.Match, len(result.Rank))
	for i, k := range result.Rank {
		out[i] = candidates[k].spans
	}
	return out
}

// state is ready, or why the model isn't.
func (m *topicModel) state(ctx context.Context) string {
	if m == nil {
		return "off"
	}
	ctx, cancel := context.WithTimeout(ctx, stateTimeout)
	defer cancel()
	select {
	case m.slot <- struct{}{}:
		defer func() { <-m.slot }()
	case <-ctx.Done():
		return "busy"
	}
	if m.client.Ready(ctx) {
		return "ready"
	}
	return "not available"
}

// topicCounts reports whether a score reaches a tally's topic threshold (0 is the default one).
func topicCounts(score float64, t store.Tally) bool {
	return score >= float64(cmp.Or(t.TopicThreshold, store.DefaultTopicThreshold))/100
}

var stopwords = func() map[string]bool {
	words := map[string]bool{}
	for _, word := range strings.Fields(`a about above after again against all also am an and any are aren't as at be because been before
being below between both but by can can't cannot could couldn't did didn't do does doesn't doing
don't down during each few for from further get gets getting got gonna gotta had hadn't has hasn't
have haven't having he he'd he'll he's her here here's hers herself him himself his how how's i i'd
i'll i'm i've if in into is isn't it it's its itself just let's like me more most much must mustn't
my myself no nor not now of off on once only or other ought our ours ourselves out over own same
shan't she she'd she'll she's should shouldn't so some such than that that's the their theirs them
themselves then there there's these they they'd they'll they're they've this those through to too
under until up us very was wasn't we we'd we'll we're we've were weren't what what's when when's
where where's which while who who's whom why why's will with won't would wouldn't you you'd you'll
you're you've your yours yourself yourselves yeah yes yep nope nah okay ok lol lmao lmfao rofl omg
wtf idk imo imho tbh ngl fr btw rn smh haha hahaha hehe uh um hmm oh ah wow really actually
literally thing things stuff something anything everything nothing someone anyone everyone guys dude
bro one two still even ever never always maybe probably though thanks thank please sure right well
good bad new old know think want wanna need make made say said see saw look going come came today
tomorrow yesterday tonight time day week year im ive dont cant wont didnt doesnt isnt thats`) {
		words[word] = true
	}
	return words
}()
