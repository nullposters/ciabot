package bot

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/syncroles"
)

type roleAPI struct {
	fakeSyncAPI
	sent    chan discord.MessageCreate
	channel snowflake.ID
}

func (f *roleAPI) CreateMessage(channel snowflake.ID, msg discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	if channel != f.channel {
		return nil, errors.New("wrong channel")
	}
	f.sent <- msg
	return &discord.Message{ID: snowflake.New(syncTestNow)}, nil
}

func TestRoleHandshakeStartup(t *testing.T) {
	f := &roleAPI{sent: make(chan discord.MessageCreate, 1), channel: syncTestChannel}
	r, _, _ := newTestRunner(t, &f.fakeSyncAPI, nil)
	r.api = f
	r.roles = []string{"video"}
	r.roleGuild = syncTestGuild
	wrongGuild := r.startRoles(t.Context(), syncTestGuild+1, syncTestSelf)
	wrongGuild()
	select {
	case <-f.sent:
		t.Fatal("announced in another server")
	default:
	}
	stop := r.startRoles(t.Context(), syncTestGuild, syncTestSelf)
	defer stop()
	select {
	case msg := <-f.sent:
		if msg.AllowedMentions == nil || len(msg.AllowedMentions.Parse) != 0 || len(msg.Files) != 1 || msg.Files[0].Name != syncroles.Filename {
			t.Fatalf("unexpected announcement %+v", msg)
		}
		wire, err := io.ReadAll(msg.Files[0].Reader)
		if err != nil {
			t.Fatal(err)
		}
		if roles, ok := syncroles.Decode(wire, syncTestGuild, syncTestChannel); !ok || len(roles) != 1 || roles[0] != "video" {
			t.Fatalf("decoded %v, %t", roles, ok)
		}
	case <-time.After(time.Second):
		t.Fatal("no startup announcement")
	}
}

func TestRoleHandshakeReadsOnlyTrustedBotMessages(t *testing.T) {
	f := &fakeSyncAPI{}
	r, _, _ := newTestRunner(t, f, nil)
	r.rolePeers = []snowflake.ID{syncTestPeer}
	r.peers = []snowflake.ID{9999}
	wire, err := syncroles.Encode(syncTestGuild, syncTestChannel, []string{"dossiers"})
	if err != nil {
		t.Fatal(err)
	}
	fetches := 0
	r.fetch = func(_ context.Context, url string, limit int) ([]byte, error) {
		fetches++
		if limit != syncroles.MaxSize {
			t.Error("unexpected upload limit")
		}
		if url == "bad" {
			return bytes.Repeat([]byte(" "), limit+1), nil
		}
		return wire, nil
	}
	id := snowflake.New(syncTestNow.Add(-time.Minute))
	trusted := syncChannelMessage(id, syncTestPeer, syncroles.Filename)
	trusted.Author.Bot = true
	wrongChannel := trusted
	wrongChannel.ChannelID++
	user := trusted
	user.Author.Bot = false
	webhook := trusted
	webhook.WebhookID = &id
	outsider := trusted
	outsider.Author.ID = 9999
	oversized := trusted
	oversized.Attachments = []discord.Attachment{{Filename: syncroles.Filename, Size: syncroles.MaxSize + 1}}
	oldFormat := trusted
	oldFormat.Attachments = []discord.Attachment{{Filename: syncFileName, Size: 1}}
	for _, message := range []discord.Message{wrongChannel, user, webhook, outsider, oversized, oldFormat} {
		if err := r.readRoleMessage(t.Context(), syncTestGuild, syncTestSelf, message, syncroles.Registry{}); err != nil {
			t.Fatal(err)
		}
	}
	if fetches != 0 {
		t.Fatalf("fetched %d foreign messages", fetches)
	}
	f.messages = []discord.Message{trusted}
	registry := syncroles.Registry{}
	cursor, err := r.readRoles(t.Context(), syncTestGuild, syncTestSelf, syncTestNow, 0, registry)
	if err != nil || cursor != id || registry.Owners(syncTestNow)["dossiers"] != syncTestPeer {
		t.Fatalf("cursor %d, owners %v, err %v", cursor, registry.Owners(syncTestNow), err)
	}
	if _, err := r.readRoles(t.Context(), syncTestGuild, syncTestSelf, syncTestNow, cursor, registry); err != nil || fetches != 1 {
		t.Fatalf("re-read the same claim (%d fetches): %v", fetches, err)
	}
}
func (f *roleAPI) GetMessages(_ snowflake.ID, _, before, _ snowflake.ID, limit int, _ ...rest.RequestOpt) ([]discord.Message, error) {
	var page []discord.Message
	for i := len(f.messages) - 1; i >= 0 && len(page) < limit; i-- {
		if before == 0 || f.messages[i].ID < before {
			page = append(page, f.messages[i])
		}
	}
	return page, nil
}

func TestRoleHandshakeStartupReadsPastBusySyncPage(t *testing.T) {
	f := &roleAPI{}
	r, _, _ := newTestRunner(t, &f.fakeSyncAPI, nil)
	r.api = f
	r.rolePeers = []snowflake.ID{syncTestPeer}
	body, err := syncroles.Encode(syncTestGuild, syncTestChannel, []string{"dossiers"})
	if err != nil {
		t.Fatal(err)
	}
	r.fetch = func(_ context.Context, _ string, _ int) ([]byte, error) { return body, nil }
	base := snowflake.New(syncTestNow.Add(-time.Minute))
	first := syncChannelMessage(base, syncTestPeer, syncroles.Filename)
	first.Author.Bot = true
	f.messages = append(f.messages, first)
	for n := range syncPage + 1 {
		f.messages = append(f.messages, syncChannelMessage(base+snowflake.ID(n+1), syncTestPeer, syncFileName))
	}
	registry := syncroles.Registry{}
	last, err := r.readRoles(t.Context(), syncTestGuild, syncTestSelf, syncTestNow, 0, registry)
	if err != nil || last != base+syncPage+1 || registry.Owners(syncTestNow)["dossiers"] != syncTestPeer {
		t.Fatalf("history cursor %s and owners %v: %v", last, registry.Owners(syncTestNow), err)
	}
}
