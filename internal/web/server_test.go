package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/khorihutama/rumahnet/internal/alert"
	"github.com/khorihutama/rumahnet/internal/ont"
	"github.com/khorihutama/rumahnet/internal/status"
	"github.com/khorihutama/rumahnet/internal/store"
)

const (
	user = "admin"
	pass = "correct horse battery"
)

var wib = time.FixedZone("WIB", 7*3600)

type fixture struct {
	t    *testing.T
	srv  *Server
	now  time.Time
	st   *status.Store
	db   *store.Store
	logs *bytes.Buffer
	addr string // RemoteAddr of the next request
}

func newFixture(t *testing.T, withLogin bool, mods ...func(*Options)) *fixture {
	t.Helper()
	f := &fixture{t: t, now: time.Date(2026, 12, 11, 12, 0, 0, 0, wib), logs: &bytes.Buffer{}, addr: "192.0.2.50:51000"}
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(t.TempDir(), "r.db"), Retention: 30 * 24 * time.Hour, Location: wib})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.db = db
	f.st = status.NewStore(time.Minute)
	f.st.SetClock(func() time.Time { return f.now })
	o := Options{Status: f.st, Store: db, Limits: alert.DefaultConfig(), Version: "test", Now: func() time.Time { return f.now },
		Log: slog.New(slog.NewTextHandler(f.logs, nil)),
		// httptest.NewRequest defaults to Host example.com; 192.0.2.199 stands
		// in for a LAN name in the origin tests. Private, loopback and CGNAT
		// addresses pass without a list (see host_test.go).
		AllowedHosts: []string{"example.com", "192.0.2.199"}}
	if withLogin {
		o.User, o.Password = user, pass
	}
	for _, m := range mods {
		m(&o)
	}
	f.srv, err = New(o)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

type resp struct {
	code int
	h    http.Header
	body string
	set  []*http.Cookie
}

func (f *fixture) do(method, path string, form url.Values, cookies []*http.Cookie, hdr map[string]string) resp {
	f.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, path, body)
	r.RemoteAddr = f.addr
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, r)
	res := rec.Result()
	return resp{code: rec.Code, h: rec.Header(), body: rec.Body.String(), set: res.Cookies()}
}

func cookie(cs []*http.Cookie, name string) *http.Cookie {
	for _, c := range cs {
		if c.Name == name {
			return c
		}
	}
	return nil
}

var csrfInput = regexp.MustCompile(`name="csrf" value="([A-Za-z0-9_-]{43}\.[A-Za-z0-9_-]{43})"`)

// loginForm loads /login and returns the CSRF cookie and token.
func (f *fixture) loginForm() (*http.Cookie, string) {
	f.t.Helper()
	r := f.do("GET", "/login", nil, nil, nil)
	if r.code != 200 {
		f.t.Fatalf("GET /login = %d", r.code)
	}
	c := cookie(r.set, csrfCookie)
	m := csrfInput.FindStringSubmatch(r.body)
	if c == nil || m == nil || m[1] != c.Value {
		f.t.Fatalf("csrf cookie/field mismatch: %v %v", c, m)
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
		f.t.Fatalf("csrf cookie attributes: %+v", c)
	}
	return c, m[1]
}

func (f *fixture) login(u, p string) resp {
	f.t.Helper()
	c, tok := f.loginForm()
	return f.do("POST", "/login", url.Values{"csrf": {tok}, "username": {u}, "password": {p}}, []*http.Cookie{c}, nil)
}

func (f *fixture) session() []*http.Cookie {
	f.t.Helper()
	r := f.login(user, pass)
	if r.code != http.StatusSeeOther || r.h.Get("Location") != "/" {
		f.t.Fatalf("login = %d %s", r.code, r.body)
	}
	s := cookie(r.set, sessionCookie)
	if s == nil {
		f.t.Fatal("no session cookie")
	}
	return []*http.Cookie{s}
}

func TestLoginRequiredForPagesAndAPI(t *testing.T) {
	f := newFixture(t, true)
	if r := f.do("GET", "/", nil, nil, nil); r.code != http.StatusFound || r.h.Get("Location") != "/login" {
		t.Fatalf("GET / = %d %q", r.code, r.h.Get("Location"))
	}
	for _, p := range []string{"/api/status", "/api/traffic", "/api/history"} {
		r := f.do("GET", p, nil, nil, nil)
		if r.code != http.StatusUnauthorized || !strings.Contains(r.body, "login required") {
			t.Fatalf("GET %s = %d %s", p, r.code, r.body)
		}
	}
	// A forged or random cookie does not help.
	bogus := []*http.Cookie{{Name: sessionCookie, Value: strings.Repeat("A", 43)}}
	if r := f.do("GET", "/api/status", nil, bogus, nil); r.code != http.StatusUnauthorized {
		t.Fatalf("bogus session = %d", r.code)
	}
}

func TestHealthzIsPublicAndMinimal(t *testing.T) {
	f := newFixture(t, true)
	r := f.do("GET", "/healthz", nil, nil, nil)
	if r.code != http.StatusServiceUnavailable || strings.TrimSpace(r.body) != `{"status":"starting"}` {
		t.Fatalf("starting: %d %s", r.code, r.body)
	}
	f.st.Record(f.now, &ont.Snapshot{CollectedAt: f.now, WAN: &ont.WAN{IPv4: "203.0.113.56"}}, nil)
	r = f.do("GET", "/healthz", nil, nil, nil)
	if r.code != 200 || strings.TrimSpace(r.body) != `{"status":"ok"}` {
		t.Fatalf("ok: %d %s", r.code, r.body)
	}
}

func TestLoginFlowAndSessionCookie(t *testing.T) {
	f := newFixture(t, true)
	r := f.login(user, pass)
	if r.code != http.StatusSeeOther {
		t.Fatalf("login = %d", r.code)
	}
	s := cookie(r.set, sessionCookie)
	if s == nil || !s.HttpOnly || s.SameSite != http.SameSiteLaxMode || s.Path != "/" || s.MaxAge != 86400 || len(s.Value) != 43 {
		t.Fatalf("session cookie: %+v", s)
	}
	ses := []*http.Cookie{s}

	page := f.do("GET", "/", nil, ses, nil)
	if page.code != 200 || !strings.Contains(page.body, `action="/logout"`) || !csrfInput.MatchString(page.body) {
		t.Fatalf("dashboard: %d", page.code)
	}
	if r := f.do("GET", "/login", nil, ses, nil); r.code != http.StatusSeeOther {
		t.Fatalf("GET /login while signed in = %d", r.code)
	}

	f.st.Record(f.now, &ont.Snapshot{CollectedAt: f.now, Device: &ont.Device{Model: "HG8245W5-6T"}}, nil)
	api := f.do("GET", "/api/status", nil, ses, nil)
	var body map[string]any
	if err := json.Unmarshal([]byte(api.body), &body); err != nil || api.code != 200 {
		t.Fatalf("status: %d %v", api.code, err)
	}
	if body["health"] != "ok" || body["limits"].(map[string]any)["rx_min_dbm"].(float64) != -25 {
		t.Fatalf("status body: %v", body)
	}
	if strings.Contains(api.body, pass) || strings.Contains(f.logs.String(), pass) {
		t.Fatal("password leaked")
	}

	// Sessions expire after 24h.
	f.now = f.now.Add(24*time.Hour + time.Second)
	if r := f.do("GET", "/api/status", nil, ses, nil); r.code != http.StatusUnauthorized {
		t.Fatalf("expired session = %d", r.code)
	}
}

func TestLoginRejectsBadCredentialsAndCSRF(t *testing.T) {
	f := newFixture(t, true)
	for _, c := range [][2]string{{user, "wrong password"}, {"root", pass}, {"", ""}, {user, pass + " "}} {
		r := f.login(c[0], c[1])
		if r.code != http.StatusUnauthorized || cookie(r.set, sessionCookie) != nil || !strings.Contains(r.body, "Username atau password salah") {
			t.Fatalf("%q: %d", c, r.code)
		}
	}

	g := newFixture(t, true)
	c, tok := g.loginForm()
	form := url.Values{"username": {user}, "password": {pass}}
	if r := g.do("POST", "/login", form, []*http.Cookie{c}, nil); r.code != http.StatusForbidden {
		t.Fatalf("missing csrf field = %d", r.code)
	}
	form.Set("csrf", tok)
	if r := g.do("POST", "/login", form, nil, nil); r.code != http.StatusForbidden {
		t.Fatalf("missing csrf cookie = %d", r.code)
	}
	other := &http.Cookie{Name: csrfCookie, Value: strings.Repeat("B", 43)}
	if r := g.do("POST", "/login", form, []*http.Cookie{other}, nil); r.code != http.StatusForbidden {
		t.Fatalf("mismatched csrf = %d", r.code)
	}
	if r := g.do("POST", "/login", form, []*http.Cookie{c}, map[string]string{"Sec-Fetch-Site": "cross-site"}); r.code != http.StatusForbidden {
		t.Fatalf("cross-site POST = %d", r.code)
	}
	if r := g.do("POST", "/login", form, []*http.Cookie{c}, map[string]string{"Origin": "http://evil.example"}); r.code != http.StatusForbidden {
		t.Fatalf("cross-origin POST = %d", r.code)
	}
	if r := g.do("POST", "/login", form, []*http.Cookie{c}, nil); r.code != http.StatusSeeOther {
		t.Fatalf("valid login after rejections = %d", r.code)
	}
}

func TestLoginRateLimit(t *testing.T) {
	f := newFixture(t, true)
	for i := range loginMaxFailures {
		if r := f.login(user, "nope-nope"); r.code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d", i+1, r.code)
		}
	}
	r := f.login(user, pass) // right password, but blocked
	if r.code != http.StatusTooManyRequests || r.h.Get("Retry-After") != "300" || cookie(r.set, sessionCookie) != nil {
		t.Fatalf("blocked: %d retry=%q", r.code, r.h.Get("Retry-After"))
	}
	f.now = f.now.Add(loginWindow)
	if r := f.login(user, pass); r.code != http.StatusSeeOther {
		t.Fatalf("after the window = %d", r.code)
	}
	if !strings.Contains(f.logs.String(), "dashboard login failed") || strings.Contains(f.logs.String(), "nope-nope") {
		t.Fatalf("logs: %s", f.logs.String())
	}
}

// Addresses below come from the documentation ranges (RFC 5737, RFC 3849).
func TestLoginRateLimitSharesIPv6Slash64(t *testing.T) {
	f := newFixture(t, true)
	f.addr = "[2001:db8:1:2::1]:5000"
	for i := range loginMaxFailures {
		if r := f.login(user, "nope-nope"); r.code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d", i+1, r.code)
		}
	}
	f.addr = "[2001:db8:1:2:abcd:ef01:2345:6789]:5001" // same /64, new address
	if r := f.login(user, pass); r.code != http.StatusTooManyRequests || r.h.Get("Retry-After") != "300" {
		t.Fatalf("same /64 = %d retry=%q", r.code, r.h.Get("Retry-After"))
	}
	f.addr = "[2001:db8:1:3::1]:5000" // next /64 is a different client
	if r := f.login(user, pass); r.code != http.StatusSeeOther {
		t.Fatalf("other /64 = %d", r.code)
	}
}

func TestLoginGlobalLimit(t *testing.T) {
	f := newFixture(t, true)
	for i := range loginGlobalFailures { // each address stays under its own limit
		f.addr = fmt.Sprintf("198.51.100.%d:5000", i+1)
		if r := f.login(user, "nope-nope"); r.code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d", i+1, r.code)
		}
	}
	f.addr = "203.0.113.7:5000" // never failed, still blocked
	if r := f.login(user, pass); r.code != http.StatusTooManyRequests || r.h.Get("Retry-After") != "300" {
		t.Fatalf("global block = %d retry=%q", r.code, r.h.Get("Retry-After"))
	}
	f.now = f.now.Add(loginWindow)
	if r := f.login(user, pass); r.code != http.StatusSeeOther {
		t.Fatalf("after the window = %d", r.code)
	}
}

// 6,000 failed logins, each from a different IPv6 /64, cannot grow the
// limiter beyond maxLimiterKeys; the global limit answers 429 early.
func TestLoginLimiterStaysBounded(t *testing.T) {
	f := newFixture(t, true)
	c, tok := f.loginForm()
	form := url.Values{"csrf": {tok}, "username": {user}, "password": {"nope-nope"}}
	blocked := 0
	for i := range 6000 {
		f.addr = fmt.Sprintf("[2001:db8:%x:%x::1]:5000", i>>16, i&0xffff)
		r := f.do("POST", "/login", form, []*http.Cookie{c}, nil)
		switch r.code {
		case http.StatusTooManyRequests:
			blocked++
		case http.StatusUnauthorized:
		default:
			t.Fatalf("attempt %d = %d", i, r.code)
		}
		if n := len(f.srv.limiter.m); n > maxLimiterKeys {
			t.Fatalf("attempt %d: %d limiter keys > %d", i, n, maxLimiterKeys)
		}
	}
	if blocked != 6000-loginGlobalFailures {
		t.Fatalf("blocked %d, want %d", blocked, 6000-loginGlobalFailures)
	}
}

func TestAssetsHaveNoDirectoryListing(t *testing.T) {
	f := newFixture(t, true)
	for _, p := range []string{"/assets/", "/assets", "/assets/nope.js", "/assets/static/app.css", "/assets/app.css/"} {
		if r := f.do("GET", p, nil, nil, nil); r.code != http.StatusNotFound || strings.Contains(r.body, "app.js") {
			t.Fatalf("GET %s = %d %q", p, r.code, r.body)
		}
	}
	for p, ct := range map[string]string{"/assets/app.css": "text/css", "/assets/app.js": "javascript"} {
		r := f.do("GET", p, nil, nil, nil)
		if r.code != 200 || !strings.Contains(r.h.Get("Content-Type"), ct) || r.h.Get("Cache-Control") != "no-cache" || len(r.body) < 100 {
			t.Fatalf("GET %s = %d %q %q", p, r.code, r.h.Get("Content-Type"), r.h.Get("Cache-Control"))
		}
	}
}

func TestListenNetwork(t *testing.T) {
	for bind, want := range map[string]string{
		"0.0.0.0:8080":            "tcp4",
		"192.0.2.10:8080":         "tcp4",
		"100.64.0.1:8080":         "tcp4",
		"127.0.0.1:8080":          "tcp4",
		":8080":                   "tcp4",
		"localhost:8080":          "tcp4",
		"[::ffff:192.0.2.1]:8080": "tcp4",
		"[::1]:8080":              "tcp6",
		"[::]:8080":               "tcp6",
		"[2001:db8::1]:8080":      "tcp6",
		"[fe80::1%eth0]:8080":     "tcp6",
	} {
		if got := ListenNetwork(bind); got != want {
			t.Errorf("ListenNetwork(%q) = %s, want %s", bind, got, want)
		}
	}
}

// 0.0.0.0 must not become a dual-stack [::] socket. The service runs on
// Linux; on Windows a wildcard bind from a test binary pops up a Defender
// Firewall prompt, so the check runs on Linux only.
func TestListenAllIPv4IsIPv4Only(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("wildcard bind triggers the Windows Firewall prompt; checked on Linux")
	}
	ln, err := Listen("0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	if addr.IP.To4() == nil {
		t.Fatalf("listener address %s is not IPv4", addr)
	}
	port := strconv.Itoa(addr.Port)
	c, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", port), 3*time.Second)
	if err != nil {
		t.Fatalf("IPv4 dial: %v", err)
	}
	c.Close()

	probe, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Logf("no IPv6 loopback on this host (%v); IPv4 address check only", err)
		return
	}
	probe.Close()
	if c, err := net.DialTimeout("tcp6", net.JoinHostPort("::1", port), 3*time.Second); err == nil {
		c.Close()
		t.Fatal("IPv6 dial reached the 0.0.0.0 listener: socket is dual-stack")
	}
}

func TestLogout(t *testing.T) {
	f := newFixture(t, true)
	ses := f.session()
	c, tok := f.loginForm()
	cookies := append(ses, c)
	if r := f.do("POST", "/logout", url.Values{}, cookies, nil); r.code != http.StatusForbidden {
		t.Fatalf("logout without csrf = %d", r.code)
	}
	r := f.do("POST", "/logout", url.Values{"csrf": {tok}}, cookies, nil)
	if r.code != http.StatusSeeOther || r.h.Get("Location") != "/login" {
		t.Fatalf("logout = %d", r.code)
	}
	if s := cookie(r.set, sessionCookie); s == nil || s.MaxAge >= 0 {
		t.Fatalf("session cookie not cleared: %+v", s)
	}
	if r := f.do("GET", "/api/status", nil, ses, nil); r.code != http.StatusUnauthorized {
		t.Fatalf("old session after logout = %d", r.code)
	}
}

func TestNoLoginOnLoopbackMode(t *testing.T) {
	f := newFixture(t, false)
	if r := f.do("GET", "/", nil, nil, nil); r.code != 200 || strings.Contains(r.body, "/logout") {
		t.Fatalf("GET / = %d", r.code)
	}
	if r := f.do("GET", "/api/status", nil, nil, nil); r.code != 200 {
		t.Fatalf("api = %d", r.code)
	}
	if r := f.do("GET", "/login", nil, nil, nil); r.code != http.StatusNotFound {
		t.Fatalf("/login without credentials = %d", r.code)
	}
}

func TestSecurityHeadersAndMethods(t *testing.T) {
	f := newFixture(t, true)
	for _, p := range []string{"/login", "/", "/api/status", "/healthz", "/assets/app.css"} {
		r := f.do("GET", p, nil, nil, nil)
		h := r.h
		csp := h.Get("Content-Security-Policy")
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Frame-Options") != "DENY" ||
			h.Get("Referrer-Policy") != "same-origin" || !strings.Contains(csp, "default-src 'none'") ||
			!strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "unsafe") {
			t.Fatalf("%s headers: %v", p, h)
		}
	}
	if r := f.do("PUT", "/api/status", nil, nil, nil); r.code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT = %d", r.code)
	}
	if r := f.do("GET", "/assets/../server.go", nil, nil, nil); r.code == 200 {
		t.Fatal("path traversal served a file")
	}
	js := f.do("GET", "/assets/app.js", nil, nil, nil)
	if js.code != 200 || !strings.Contains(js.h.Get("Content-Type"), "javascript") {
		t.Fatalf("app.js: %d %s", js.code, js.h.Get("Content-Type"))
	}
}

// The CSP forbids inline code, so the templates must not contain any.
func TestTemplatesHaveNoInlineCodeOrExternalAssets(t *testing.T) {
	inline := regexp.MustCompile(`(?i)<script(?:\s[^>]*)?>\s*[^<\s]|\sstyle=|\son[a-z]+=|javascript:`)
	external := regexp.MustCompile(`(?i)(src|href)="(https?:)?//`)
	err := fs.WalkDir(assets, "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, _ := fs.ReadFile(assets, p)
		if strings.HasSuffix(p, ".html") && inline.Match(b) {
			t.Errorf("%s has inline script/style/handler", p)
		}
		if external.Match(b) || bytes.Contains(b, []byte("url(http")) || bytes.Contains(b, []byte("@import")) {
			t.Errorf("%s loads an external asset", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTrafficAndHistoryAPI(t *testing.T) {
	f := newFixture(t, false)
	ctx := context.Background()
	// November archived, December current.
	steps := []struct {
		at     time.Time
		rx, tx uint64
	}{
		{time.Date(2026, 11, 30, 23, 0, 0, 0, wib), 1_000, 1_000},
		{time.Date(2026, 11, 30, 23, 30, 0, 0, wib), 5_000, 2_000},
		{time.Date(2026, 12, 11, 11, 0, 0, 0, wib), 9_000, 2_500},
	}
	up := int64(1000)
	for _, s := range steps {
		if _, err := f.db.AddTraffic(ctx, s.at, store.Counters{RxBytes: s.rx, TxBytes: s.tx, UptimeSec: up}); err != nil {
			t.Fatal(err)
		}
		up += 100000
	}
	r := f.do("GET", "/api/traffic", nil, nil, nil)
	var tr trafficBody
	if err := json.Unmarshal([]byte(r.body), &tr); err != nil {
		t.Fatal(err)
	}
	if tr.TimeZone != "WIB (UTC+07:00)" || tr.Month.Month != "2026-12" || tr.Month.RxBytes != 4_000 || tr.Month.TxBytes != 500 ||
		len(tr.Archive) != 1 || tr.Archive[0].Month != "2026-11" || tr.Archive[0].RxBytes != 4_000 {
		t.Fatalf("traffic: %+v", tr)
	}

	rx := -16.5
	for i := 1; i <= 6; i++ {
		_ = f.db.InsertSample(ctx, store.Sample{At: f.now.Add(-time.Duration(i) * 10 * time.Minute), OK: true, RxPowerDBm: &rx})
	}
	r = f.do("GET", "/api/history?range=24h", nil, nil, nil)
	var h historyBody
	if err := json.Unmarshal([]byte(r.body), &h); err != nil || r.code != 200 {
		t.Fatalf("history: %d %v", r.code, err)
	}
	if h.Range != "24h" || h.StepSeconds != 300 || len(h.Points) != 6 || *h.Points[0].RxPowerDBm != -16.5 {
		t.Fatalf("history: %+v", h)
	}
	if r := f.do("GET", "/api/history?range=1y", nil, nil, nil); r.code != http.StatusBadRequest {
		t.Fatalf("bad range = %d", r.code)
	}
	empty := newFixture(t, false)
	r = empty.do("GET", "/api/history?range=7d", nil, nil, nil)
	if !strings.Contains(r.body, `"points":[]`) {
		t.Fatalf("empty history must be an empty array: %s", r.body)
	}
	r = empty.do("GET", "/api/traffic", nil, nil, nil)
	if !strings.Contains(r.body, `"archive":[]`) || !strings.Contains(r.body, `"month":"2026-12"`) {
		t.Fatalf("empty traffic: %s", r.body)
	}
}

func TestZoneName(t *testing.T) {
	at := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	if got := zoneName(at.In(wib)); got != "WIB (UTC+07:00)" {
		t.Fatal(got)
	}
	if got := zoneName(at.In(time.FixedZone("+07", 7*3600))); got != "UTC+07:00" {
		t.Fatal(got)
	}
}

func TestNewValidatesOptions(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("missing stores must fail")
	}
	f := newFixture(t, false)
	if _, err := New(Options{Status: f.st, Store: f.db, User: "admin"}); err == nil {
		t.Fatal("user without password must fail")
	}
}

// The header shows a live clock next to the time of the data on screen.
func TestDashboardHasLiveClock(t *testing.T) {
	f := newFixture(t, true)
	page := f.do("GET", "/", nil, f.session(), nil)
	if page.code != 200 {
		t.Fatalf("GET / = %d", page.code)
	}
	for _, want := range []string{
		`<dl class="clocks">`, "<dt>Sekarang</dt>", `<time class="clock-now" id="now">--:--:--</time>`, `id="now-meta"`,
		"<dt>Data ONT</dt>", `id="data-clock"`, `id="updated"`, `id="updated-age"`,
	} {
		if !strings.Contains(page.body, want) {
			t.Errorf("dashboard lacks %s", want)
		}
	}
	if strings.Index(page.body, `id="now"`) > strings.Index(page.body, "<main") {
		t.Error("clock must sit in the header, above the main content")
	}

	js := f.do("GET", "/assets/app.js", nil, nil, nil).body
	for _, want := range []string{
		"function tick()", "tickTimer = setTimeout(tick, 1000 - (Date.now() % 1000))", // next second boundary
		"function startClock() { clearTimeout(tickTimer); tick(); }", // never two timers
		"if (document.hidden) { stopClock(); return; }",              // no ticking in a hidden tab
		"dataAt = st.snapshot ? new Date(st.snapshot.collected_at) : null",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js lacks %q", want)
		}
	}
	if n := strings.Count(js, "setInterval("); n != 1 {
		t.Errorf("app.js has %d setInterval calls, want only the 30 s data refresh", n)
	}
	css := f.do("GET", "/assets/app.css", nil, nil, nil).body
	if !regexp.MustCompile(`\.clock dd \{[^}]*font-variant-numeric: tabular-nums`).MatchString(css) {
		t.Error("clock digits must use tabular numerals")
	}
}

// The speed panel says it is an average over a window, and explains every
// reason the API can give for having no figure.
func TestDashboardHasSpeedPanel(t *testing.T) {
	f := newFixture(t, true)
	page := f.do("GET", "/", nil, f.session(), nil).body
	for _, want := range []string{
		`Kecepatan rata-rata <span class="head-note" id="speed-window">(~60 dtk)</span>`,
		`id="speed-rx"`, `id="speed-tx"`, `id="speed-note"`, "bukan kecepatan per detik",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("dashboard lacks %s", want)
		}
	}
	js := f.do("GET", "/assets/app.js", nil, nil, nil).body
	for _, want := range []string{
		"st.throughput_rx_bps", "st.throughput_window_sec", "st.throughput_unavailable", "renderSpeed(st);",
		`["—", ""]`, // no figure is shown as a dash, never as 0
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js lacks %q", want)
		}
	}
	for _, gap := range []string{"first_sample", "rebooted", "counter_anomaly", "clock", "gap", "implausible", "no_sample"} {
		if !regexp.MustCompile(`\n  ` + gap + `: "[^"]+",`).MatchString(js) {
			t.Errorf("app.js has no text for throughput_unavailable=%s", gap)
		}
	}
}

// CSP allows only same-origin files; the scripts and styles must not reach
// for anything the policy would block or that would weaken it.
func TestAssetsAvoidCSPBypasses(t *testing.T) {
	jsBad := regexp.MustCompile(`innerHTML|outerHTML|insertAdjacentHTML|document\.write|\beval\(|new Function|cssText|setAttribute\(\s*["']style|setAttribute\(\s*["']on|set(Timeout|Interval)\(\s*["'\x60]|import\(|https?://`)
	cssBad := regexp.MustCompile(`(?i)expression\(|@import|url\(\s*["']?(https?:|//|data:)|behavior:`)
	for name, re := range map[string]*regexp.Regexp{"assets/static/app.js": jsBad, "assets/static/app.css": cssBad} {
		b, err := fs.ReadFile(assets, name)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		if name == "assets/static/app.js" { // the SVG namespace is a name, not a request
			src = strings.ReplaceAll(src, `"http://www.w3.org/2000/svg"`, `""`)
		}
		if m := re.FindString(src); m != "" {
			t.Errorf("%s contains %q", name, m)
		}
	}
}

// I-2: /api/status carries an error kind, never the error text, and no IPv6
// prefix (only whether one is assigned).
func TestAPIStatusMinimizesData(t *testing.T) {
	f := newFixture(t, true)
	ses := f.session()
	f.st.Record(f.now, &ont.Snapshot{CollectedAt: f.now, WAN: &ont.WAN{Status: "Connected", IPv4: "203.0.113.56", HasIPv6Prefix: true}}, nil)
	f.st.Record(f.now, nil, errors.New("ont: dial tcp 192.0.2.1:23: connect: connection refused"))
	r := f.do("GET", "/api/status", nil, ses, nil)
	if r.code != 200 {
		t.Fatalf("status = %d", r.code)
	}
	for _, bad := range []string{`"ipv6_prefix"`, "2001:", "192.0.2.1", "refused", `"last_error"`} {
		if strings.Contains(r.body, bad) {
			t.Errorf("/api/status leaks %q: %s", bad, r.body)
		}
	}
	for _, want := range []string{`"last_error_kind":"unreachable"`, `"has_ipv6_prefix":true`, `"health":"ont_unreachable"`, `"ipv4":"203.0.113.56"`} {
		if !strings.Contains(r.body, want) {
			t.Errorf("/api/status lacks %s: %s", want, r.body)
		}
	}
}

// The WAN panel and normal state summary show the actual WAN IPv4 alongside its
// address class without hiding it behind a label alone.
func TestDashboardShowsWANIPv4WithClass(t *testing.T) {
	f := newFixture(t, true)
	page := f.do("GET", "/", nil, f.session(), nil).body
	for _, want := range []string{
		`<p class="label">IPv4 WAN</p>`,
		`<span id="wan-ip">-</span><span class="wan-badge" id="wan-badge" hidden></span>`,
		`id="wan-class"`, `id="wan-cgnat"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("dashboard lacks %s", want)
		}
	}
	js := f.do("GET", "/assets/app.js", nil, nil, nil).body
	for _, want := range []string{
		"function wanSummary(w)",
		`WAN IPv4 ${ip} (${tag})`,
		`rfc1918: "CGNAT · RFC 1918"`,
		`rfc6598: "CGNAT · RFC 6598"`,
		`public: "IP publik"`,
		`badge.hidden = !(wanIP && wanTag);`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js lacks %q", want)
		}
	}
}
