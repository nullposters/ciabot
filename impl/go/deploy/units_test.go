package deploy_test

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// directives returns the values a unit file gives a key, in order.
func directives(t *testing.T, file, key string) []string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), key+"="); ok {
			out = append(out, v)
		}
	}
	return out
}

func TestBotUnitHasItsLimits(t *testing.T) {
	for _, key := range []string{"MemoryMax", "MemorySwapMax", "TasksMax", "IPAddressDeny"} {
		if v := directives(t, "ciabot.service.example", key); len(v) != 1 || v[0] == "" {
			t.Errorf("%s = %q, want one value", key, v)
		}
	}
	// A Go program that crashes exits with 2, as the bot does for a bad configuration.
	if v := directives(t, "ciabot.service.example", "RestartPreventExitStatus"); len(v) != 0 {
		t.Errorf("RestartPreventExitStatus = %q, want none: it would leave a crashed bot down", v)
	}
	for key, want := range map[string]string{
		"PrivateTmp":  "yes",
		"DynamicUser": "yes",
		// systemd's default stops the bot when one of its tools runs out of memory.
		"OOMPolicy": "continue",
		// With a limit, an outage at startup leaves the bot down for good.
		"StartLimitIntervalSec": "0",
		// Shorter, and a bot that can't start may log in to Discord over 1,000 times a day, twice per
		// start with sync. Discord then resets its token.
		"RestartSec": "5min",
	} {
		if v := directives(t, "ciabot.service.example", key); !slices.Equal(v, []string{want}) {
			t.Errorf("%s = %q, want %q", key, v, want)
		}
	}
}

// The address lists are written out in three files, since a unit can't include another.
func TestUnitsBlockTheSameAddresses(t *testing.T) {
	for _, key := range []string{"IPAddressDeny", "IPAddressAllow"} {
		want := directives(t, "ciabot.service.example", key)
		for _, file := range []string{"ciabot-updater.service", "ciabot.service.d/egress.conf"} {
			if got := directives(t, file, key); !slices.Equal(got, want) {
				t.Errorf("%s in %s = %q, in ciabot.service.example %q", key, file, got, want)
			}
		}
	}
}
