package store

import (
	"errors"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

func TestDossierCollectionLifecycle(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, t.TempDir()+"/dossier.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const guild, otherGuild, user, newcomer, channel, privateChannel = 1, 2, 10, 11, 20, 21
	now := time.Date(2026, 12, 12, 20, 0, 0, 0, time.UTC)
	cfg := DossierSettings{Channels: []snowflake.ID{channel, privateChannel}, ShareChannel: channel}
	if n, err := s.ActivateDossiers(ctx, guild, cfg, []snowflake.ID{user}, now); err != nil || n != 1 {
		t.Fatalf("activate = %d, %v", n, err)
	}
	topic := DossierTopic{Name: "running bit", Examples: []string{"this is still happening"}}
	if err := s.SetDossierTopics(ctx, guild, []DossierTopic{topic}); err != nil {
		t.Fatal(err)
	}

	a := DossierActivity{Guild: guild, User: user, Channel: channel, Message: 100,
		Sent: now.Add(time.Second), ReplyTo: newcomer, Redacted: true}
	if topics, err := s.RecordDossierActivity(ctx, a); err != nil || len(topics) != 1 || topics[0].Name != topic.Name {
		t.Fatalf("record = %+v, %v", topics, err)
	}
	if topics, err := s.RecordDossierActivity(ctx, a); err != nil || len(topics) != 0 {
		t.Fatalf("duplicate = %+v, %v", topics, err)
	}
	for range 2 {
		if _, err := s.RecordDossierScore(ctx, a, topic.Name); err != nil {
			t.Fatal(err)
		}
	}
	hidden := a
	hidden.Channel, hidden.Message = privateChannel, 101
	if _, err := s.RecordDossierActivity(ctx, hidden); err != nil {
		t.Fatal(err)
	}
	summary, err := s.ReadDossier(ctx, guild, user, []snowflake.ID{channel}, now)
	if err != nil || summary.Messages != 1 || summary.Redactions != 1 || summary.Scored != 1 ||
		summary.Topics[topic.Name] != 1 || summary.Replies[newcomer] != 1 || summary.Hours[20] != 1 {
		t.Fatalf("visible summary = %+v, %v", summary, err)
	}
	if _, err := s.ReadDossier(ctx, otherGuild, user, []snowflake.ID{channel}, now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other guild = %v", err)
	}
	if err := s.DeactivateDossiers(ctx, guild); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadDossier(ctx, guild, user, []snowflake.ID{channel}, now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled read = %v", err)
	}
	later := now.Add(time.Minute)
	if n, err := s.ActivateDossiers(ctx, guild, cfg, []snowflake.ID{user, newcomer}, later); err != nil || n != 1 {
		t.Fatalf("reactivate = %d, %v", n, err)
	}
	if _, err := s.ReadDossier(ctx, guild, newcomer, []snowflake.ID{channel}, later); !errors.Is(err, ErrNotFound) {
		t.Fatalf("newcomer enrolled on reactivation: %v", err)
	}
	if ok, err := s.AddDossierMember(ctx, guild, newcomer, later); !ok || err != nil {
		t.Fatalf("add = %t, %v", ok, err)
	}
	if ok, err := s.RemoveDossierMember(ctx, guild, user); !ok || err != nil {
		t.Fatalf("remove = %t, %v", ok, err)
	}
	if _, err := s.RecordDossierScore(ctx, hidden, topic.Name); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AddDossierMember(ctx, guild, user, later); !ok || err != nil {
		t.Fatalf("re-add = %t, %v", ok, err)
	}
	if _, err := s.RecordDossierActivity(ctx, a); err != nil {
		t.Fatal(err)
	}
	if summary, err := s.ReadDossier(ctx, guild, user, []snowflake.ID{channel}, later); err != nil || summary.Messages != 0 {
		t.Fatalf("removed activity revived = %+v, %v", summary, err)
	}
	fresh := a
	fresh.Sent, fresh.Message = later.Add(time.Second), 102
	if _, err := s.RecordDossierActivity(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneDossiers(ctx, later.AddDate(0, 0, DossierWindowDays)); err != nil {
		t.Fatal(err)
	}
	if summary, err := s.ReadDossier(ctx, guild, user, []snowflake.ID{channel}, later); err != nil || summary.Messages != 0 {
		t.Fatalf("old rows survived pruning = %+v, %v", summary, err)
	}
}
