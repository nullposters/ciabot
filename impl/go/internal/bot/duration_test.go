package bot

import (
	"errors"
	"testing"
	"time"
)

func TestParsePause(t *testing.T) {
	day := 24 * time.Hour
	tests := []struct {
		in      string
		want    time.Duration
		forever bool
	}{
		{in: "forever", forever: true},
		{in: "  FOREVER ", forever: true},
		{in: "30m", want: 30 * time.Minute},
		{in: "45s", want: 45 * time.Second},
		{in: "2h", want: 2 * time.Hour},
		{in: "1h30m", want: 90 * time.Minute},
		{in: "2d 12h", want: 60 * time.Hour},
		{in: "2W", want: 14 * day},
		{in: "90m", want: 90 * time.Minute},
		{in: "36500d", want: maxPause},
		{in: "0000000000000000000000000002h", want: 2 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, forever, err := parsePause(tt.in)
			if err != nil || got != tt.want || forever != tt.forever {
				t.Errorf("parsePause(%q) = %v, %v, %v; want %v, %v, nil", tt.in, got, forever, err, tt.want, tt.forever)
			}
		})
	}
}

func TestParsePauseRejects(t *testing.T) {
	for _, in := range []string{"", "  ", "soon", "10", "h", "5x", "1.5h", "-1h", "1h-", "0m", "0d0h", "36501d", "99999999999999999999w",
		"31536000000000000000s", "9787516600300943786s", "3153600000000000001s", "00000000000000000000000000000000000000000000000001h0s99999999999999999999999999999m"} {
		t.Run(in, func(t *testing.T) {
			_, _, err := parsePause(in)
			var ue userError
			if !errors.As(err, &ue) || ue.msg == "" {
				t.Errorf("parsePause(%q) error = %v, want a userError", in, err)
			}
		})
	}
}
