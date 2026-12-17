package syncroles

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

func TestWireContract(t *testing.T) {
	body, err := os.ReadFile("../../../../spec/roles-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	guild, channel := snowflake.ID(12345), snowflake.ID(67890)
	roles, ok := Decode(body, guild, channel)
	if !ok || !slices.Equal(roles, []string{"dossiers", "video"}) {
		t.Fatalf("decoded %v, %t", roles, ok)
	}
	encoded, err := Encode(guild, channel, roles)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, ok := Decode(encoded, guild, channel); !ok || !slices.Equal(decoded, roles) {
		t.Fatalf("round trip = %v, %t", decoded, ok)
	}
	for _, invalid := range []string{
		strings.Replace(string(body), "\"12345\"", "\"12346\"", 1),
		strings.Replace(string(body), "\"67890\"", "\"67891\"", 1),
		strings.Replace(string(body), "\"video\"", "\"dossiers\"", 1),
		strings.Replace(string(body), "\"video\"", "\"unknown\"", 1),
		strings.Replace(string(body), "1,", "2,", 1),
		strings.Repeat(" ", MaxSize) + string(body),
		"null",
		"{",
	} {
		if _, ok := Decode([]byte(invalid), guild, channel); ok {
			t.Errorf("accepted %q", invalid)
		}
	}
}

func TestClaimsResolveAndExpire(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	registry := Registry{}
	older := snowflake.New(now.Add(-2 * time.Minute))
	newer := snowflake.New(now.Add(-time.Minute))
	registry.Observe(99, older, []string{"video"})
	registry.Observe(10, older, []string{"video", "dossiers"})
	if got := registry.Owners(now); got["video"] != 10 || got["dossiers"] != 10 {
		t.Fatalf("owners %v", got)
	}
	registry.Observe(10, newer, []string{})
	registry.Observe(10, older, []string{"video", "dossiers"})
	if got := registry.Owners(now); got["video"] != 99 || got["dossiers"] != 0 {
		t.Fatalf("after withdrawal: %v", got)
	}
	if got := registry.Owners(now.Add(8 * time.Minute)); len(got) != 0 {
		t.Fatalf("expired roles %v", got)
	}
}

func TestParseRoleConfig(t *testing.T) {
	for _, c := range []struct {
		raw     string
		want    []string
		invalid bool
	}{
		{"", nil, false}, {"none", []string{}, false}, {"video, dossiers", []string{"dossiers", "video"}, false},
		{"video, video", nil, true}, {"other", nil, true}, {"none,video", nil, true},
	} {
		got, err := Parse(c.raw)
		if (err != nil) != c.invalid || (got == nil) != (c.want == nil) || !slices.Equal(got, c.want) {
			t.Errorf("Parse(%q) = %v, %v", c.raw, got, err)
		}
	}
}
