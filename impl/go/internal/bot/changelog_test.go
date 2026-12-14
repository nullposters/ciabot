package bot

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestCommitsSinceMerge(t *testing.T) {
	head := strings.Repeat("a", 40)
	branch := strings.Repeat("b", 40)
	previous := strings.Repeat("c", 40)
	shared := strings.Repeat("d", 40)
	history := fmt.Sprintf("%s\t%s %s\tMerge\n%s\t%s\tPrevious\n%s\t%s\tSide branch\n%s\t\t\n",
		head, previous, branch, previous, shared, branch, shared, shared)

	want := []buildCommit{{head, "Merge"}, {branch, "Side branch"}}
	if got := commitsSince(history, head[:12], previous[:12]); !slices.Equal(got, want) {
		t.Fatalf("commits since previous = %v, want %v", got, want)
	}
	if got := commitsSince(history, previous[:12], head[:12]); len(got) != 0 {
		t.Fatalf("mismatched history returned %v", got)
	}
	if got := commitsSince(history, head[:12], "eeeeeeeeeeee"); len(got) != 0 {
		t.Fatalf("missing previous build returned %v", got)
	}
}

func TestChangelogFitsAnnouncement(t *testing.T) {
	var history strings.Builder
	for i := 30; i > 0; i-- {
		subject := strings.Repeat("🙂", 200)
		if i == 30 {
			subject = "[link](https://example.com) @everyone"
		}
		fmt.Fprintf(&history, "%012x%028x\t%012x%028x\t%s\n", i, i, i-1, i-1, subject)
	}
	fmt.Fprintf(&history, "%040x\t\tBase\n", 0)
	b := Build{Version: "r32-00000000001e", Started: announceStart, History: history.String()}
	m := announceMessage(b, "r1-000000000000")
	if len(m.Content) > 2000 || !strings.Contains(m.Content, "Commits since the previous build (30)") ||
		!strings.Contains(m.Content, "more](<"+repoURL+"/compare/000000000000...00000000001e>)") ||
		!strings.Contains(m.Content, `\[link\]\(https\://example.com\)`) {
		t.Fatalf("unexpected announcement (%d bytes):\n%s", len(m.Content), m.Content)
	}
	if m.AllowedMentions == nil || len(m.AllowedMentions.Parse) != 0 {
		t.Fatalf("announcement may ping: %+v", m.AllowedMentions)
	}
}
