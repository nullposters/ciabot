package media

import (
	"slices"
	"testing"
)

func TestParseCookies(t *testing.T) {
	tests := []struct {
		name, raw string
		want      []cookie
	}{
		{"none", "", nil},
		{"yt-dlp's shape", fixtureCookies, []cookie{
			{"sid", "1%7Cabc%7Cdef", ".cdn.test", "/"},
			{"csrf", "AbCd-EfGh", ".cdn.test", "/"},
			{"chain", "aB/cD+eF==", ".cdn.test", "/"}, // came quoted
		}},
		{"attributes belong to the cookie before them", "a=1; Domain=.one.test; Path=/x; b=2; c=3; Path=/z", []cookie{
			{"a", "1", ".one.test", "/x"},
			{"b", "2", "", ""},
			{"c", "3", "", "/z"},
		}},
		{"attribute names in any case, the others ignored", "a=1; DOMAIN=.x.test; path=/p; Secure; HttpOnly; Expires=1900000000; Max-Age=5; Version=1; SameSite=Lax", []cookie{
			{"a", "1", ".x.test", "/p"},
		}},
		{"no spaces after the semicolons", "a=1;Domain=.x.test;b=2", []cookie{{"a", "1", ".x.test", ""}, {"b", "2", "", ""}}},
		{"a value keeps its = signs", "a=b=c==", []cookie{{"a", "b=c==", "", ""}}},
		{"an empty value", "a=; b=2", []cookie{{"a", "", "", ""}, {"b", "2", "", ""}}},
		{"an attribute with no cookie before it", "Domain=.x.test; a=1", []cookie{{"a", "1", "", ""}}},
		{"no name", "=1; Domain=.x.test; b=2", []cookie{{"b", "2", "", ""}}},
		{"a space in the name", "a b=1; c=2", []cookie{{"c", "2", "", ""}}},
		// Python writes a line break as \012 and a semicolon as \073: neither may come back out.
		{"a line break in the value", `a="x\015\012Evil: 1"; Domain=.x.test; b=2`, []cookie{{"b", "2", "", ""}}},
		{"a semicolon in the value", `a="x\073 evil=1"; Domain=.x.test; b=2`, []cookie{{"b", "2", "", ""}}},
		{"a control byte in the name", "a\x01=1; b=2", []cookie{{"b", "2", "", ""}}},
		{"DEL in the value", "a=\x7f; b=2", []cookie{{"b", "2", "", ""}}},
		{"a dropped cookie takes its attributes with it", "a=1; Domain=.one.test; b=\x00; Domain=.two.test; Path=/b", []cookie{{"a", "1", ".one.test", ""}}},
		{"a domain or path that can't be written counts as not given", "a=1; Domain=.x.test evil; Path=/\tp", []cookie{{"a", "1", "", ""}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseCookies(tt.raw); !slices.Equal(got, tt.want) {
				t.Errorf("parseCookies(%q) = %+v, want %+v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestUnquoteCookie(t *testing.T) {
	for in, want := range map[string]string{
		`plain`:            `plain`,
		`"aB/cD+eF=="`:     `aB/cD+eF==`,
		`""`:               ``,
		`"`:                `"`,
		`"open`:            `"open`,
		`close"`:           `close"`,
		`"a\"b\\c"`:        `a"b\c`,
		`"a\054b\073c"`:    `a,b;c`,
		`"\377\000"`:       "\xff\x00",
		`"\477"`:           `477`,   // not an octal byte: over 377
		`"\08"`:            `08`,    // not three octal digits
		`"\12"`:            `12`,    // too short for one
		`"tail\"`:          `tail\`, // a last backslash escapes nothing
		`"\\101"`:          `\101`,  // an escaped backslash, then digits
		`a\054b`:           `a\054b`,
		`"sp ace (x)<y>@"`: `sp ace (x)<y>@`,
	} {
		if got := unquoteCookie(in); got != want {
			t.Errorf("unquoteCookie(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCookieHeader(t *testing.T) {
	if got := cookieHeader(nil); got != "" {
		t.Errorf("cookieHeader(nil) = %q, want none", got)
	}
	if got := cookieHeader(parseCookies(fixtureCookies)); got != fixtureCookieHeader {
		t.Errorf("cookieHeader = %q, want %q: values unquoted, no attributes", got, fixtureCookieHeader)
	}
}

func TestFFmpegCookies(t *testing.T) {
	tests := []struct {
		name, raw, host, want string
	}{
		{"none", "", "v.cdn.test", ""},
		{"yt-dlp's domain and path", fixtureCookies, "v.cdn.test", fixtureFFmpegCookies},
		{"the format's host when yt-dlp gave no domain", "a=1; Path=/v; b=2; Domain=.x.test", "v.cdn.test",
			"a=1; path=/v; domain=v.cdn.test;\nb=2; path=/; domain=.x.test;"},
		{"neither a domain nor a host", "a=1; b=2; Domain=.x.test", "", "b=2; path=/; domain=.x.test;"},
		{"a host that can't be written", "a=1", "evil;.cdn.test", ""},
		{"control bytes never reach a line", "a=\"1\\012evil=2\"; Domain=.x.test; b=2; Domain=.x\x0b.test; Path=/\x00", "v.cdn.test",
			"b=2; path=/; domain=v.cdn.test;"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ffmpegCookies(parseCookies(tt.raw), tt.host); got != tt.want {
				t.Errorf("ffmpegCookies(%q, %q) =\n%q, want\n%q", tt.raw, tt.host, got, tt.want)
			}
		})
	}
}
