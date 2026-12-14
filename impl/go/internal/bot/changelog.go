package bot

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

type buildCommit struct {
	hash    string
	subject string
}

// commitsSince returns the commits reachable from head but outside the previous build's history.
// Git's topological ordering places children before parents, so one pass marks every ancestor of
// the previous build, even if commits from both sides of a merge are interleaved.
func commitsSince(history, head, previous string) []buildCommit {
	var changes []buildCommit
	excluded := make(map[string]bool)
	foundPrevious := false
	first := true
	for line := range strings.SplitSeq(strings.TrimRight(history, "\r\n"), "\n") {
		hash, rest, ok := strings.Cut(line, "\t")
		parents, subject, hasSubject := strings.Cut(rest, "\t")
		if !ok || !hasSubject || len(hash) != 40 || !isHex(hash) {
			return nil
		}
		if first && !strings.HasPrefix(hash, head) {
			return nil
		}
		first = false
		isPrevious := strings.HasPrefix(hash, previous)
		if isPrevious && foundPrevious {
			return nil // the abbreviated hash is ambiguous
		}
		foundPrevious = foundPrevious || isPrevious
		if isPrevious || excluded[hash] {
			for parent := range strings.FieldsSeq(parents) {
				excluded[parent] = true
			}
			continue
		}
		changes = append(changes, buildCommit{hash: hash, subject: strings.TrimSpace(subject)})
	}
	if !foundPrevious {
		return nil
	}
	return changes
}

func appendChangelog(message *strings.Builder, build Build, previous string) {
	_, head, headOK := releaseVersion(build.Version)
	_, base, baseOK := releaseVersion(previous)
	if !headOK || !baseOK || build.History == "" {
		return
	}
	changes := commitsSince(build.History, head, base)
	if len(changes) == 0 {
		return
	}

	const maxSubject = 90
	const maxAnnouncement = 1900
	header := fmt.Sprintf("\n\n**Commits since the previous build (%d)**", len(changes))
	compare := fmt.Sprintf("<%s/compare/%s...%s>", repoURL, base, head)
	remaining := func(count int) string {
		if count == 0 {
			return ""
		}
		return fmt.Sprintf("\n- …and [%d more](%s)", count, compare)
	}
	message.WriteString(header)
	for i, change := range changes {
		subject := change.subject
		if utf8.RuneCountInString(subject) > maxSubject {
			subject = strings.TrimSpace(truncateRunes(subject, maxSubject-1)) + "…"
		}
		if subject == "" {
			subject = "(no subject)"
		}
		line := fmt.Sprintf("\n- [`%s`](<%s/commit/%s>) %s", change.hash[:7], repoURL, change.hash, escapeMarkdown(subject))
		if message.Len()+len(line)+len(remaining(len(changes)-i-1)) > maxAnnouncement {
			message.WriteString(remaining(len(changes) - i))
			return
		}
		message.WriteString(line)
	}
}
