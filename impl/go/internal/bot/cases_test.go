package bot

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/disgoorg/snowflake/v2"
)

// replayCasesPath is the shared, language-neutral replay text cases (see spec/cases/README.md).
const replayCasesPath = "../../../../spec/cases/replay.json"

type replayCaseFile struct {
	Version   int          `json:"version"`
	MaxLength int          `json:"max_length"`
	Cases     []replayCase `json:"cases"`
}

type replayCase struct {
	Name           string `json:"name"`
	Censored       string `json:"censored"`
	CensoredRepeat *struct {
		Unit  string `json:"unit"`
		Count int    `json:"count"`
	} `json:"censored_repeat"`
	Reply *struct {
		GuildID   snowflake.ID `json:"guild_id"`
		ChannelID snowflake.ID `json:"channel_id"`
		MessageID snowflake.ID `json:"message_id"`
		AuthorID  snowflake.ID `json:"author_id"`
	} `json:"reply"`
	Want       *string `json:"want"`
	WantLength *int    `json:"want_length"`
	TooLong    bool    `json:"too_long"`
}

// TestSharedReplayCases runs every case in spec/cases/replay.json.
func TestSharedReplayCases(t *testing.T) {
	data, err := os.ReadFile(replayCasesPath)
	if err != nil {
		t.Fatalf("reading shared cases: %v", err)
	}
	var file replayCaseFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // a misspelled field must fail, not silently become empty
	if err := dec.Decode(&file); err != nil {
		t.Fatalf("parsing %s: %v", replayCasesPath, err)
	}
	if file.Version != 1 {
		t.Fatalf("version = %d, want 1", file.Version)
	}
	if file.MaxLength != maxReplayLen {
		t.Fatalf("max_length = %d, implementation uses %d", file.MaxLength, maxReplayLen)
	}
	if len(file.Cases) == 0 {
		t.Fatal("no cases")
	}

	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) {
			wants := 0
			for _, set := range []bool{c.Want != nil, c.WantLength != nil, c.TooLong} {
				if set {
					wants++
				}
			}
			if wants != 1 {
				t.Fatal("case needs exactly one of want, want_length, too_long")
			}
			censored := c.Censored
			if r := c.CensoredRepeat; r != nil {
				if censored != "" {
					t.Fatal("case has both censored and censored_repeat")
				}
				censored = strings.Repeat(r.Unit, r.Count)
			}
			var reply *replyRef
			if r := c.Reply; r != nil {
				reply = &replyRef{GuildID: r.GuildID, ChannelID: r.ChannelID, MessageID: r.MessageID, AuthorID: r.AuthorID}
			}

			got, ok := buildReplay(censored, reply)

			switch {
			case c.TooLong:
				if ok {
					t.Errorf("ok = true for %d code points, want too long", utf8.RuneCountInString(got))
				}
			case !ok:
				t.Errorf("ok = false (%d code points), want it to fit", utf8.RuneCountInString(got))
			case c.Want != nil && got != *c.Want:
				t.Errorf("replay =\n%q\nwant\n%q", got, *c.Want)
			case c.WantLength != nil && utf8.RuneCountInString(got) != *c.WantLength:
				t.Errorf("replay length = %d code points, want %d", utf8.RuneCountInString(got), *c.WantLength)
			}
		})
	}
}
