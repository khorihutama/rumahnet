package web

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// lanBase is how a phone on the LAN reaches the dashboard: plain HTTP to a
// private address, where browsers send no Sec-Fetch-Site header.
const lanBase = "http://192.0.2.199:8080"

type csrfMode int

const (
	csrfValid csrfMode = iota
	csrfNoField
	csrfWrongField
	csrfNoCookie
)

// postLogin sends a real login (right credentials) to lanBase with the
// given headers, so the status shows what the origin check and the CSRF
// check decided: 303 signed in, 403 refused.
func (f *fixture) postLogin(hdr map[string]string, mode csrfMode) resp {
	f.t.Helper()
	c, tok := f.loginForm()
	form := url.Values{"username": {user}, "password": {pass}, "csrf": {tok}}
	cookies := []*http.Cookie{c}
	switch mode {
	case csrfNoField:
		form.Del("csrf")
	case csrfWrongField:
		form.Set("csrf", strings.Repeat("C", 43))
	case csrfNoCookie:
		cookies = nil
	}
	return f.do("POST", lanBase+"/login", form, cookies, hdr)
}

func TestOriginGuardOnPlainHTTPLAN(t *testing.T) {
	cases := []struct {
		name string
		hdr  map[string]string
		csrf csrfMode
		want int
	}{
		// The reported bug: plain HTTP to a LAN/Tailscale address.
		{"origin matches host, no fetch metadata", map[string]string{"Origin": lanBase}, csrfValid, http.StatusSeeOther},
		{"origin null, no fetch metadata", map[string]string{"Origin": "null"}, csrfValid, http.StatusSeeOther},
		{"no origin, no fetch metadata", nil, csrfValid, http.StatusSeeOther},
		{"loopback browser, same-origin", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": lanBase}, csrfValid, http.StatusSeeOther},
		{"typed address, none", map[string]string{"Sec-Fetch-Site": "none"}, csrfValid, http.StatusSeeOther},

		// Origin null or absent passes the guard only to meet the CSRF token.
		{"origin null, csrf field missing", map[string]string{"Origin": "null"}, csrfNoField, http.StatusForbidden},
		{"origin null, csrf field wrong", map[string]string{"Origin": "null"}, csrfWrongField, http.StatusForbidden},
		{"origin null, csrf cookie missing", map[string]string{"Origin": "null"}, csrfNoCookie, http.StatusForbidden},
		{"no origin, csrf field wrong", nil, csrfWrongField, http.StatusForbidden},

		// Cross-site, refused even with a valid token.
		{"fetch metadata cross-site", map[string]string{"Sec-Fetch-Site": "cross-site"}, csrfValid, http.StatusForbidden},
		{"fetch metadata cross-site, origin null", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "null"}, csrfValid, http.StatusForbidden},
		{"fetch metadata same-site", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "http://192.0.2.199:9090"}, csrfValid, http.StatusForbidden},
		{"fetch metadata unknown value", map[string]string{"Sec-Fetch-Site": "same-originx"}, csrfValid, http.StatusForbidden},
		{"evil origin", map[string]string{"Origin": "https://evil.example"}, csrfValid, http.StatusForbidden},
		{"other port", map[string]string{"Origin": "http://192.0.2.199:9090"}, csrfValid, http.StatusForbidden},
		{"same host, https scheme", map[string]string{"Origin": "https://192.0.2.199:8080"}, csrfValid, http.StatusForbidden},
		{"host without port", map[string]string{"Origin": "http://192.0.2.199"}, csrfValid, http.StatusForbidden},
		{"origin with path", map[string]string{"Origin": lanBase + "/login"}, csrfValid, http.StatusForbidden},
		{"origin with user", map[string]string{"Origin": "http://x@192.0.2.199:8080"}, csrfValid, http.StatusForbidden},
		{"origin not a URL", map[string]string{"Origin": "garbage"}, csrfValid, http.StatusForbidden},
		{"origin with other scheme", map[string]string{"Origin": "file://192.0.2.199:8080"}, csrfValid, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, true)
			r := f.postLogin(tc.hdr, tc.csrf)
			if r.code != tc.want {
				t.Fatalf("POST /login = %d, want %d: %s", r.code, tc.want, r.body)
			}
			if signedIn := cookie(r.set, sessionCookie) != nil; signedIn != (tc.want == http.StatusSeeOther) {
				t.Fatalf("session cookie set = %t", signedIn)
			}
			if strings.Contains(r.body, "browser is out of date") {
				t.Fatalf("stdlib CrossOriginProtection still in the chain: %s", r.body)
			}
		})
	}
}

func TestOriginGuardTrustedOrigins(t *testing.T) {
	trusted := func(o *Options) { o.TrustedOrigins = []string{"https://rumahnet.example", "http://192.0.2.199:8443"} }
	cases := []struct {
		name string
		hdr  map[string]string
		want int
	}{
		{"trusted proxy, no fetch metadata", map[string]string{"Origin": "https://rumahnet.example"}, http.StatusSeeOther},
		{"trusted proxy, cross-site", map[string]string{"Origin": "https://rumahnet.example", "Sec-Fetch-Site": "cross-site"}, http.StatusSeeOther},
		{"trusted proxy, same-site", map[string]string{"Origin": "https://rumahnet.example", "Sec-Fetch-Site": "same-site"}, http.StatusSeeOther},
		{"second trusted entry", map[string]string{"Origin": "http://192.0.2.199:8443"}, http.StatusSeeOther},
		{"host still works", map[string]string{"Origin": lanBase}, http.StatusSeeOther},
		{"untrusted origin", map[string]string{"Origin": "https://other.example"}, http.StatusForbidden},
		{"untrusted, cross-site", map[string]string{"Origin": "https://other.example", "Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"trusted host, other scheme", map[string]string{"Origin": "http://rumahnet.example"}, http.StatusForbidden},
		{"trusted host, other port", map[string]string{"Origin": "https://rumahnet.example:8443"}, http.StatusForbidden},
		{"suffix of trusted host", map[string]string{"Origin": "https://evilrumahnet.example"}, http.StatusForbidden},
		{"cross-site without origin", map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, true, trusted)
			if r := f.postLogin(tc.hdr, csrfValid); r.code != tc.want {
				t.Fatalf("POST /login = %d, want %d", r.code, tc.want)
			}
		})
	}
	// A trusted origin still needs the CSRF token.
	f := newFixture(t, true, trusted)
	if r := f.postLogin(map[string]string{"Origin": "https://rumahnet.example"}, csrfWrongField); r.code != http.StatusForbidden {
		t.Fatalf("trusted origin with a wrong token = %d", r.code)
	}
}

func TestOriginGuardTLSRequest(t *testing.T) {
	f := newFixture(t, true)
	c, tok := f.loginForm()
	post := func(origin string) int {
		form := url.Values{"username": {user}, "password": {pass}, "csrf": {tok}}
		r := httptest.NewRequest("POST", "https://192.0.2.199:8080/login", strings.NewReader(form.Encode()))
		r.TLS = &tls.ConnectionState{}
		r.RemoteAddr = f.addr
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		r.AddCookie(c)
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, r)
		return rec.Code
	}
	if code := post("https://192.0.2.199:8080"); code != http.StatusSeeOther {
		t.Fatalf("https origin over TLS = %d", code)
	}
	if code := post("http://192.0.2.199:8080"); code != http.StatusForbidden {
		t.Fatalf("http origin over TLS = %d", code)
	}
}

func TestOriginGuardLogout(t *testing.T) {
	f := newFixture(t, true)
	ses := f.session()
	c, tok := f.loginForm()
	cookies := append(ses, c)
	logout := func(hdr map[string]string, token string) int {
		return f.do("POST", lanBase+"/logout", url.Values{"csrf": {token}}, cookies, hdr).code
	}
	if code := logout(map[string]string{"Sec-Fetch-Site": "cross-site"}, tok); code != http.StatusForbidden {
		t.Fatalf("cross-site logout = %d", code)
	}
	if code := logout(map[string]string{"Origin": "https://evil.example"}, tok); code != http.StatusForbidden {
		t.Fatalf("cross-origin logout = %d", code)
	}
	if code := logout(map[string]string{"Origin": "null"}, ""); code != http.StatusForbidden {
		t.Fatalf("origin null logout without token = %d", code)
	}
	if r := f.do("GET", "/api/status", nil, ses, nil); r.code != 200 {
		t.Fatalf("session must survive the refused logouts: %d", r.code)
	}
	if code := logout(map[string]string{"Origin": "null"}, tok); code != http.StatusSeeOther {
		t.Fatalf("origin null logout with token = %d", code)
	}
	if r := f.do("GET", "/api/status", nil, ses, nil); r.code != http.StatusUnauthorized {
		t.Fatalf("session after logout = %d", r.code)
	}
}

// Every unsafe route must check the CSRF token itself, because the guard
// lets Origin null through. POST /login and POST /logout are the only ones.
func TestOnlyCSRFCheckedRoutesAcceptUnsafeMethods(t *testing.T) {
	f := newFixture(t, true)
	ses := f.session()
	null := map[string]string{"Origin": "null"}
	for _, p := range []string{"/login", "/logout"} {
		if r := f.do("POST", lanBase+p, url.Values{}, ses, null); r.code != http.StatusForbidden {
			t.Fatalf("POST %s without token = %d", p, r.code)
		}
	}
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		for _, p := range []string{"/", "/api/status", "/api/traffic", "/api/history", "/healthz", "/assets/app.css"} {
			r := f.do(m, lanBase+p, url.Values{}, ses, null)
			if r.code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s = %d, want 405", m, p, r.code)
			}
		}
	}
}

func TestOriginGuardAllowsSafeMethodsAndLogsRejections(t *testing.T) {
	f := newFixture(t, true)
	cross := map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}
	if r := f.do("GET", lanBase+"/login", nil, nil, cross); r.code != 200 {
		t.Fatalf("cross-site GET /login = %d", r.code)
	}
	if r := f.do("HEAD", lanBase+"/healthz", nil, nil, cross); r.code == http.StatusForbidden {
		t.Fatalf("cross-site HEAD = %d", r.code)
	}

	c, tok := f.loginForm()
	r := f.do("POST", lanBase+"/login", url.Values{"username": {user}, "password": {pass}, "csrf": {tok}},
		[]*http.Cookie{c}, map[string]string{"Origin": "https://evil.example"})
	if r.code != http.StatusForbidden || !strings.Contains(r.body, "lintas situs") || r.h.Get("Cache-Control") != "no-store" {
		t.Fatalf("refusal: %d %q", r.code, r.body)
	}
	logs := f.logs.String()
	for _, want := range []string{"dashboard cross-origin request rejected", "method=POST", "path=/login",
		"sec_fetch_site=absent", "origin=https://evil.example", "host=192.0.2.199:8080", "client=192.0.2.50"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log lacks %q:\n%s", want, logs)
		}
	}
	for _, secret := range []string{tok, pass, csrfCookie} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log leaks %q", secret)
		}
	}

	f.logs.Reset()
	f.postLogin(map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": strings.Repeat("x", 5000)}, csrfValid)
	if logs := f.logs.String(); !strings.Contains(logs, "sec_fetch_site=cross-site") || len(logs) > 1000 {
		t.Fatalf("long header not clipped (%d bytes): %.300s", len(logs), logs)
	}
}

func TestSameOrigin(t *testing.T) {
	r := httptest.NewRequest("POST", lanBase+"/login", nil)
	for origin, want := range map[string]bool{
		lanBase:                        true,
		"HTTP://192.0.2.199:8080":      true, // url.Parse lowers the scheme
		"http://192.0.2.199:8080/":     false,
		"http://192.0.2.199:8080?x":    false,
		"http://192.0.2.199:8080#x":    false,
		"http://192.0.2.199:80":        false,
		"//192.0.2.199:8080":           false,
		"null":                         false,
		"":                             false,
		"http://192.0.2.199:8080:8080": false,
	} {
		if got := sameOrigin(origin, r); got != want {
			t.Errorf("sameOrigin(%q) = %t, want %t", origin, got, want)
		}
	}
}
