package tui

import (
	"net"
	"regexp"
	"strings"
)

var (
	// A connection string: scheme://[user[:password]@]host[:port][/rest].
	dsnRE = regexp.MustCompile(`\b([a-z][a-z0-9+.-]*)://(?:([^\s:@/]+)(?::[^\s@/]*)?@)?(\[[0-9a-fA-F:]+\]|[^\s:/@,;)]+)(:\d{1,5})?`)
	// A bare address with a port, as in a job's title: db1.internal:5432 or
	// 10.0.0.12:5432. The host needs a dot, so times like 12:30 are left.
	hostPortRE = regexp.MustCompile(`\b((?:[A-Za-z0-9-]+\.)+[A-Za-z0-9-]+):(\d{2,5})\b`)
)

// MaskAddresses shortens the users and hosts in s, so screenshots, shared
// screens and terminal scrollback do not carry them: a connection string
// postgresql://postgres@db-prod-1.internal:5432/shop shows as
// postgresql://po•••@db-prod-1.•••:5432/shop, and 10.20.30.40:5432 as
// 10.20.•.•:5432. A password is always dropped. Ports and database names
// stay, so you can still tell targets apart.
func MaskAddresses(s string) string {
	s = dsnRE.ReplaceAllStringFunc(s, func(m string) string {
		p := dsnRE.FindStringSubmatch(m)
		out := p[1] + "://"
		if p[2] != "" {
			out += maskUser(p[2]) + "@"
		}
		return out + maskHost(p[3]) + p[4]
	})
	return hostPortRE.ReplaceAllStringFunc(s, func(m string) string {
		p := hostPortRE.FindStringSubmatch(m)
		return maskHost(p[1]) + ":" + p[2]
	})
}

// ShowAddresses is MaskAddresses' reveal: users and hosts in full, but
// still no password.
func ShowAddresses(s string) string {
	return dsnRE.ReplaceAllStringFunc(s, func(m string) string {
		p := dsnRE.FindStringSubmatch(m)
		out := p[1] + "://"
		if p[2] != "" {
			out += p[2] + "@"
		}
		return out + p[3] + p[4]
	})
}

func maskUser(u string) string {
	if strings.Contains(u, "•") {
		return u
	}
	r := []rune(u)
	if len(r) <= 2 {
		return "•••"
	}
	return string(r[:2]) + "•••"
}

func maskHost(h string) string {
	if strings.HasSuffix(h, "•") || strings.Contains(h, "•••") {
		return h
	}
	if ip := net.ParseIP(strings.Trim(h, "[]")); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			parts := strings.Split(v4.String(), ".")
			return parts[0] + "." + parts[1] + ".•.•"
		}
		return "[•••]"
	}
	if first, _, ok := strings.Cut(h, "."); ok {
		return first + ".•••"
	}
	r := []rune(h)
	if len(r) <= 3 {
		return h
	}
	return string(r[:3]) + "•••"
}
