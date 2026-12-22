package media

import "strings"

// cookie is one of the cookies yt-dlp gives with a format. The site set them while yt-dlp read the
// post, and its CDN wants them back: TikTok's answers 403 without.
type cookie struct{ name, value string }

// parseCookies reads a format's cookies the way yt-dlp writes them: "name=value; Domain=.x; Path=/;
// Secure; Expires=N; name2=...", each cookie followed by its own attributes and its value quoted
// the way Python's http.cookies quotes. Python writes a ";" inside a value as \073, so a raw one
// always separates. The attributes aren't needed: the cookies only go with their own format's
// address. A cookie that could end a header is dropped.
func parseCookies(raw string) []cookie {
	var out []cookie
	for _, part := range strings.Split(raw, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue // a flag, like Secure
		}
		switch strings.ToLower(name) {
		case "domain", "path", "expires", "max-age", "version", "samesite":
			continue
		}
		value = unquoteCookie(value)
		if name == "" || strings.Contains(name, " ") || breaksCookie(name) || breaksCookie(value) {
			continue
		}
		out = append(out, cookie{name, value})
	}
	return out
}

// breaksCookie: s holds a control byte or a ";", which would end the header or the cookie.
func breaksCookie(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c == 0x7f || c == ';' {
			return true
		}
	}
	return false
}

// unquoteCookie undoes Python's http.cookies quoting: a value in "..." loses the quotes, and inside
// them \ooo (octal, 000 to 377) is that byte and \x is x.
func unquoteCookie(v string) string {
	if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return v
	}
	v = v[1 : len(v)-1]
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		switch {
		case v[i] != '\\' || i+1 == len(v):
			b.WriteByte(v[i])
		case i+3 < len(v) && v[i+1] >= '0' && v[i+1] <= '3' && octal(v[i+2]) && octal(v[i+3]):
			b.WriteByte((v[i+1]-'0')<<6 | (v[i+2]-'0')<<3 | (v[i+3] - '0'))
			i += 3
		default:
			b.WriteByte(v[i+1])
			i++
		}
	}
	return b.String()
}

func octal(c byte) bool { return c >= '0' && c <= '7' }

// cookieHeader is the Cookie header for Go's own request, "" without cookies.
func cookieHeader(cs []cookie) string {
	pairs := make([]string, len(cs))
	for i, c := range cs {
		pairs[i] = c.name + "=" + c.value
	}
	return strings.Join(pairs, "; ")
}
