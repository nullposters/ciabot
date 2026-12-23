//go:build !race

// The race detector reports disgo's gateway here: closing it races with its own heartbeat setup.

package bot

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// toServer sends every request to one server, whatever its host.
type toServer struct {
	addr string
	next http.RoundTripper
}

func (s toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = "http", s.addr
	return s.next.RoundTrip(r)
}

// fakeDiscord is as much of Discord's gateway and REST API as one bot in server 100 needs, with the
// sync channel 200. The bot is user 300.
type fakeDiscord struct {
	addr string
	// push has the gateway messages to send once the bot is connected.
	push chan string
	// connected is closed when the bot has read the sync channel, listing when it asks for the
	// server's stickers. It gets them when list is closed.
	connected, listing, list chan struct{}

	connectedOnce, listingOnce sync.Once

	mu     sync.Mutex
	events []string
}

func (f *fakeDiscord) note(what string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, what)
}

func (f *fakeDiscord) noted() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.events, "\n")
}

func (f *fakeDiscord) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if strings.HasPrefix(path, "/ws") {
		f.gateway(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(path, "/gateway"):
		fmt.Fprintf(w, `{"url":"ws://%s/ws"}`, f.addr)
	case strings.HasSuffix(path, "/stickers"):
		f.listingOnce.Do(func() { close(f.listing) })
		<-f.list
		io.WriteString(w, `[{"id":"55","name":"cat","type":2,"format_type":1}]`)
	case strings.HasSuffix(path, "/callback"):
		if strings.Contains(string(body), "busy") {
			f.note("busy answer")
		}
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(path, "/channels/200/messages") && r.Method == http.MethodGet:
		io.WriteString(w, `[]`)
		f.connectedOnce.Do(func() { close(f.connected) })
	case strings.HasSuffix(path, "/channels/200/messages"):
		if strings.Contains(string(body), "tracking_sticker") && strings.Contains(string(body), "55") {
			f.note("change synced")
		}
		io.WriteString(w, `{"id":"900","channel_id":"200"}`)
	default:
		io.WriteString(w, `[]`)
	}
}

func (f *fakeDiscord) gateway(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	// disgo asks for one zstd stream. This is its header, for a 2 MB window; each message is then a
	// block that isn't compressed.
	header := []byte{0x28, 0xB5, 0x2F, 0xFD, 0x00, 0x58}
	send := func(msg string) {
		block := binary.LittleEndian.AppendUint32(nil, uint32(len(msg))<<3)[:3]
		conn.WriteMessage(websocket.BinaryMessage, append(append(header, block...), msg...))
		header = nil
	}
	send(`{"op":10,"d":{"heartbeat_interval":40000}}`)
	conn.ReadMessage() // identify
	send(`{"op":0,"s":1,"t":"READY","d":{"v":10,"user":{"id":"300","username":"b"},"guilds":[{"id":"100","unavailable":true}],
		"session_id":"s","resume_gateway_url":"ws://127.0.0.1:1","application":{"id":"300","flags":0}}}`)
	send(`{"op":0,"s":2,"t":"GUILD_CREATE","d":{"id":"100","name":"g","owner_id":"9","joined_at":"2024-01-01T00:00:00Z","member_count":1,
		"roles":[{"id":"100","name":"@everyone","permissions":"0"},{"id":"101","name":"bot","permissions":"8"}],
		"channels":[{"id":"200","type":0,"name":"sync","permission_overwrites":[]}],
		"members":[{"user":{"id":"300","username":"b","bot":true},"roles":["101"]}],
		"presences":[],"emojis":[],"stickers":[],"threads":[],"stage_instances":[],"guild_scheduled_events":[],"soundboard_sounds":[],"voice_states":[]}}`)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				f.note("gateway closed")
				return
			}
		}
	}()
	for {
		select {
		case msg := <-f.push:
			send(msg)
		case <-closed:
			return
		}
	}
}

// slash is the gateway message for a slash command from a mod.
func slash(name, options string) string {
	return fmt.Sprintf(`{"op":0,"s":3,"t":"INTERACTION_CREATE","d":{"id":"1","application_id":"300","type":2,"token":"t","version":1,
		"guild_id":"100","channel":{"id":"200","type":0},
		"member":{"user":{"id":"7","username":"mod"},"permissions":"8","roles":[],"joined_at":"2024-01-01T00:00:00Z"},
		"data":{"id":"3","type":1,"name":%q,"options":[%s]}}}`, name, options)
}

// What a command that's still running at shutdown changes goes out to the other bots, and commands
// that come later are answered, before the gateway closes.
func TestShutdownOrder(t *testing.T) {
	f := &fakeDiscord{push: make(chan string), connected: make(chan struct{}), listing: make(chan struct{}), list: make(chan struct{})}
	srv := httptest.NewServer(f)
	defer srv.Close()
	f.addr = srv.Listener.Addr().String()
	var release sync.Once
	defer release.Do(func() { close(f.list) })
	// Nothing in here may reach the real Discord.
	old := http.DefaultTransport
	http.DefaultTransport = toServer{f.addr, srv.Client().Transport}
	defer func() { http.DefaultTransport = old }()

	path := filepath.Join(t.TempDir(), "test.db")
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan struct{})
	var runErr error
	go func() {
		defer close(ended)
		cfg := config.Config{Token: "MzAw.made.up", YtDlp: "off", DBPath: path, SyncChannelID: 200, SyncAct: true}
		runErr = run(ctx, cfg, st, slog.New(slog.DiscardHandler), Build{}, false)
	}()
	soon(t, "the bot never read the sync channel", f.connected)
	f.push <- slash(adminCommandName, `{"name":"embeds","type":2,"options":[{"name":"sticker","type":1,"options":[{"name":"sticker","type":3,"value":"cat"}]}]}`)
	soon(t, "the command never ran", f.listing)

	cancel()
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(f.noted(), "busy answer"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("commands during shutdown get no answer")
		}
		select {
		case f.push <- slash(userCommandName, `{"name":"status","type":1}`):
		case <-ended:
			t.Fatalf("the bot stopped without waiting for the command: %v\n%s", runErr, f.noted())
		}
	}
	release.Do(func() { close(f.list) })
	soon(t, "the bot never stopped", ended)
	if runErr != nil {
		t.Error(runErr)
	}
	if s, err := st.Settings(context.Background(), 100); err != nil || s.TrackingSticker != 55 {
		t.Errorf("sticker = %v, %v; want the command's", s.TrackingSticker, err)
	}
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(f.noted(), "gateway closed") && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	got := f.noted()
	if synced, closed := strings.Index(got, "change synced"), strings.Index(got, "gateway closed"); synced < 0 || closed < synced {
		t.Errorf("the change didn't go out before the gateway closed:\n%s", got)
	}
}
