package web

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The private and CGNAT addresses below are neutral examples of each range,
// not addresses of a real network.
func TestAllowedHost(t *testing.T) {
	names := map[string]bool{"rumahnet.lan": true}
	for host, want := range map[string]bool{
		// Direct access by address: LAN, Tailscale, loopback.
		"192.168.1.10:8080":      true, // RFC 1918 192.168/16
		"10.20.30.40:8080":       true, // RFC 1918 10/8
		"172.16.5.9:8080":        true, // RFC 1918 172.16/12
		"172.31.255.1":           true,
		"100.64.0.10:8080":       true, // CGNAT / Tailscale 100.64/10
		"100.127.255.254":        true,
		"127.0.0.1:8080":         true,
		"localhost:8080":         true,
		"LOCALHOST":              true,
		"[::1]:8080":             true,
		"[fd7a:115c:a1e0::1]":    true, // Tailscale IPv6 (ULA)
		"[::ffff:10.0.0.5]:8080": true,
		// Listed names.
		"rumahnet.lan:8080": true,
		"RumahNet.LAN.":     true,
		// Rebinding and everything else.
		"evil.example:8080":         false,
		"evil.example":              false,
		"rumahnet.lan.evil.example": false,
		"192.0.2.1:8080":            false, // public range (documentation)
		"203.0.113.9":               false,
		"100.128.0.1:8080":          false, // just outside 100.64/10
		"172.32.0.1":                false, // just outside 172.16/12
		"[2001:db8::1]:8080":        false,
		"[fe80::1%25eth0]:8080":     false,
		"169.254.1.1":               false,
		"":                          false,
		":8080":                     false,
	} {
		if got := allowedHost(host, names); got != want {
			t.Errorf("allowedHost(%q) = %t, want %t", host, got, want)
		}
	}
}

func TestHostGuardRejectsRebinding(t *testing.T) {
	f := newFixture(t, true, func(o *Options) {
		o.AllowedHosts = append(o.AllowedHosts, "rumahnet.lan")
		o.TrustedOrigins = []string{"https://proxy.example"}
	})
	get := func(base, path string) resp { return f.do("GET", base+path, nil, nil, nil) }

	for _, base := range []string{"http://192.168.1.10:8080", "http://100.64.0.10:8080", "http://127.0.0.1:8080",
		"http://rumahnet.lan:8080", "https://proxy.example"} {
		if r := get(base, "/login"); r.code != 200 {
			t.Errorf("%s/login = %d", base, r.code)
		}
	}
	for _, base := range []string{"http://evil.example:8080", "http://192.0.2.1:8080", "http://100.128.0.1:8080"} {
		for _, p := range []string{"/login", "/api/status", "/healthz", "/assets/app.js"} {
			r := get(base, p)
			if r.code != http.StatusMisdirectedRequest || !strings.Contains(r.body, "ALLOWED_HOSTS") {
				t.Fatalf("%s%s = %d", base, p, r.code)
			}
			if r.h.Get("X-Frame-Options") != "DENY" || r.h.Get("Cache-Control") != "no-store" {
				t.Fatalf("421 without security headers: %v", r.h)
			}
		}
	}
	// A rebound page cannot sign in either, even with a valid token.
	c, tok := f.loginForm()
	r := f.do("POST", "http://evil.example:8080/login", url.Values{"username": {user}, "password": {pass}, "csrf": {tok}},
		[]*http.Cookie{c}, map[string]string{"Origin": "http://evil.example:8080"})
	if r.code != http.StatusMisdirectedRequest || cookie(r.set, sessionCookie) != nil {
		t.Fatalf("rebound login = %d", r.code)
	}
	if logs := f.logs.String(); !strings.Contains(logs, "unknown host rejected") || !strings.Contains(logs, "host=evil.example:8080") {
		t.Fatalf("log: %s", logs)
	}
}

func TestLogLimiter(t *testing.T) {
	var buf bytes.Buffer
	l := newLogLimiter(slog.New(slog.NewTextHandler(&buf, nil)), 3, time.Minute)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	for range 10 {
		l.Warn("rejected")
	}
	if n := strings.Count(buf.String(), "msg=rejected"); n != 3 {
		t.Fatalf("lines in first minute = %d", n)
	}
	now = now.Add(time.Minute)
	l.Warn("rejected")
	out := buf.String()
	if !strings.Contains(out, "lines dropped") || !strings.Contains(out, "count=7") || strings.Count(out, "msg=rejected") != 4 {
		t.Fatalf("after a minute:\n%s", out)
	}
}

// DI-1: a csrf cookie set by another service on the same host (cookies are
// not separated by port) no longer passes, because it is not signed.
func TestCSRFTokenMustBeSignedByThisProcess(t *testing.T) {
	f := newFixture(t, true)
	ses := f.session()
	planted := strings.Repeat("A", 43) + "." + strings.Repeat("B", 43)
	r := f.do("POST", lanBase+"/logout", url.Values{"csrf": {planted}},
		append(ses, &http.Cookie{Name: csrfCookie, Value: planted}), map[string]string{"Origin": "null"})
	if r.code != http.StatusForbidden {
		t.Fatalf("planted cookie logout = %d (audit probe D)", r.code)
	}
	// A token signed by another process (an older run) is refused too.
	other := newFixture(t, true)
	oc, otok := other.loginForm()
	if r := f.do("POST", lanBase+"/logout", url.Values{"csrf": {otok}}, append(ses, oc), nil); r.code != http.StatusForbidden {
		t.Fatalf("foreign-signed token = %d", r.code)
	}
	if r := f.do("GET", "/api/status", nil, ses, nil); r.code != 200 {
		t.Fatalf("session must survive: %d", r.code)
	}
	// The login page replaces an unsigned or foreign cookie with a fresh one.
	page := f.do("GET", "/login", nil, []*http.Cookie{oc}, nil)
	if c := cookie(page.set, csrfCookie); c == nil || c.Value == oc.Value || !f.srv.csrf.valid(c.Value) {
		t.Fatalf("login page kept a foreign token: %+v", c)
	}
	// The own token still works.
	c, tok := f.loginForm()
	if r := f.do("POST", lanBase+"/logout", url.Values{"csrf": {tok}}, append(ses, c), map[string]string{"Origin": "null"}); r.code != http.StatusSeeOther {
		t.Fatalf("own token logout = %d", r.code)
	}
}

func TestCSRFSigner(t *testing.T) {
	s, err := newCSRFSigner()
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.issue()
	if err != nil || len(tok) != csrfTokenLen || !s.valid(tok) {
		t.Fatalf("issue: %q %v", tok, err)
	}
	if tok2, _ := s.issue(); tok2 == tok {
		t.Fatal("tokens must be random")
	}
	nonce, sig, _ := strings.Cut(tok, ".")
	flip := func(s string) string {
		b := []byte(s)
		if b[0] == 'A' {
			b[0] = 'B'
		} else {
			b[0] = 'A'
		}
		return string(b)
	}
	for _, bad := range []string{"", nonce, nonce + ".", "." + sig, flip(nonce) + "." + sig, nonce + "." + flip(sig),
		nonce + "." + sig + "x", nonce + ":" + sig, strings.Repeat("A", 43) + "." + strings.Repeat("A", 43)} {
		if s.valid(bad) {
			t.Errorf("valid(%q) = true", bad)
		}
	}
	s2, _ := newCSRFSigner()
	if s2.valid(tok) {
		t.Fatal("another key accepted the token")
	}
}
