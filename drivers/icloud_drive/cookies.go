package icloud_drive

import (
	"net/http"
	"strings"
)

// responseCookies parses the Set-Cookie headers of a response.
//
// Some gateways (seen on setup.icloud.com.cn) fold several cookies into one
// Set-Cookie line separated by commas. net/http keeps only the first cookie of
// such a line, which loses X-APPLE-WEBAUTH-TOKEN, so the lines are split first.
func responseCookies(h http.Header) []*http.Cookie {
	var out []*http.Cookie
	for _, line := range h.Values("Set-Cookie") {
		for _, part := range splitSetCookieLine(line) {
			if c := parseSetCookie(part); c != nil {
				out = append(out, c)
			}
		}
	}
	return out
}

// parseSetCookie parses one cookie. When net/http rejects it (for example an
// unusual byte in the value), the raw name=value pair is kept, because Apple
// only needs it sent back unchanged.
func parseSetCookie(s string) *http.Cookie {
	if c, err := http.ParseSetCookie(s); err == nil {
		return c
	}
	pair, _, _ := strings.Cut(s, ";")
	name, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
	name = strings.TrimSpace(name)
	if !ok || !isCookieToken(name) {
		return nil
	}
	return &http.Cookie{Name: name, Value: strings.TrimSpace(value)}
}

// splitSetCookieLine splits a folded Set-Cookie line at each comma, outside
// double quotes, that is followed by "name=". The comma in an Expires date
// ("Thu, 01 Jan 1970 ...") is not followed by "name=", so it is kept.
func splitSetCookieLine(line string) []string {
	var parts []string
	start, inQuote := 0, false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			inQuote = !inQuote
		case ',':
			if !inQuote && startsCookiePair(line[i+1:]) {
				parts = append(parts, line[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, line[start:])
	out := parts[:0]
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func startsCookiePair(s string) bool {
	s = strings.TrimLeft(s, " \t")
	i := 0
	for i < len(s) && isTokenByte(s[i]) {
		i++
	}
	return i > 0 && i < len(s) && s[i] == '='
}

func isCookieToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isTokenByte(s[i]) {
			return false
		}
	}
	return true
}

// isTokenByte reports whether b may appear in an RFC 7230 token.
func isTokenByte(b byte) bool {
	switch {
	case b >= '0' && b <= '9', b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", b) >= 0
}

func cookieNames(cookies []*http.Cookie) []string {
	names := make([]string, 0, len(cookies))
	for _, c := range cookies {
		names = append(names, c.Name)
	}
	return names
}
