// Package syncroles implements the opt-in startup role handshake in spec 13.7.
package syncroles

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/snowflake/v2"
)

const (
	Filename = "roles.json"
	MaxSize  = 1024
	Lease    = 10 * time.Minute
	Refresh  = 5 * time.Minute
	Poll     = 30 * time.Second
)

var known = []string{"dossiers", "video"}

// Parse returns nil when the handshake is off and an empty, non-nil list for an observer.
func Parse(value string) ([]string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	if value == "none" {
		return []string{}, nil
	}
	roles := strings.Split(value, ",")
	for i, role := range roles {
		roles[i] = strings.TrimSpace(role)
	}
	if !valid(roles) {
		return nil, fmt.Errorf("use a comma-separated list of dossiers and video, or none")
	}
	slices.Sort(roles)
	return roles, nil
}

type announcement struct {
	Version int      `json:"ciabot_roles"`
	Server  string   `json:"server"`
	Channel string   `json:"channel"`
	Roles   []string `json:"roles"`
}

func Encode(guild, channel snowflake.ID, roles []string) ([]byte, error) {
	return json.Marshal(announcement{1, guild.String(), channel.String(), roles})
}

func Decode(body []byte, guild, channel snowflake.ID) ([]string, bool) {
	var a announcement
	if len(body) > MaxSize || !utf8.Valid(body) || json.Unmarshal(body, &a) != nil || a.Version != 1 ||
		a.Server != guild.String() || a.Channel != channel.String() || !valid(a.Roles) {
		return nil, false
	}
	return a.Roles, true
}

func valid(roles []string) bool {
	if roles == nil || len(roles) > len(known) {
		return false
	}
	for i, role := range roles {
		if !slices.Contains(known, role) || slices.Contains(roles[:i], role) {
			return false
		}
	}
	return true
}

type claim struct {
	message snowflake.ID
	roles   []string
}

// Registry retains the newest claim from each authenticated bot. It is used by one poll loop.
type Registry map[snowflake.ID]claim

func (r Registry) Observe(author, message snowflake.ID, roles []string) {
	if message > r[author].message {
		r[author] = claim{message, roles}
	}
}

// Owners returns the lowest-ID live claimant for each role. Missing keys are unclaimed.
func (r Registry) Owners(now time.Time) map[string]snowflake.ID {
	owners := map[string]snowflake.ID{}
	for author, c := range r {
		if !c.message.Time().After(now.Add(-Lease)) {
			continue
		}
		for _, role := range c.roles {
			if current := owners[role]; current == 0 || author < current {
				owners[role] = author
			}
		}
	}
	return owners
}
