package bot

import (
	"strings"
	"testing"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// Adding a word, finding one to remove and checking settings all fold case the same way.
func TestWordsFoldCaseTheSameWay(t *testing.T) {
	for _, tt := range []struct {
		stored, typed string
		same          bool
	}{
		{"Bomb", "BOMB", true},
		{"ОСЁЛ", "осёл", true},
		{"σας", "σασ", false},     // both sigmas stay as they are in lower case
		{"sharp", "ſharp", false}, // the long s too
	} {
		base := store.DefaultSettings()
		base.Words = []store.Word{{Text: tt.stored}}
		got, _, err := runChange(t, base, addWord(tt.typed, ""))
		if refused := err != nil; refused != tt.same {
			t.Errorf("add %q to %q: err = %v, want refused = %v", tt.typed, tt.stored, err, tt.same)
		}
		if err == nil && got.Validate() != nil {
			t.Errorf("add %q to %q: %v", tt.typed, tt.stored, got.Validate())
		}
		_, _, err = runChange(t, base, removeWord(tt.typed))
		if found := err == nil; found != tt.same {
			t.Errorf("remove %q from %q: err = %v, want found = %v", tt.typed, tt.stored, err, tt.same)
		}
	}
}

func TestBulkAddWithoutWordsSaysSo(t *testing.T) {
	for _, input := range []string{",", " , ,, ", "\t"} {
		_, _, err := runChange(t, store.DefaultSettings(), addBulkWords(input, "word"))
		wantUserError(t, err, "Give at least one word")
	}
	base := store.DefaultSettings()
	base.Words = []store.Word{{Text: "bomb"}}
	if _, msg, err := runChange(t, base, addBulkWords("bomb,", "word")); err != nil || !strings.Contains(msg, "bomb") && !strings.Contains(msg, "already") {
		t.Errorf("a word that's there already: %q, %v; want the usual reply", msg, err)
	}
}

func TestTallyCreateRefusesAnEmptyTopic(t *testing.T) {
	st := openTestStore(t)
	create := func(topic tallyTopicInput) error {
		_, err := createTally(t.Context(), st, 1, "cats", "cat", "🐈", "", topic)
		return err
	}
	f := &fakeReplies{}
	option := func(value string) []any {
		return []any{map[string]any{"name": "topic", "type": 3, "value": value}}
	}
	e := f.commandEvent(t, testMember(0), "create", option(","), nil)
	wantUserError(t, create(tallyTopicFrom(e.SlashCommandInteractionData())), "Give at least one topic example")
	if _, err := st.TallyCounts(t.Context(), 1, "cats"); err == nil {
		t.Error("the tally was made")
	}
	e = f.commandEvent(t, testMember(0), "create", nil, nil)
	if err := create(tallyTopicFrom(e.SlashCommandInteractionData())); err != nil {
		t.Errorf("without a topic: %v", err)
	}
}
