package bot

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"

	"github.com/nullposters/ciabot/impl/go/internal/config"
)

func TestSetCommandName(t *testing.T) {
	defer setCommandName(config.DefaultCommandName)
	setCommandName("agency")
	cmds := Commands(config.DossiersEnlist)
	if len(cmds) != 2 || cmds[0].CommandName() != "agency" || cmds[1].CommandName() != "agency-admin" {
		t.Errorf("commands = %v", cmds)
	}
	r := router(nil, nil, config.DossiersEnlist, nil, nil, "")
	match := func(path string) bool {
		return r.Match(path, discord.InteractionTypeApplicationCommand, int(discord.ApplicationCommandTypeSlash))
	}
	if !match("/agency/status") || !match("/agency-admin/pause") || match("/cia/status") {
		t.Error("the handlers aren't under the new name")
	}
	var refused userError
	if err := noSuchTally("cats"); !errors.As(err, &refused) || !strings.Contains(refused.msg, "`/agency-admin tally list`") {
		t.Errorf("a reply names the command: %v", err)
	}
}

// Replies must use userCmd and adminCmd, or a renamed bot tells people to run a command it doesn't
// have.
func TestNoFixedCommandNames(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	fixed := regexp.MustCompile(`"[^"]*/cia[ -][^"]*"`)
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "//") && fixed.MatchString(line) {
				t.Errorf("%s:%d names /cia: %s", name, i+1, strings.TrimSpace(line))
			}
		}
	}
}
