package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/khorihutama/rumahnet/internal/config"
	"github.com/khorihutama/rumahnet/internal/ont"
	"github.com/khorihutama/rumahnet/internal/ont/onttest"
	"github.com/khorihutama/rumahnet/internal/store"
	"github.com/khorihutama/rumahnet/internal/telegram"
)

// envFor points the binary at the fake ONT through the environment only.
func envFor(t *testing.T, srv *onttest.Server, extra map[string]string) func(string) (string, bool) {
	host, port, _ := net.SplitHostPort(srv.Addr)
	m := map[string]string{
		"DB_PATH":        filepath.Join(t.TempDir(), "data", "rumahnet.db"),
		"ONT_HOST":       host,
		"ONT_PORT":       port,
		"ONT_USERNAME":   srv.User,
		"ONT_PASSWORD":   srv.Pass,
		"ONT_IO_TIMEOUT": "2s",
		"HTTP_BIND":      "off",
	}
	for k, v := range extra {
		m[k] = v
	}
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func noEnvFile(t *testing.T) string { return filepath.Join(t.TempDir(), "absent.env") }

func TestOncePrintsSanitizedSnapshot(t *testing.T) {
	srv := onttest.Start(t)
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"--once", "--env", noEnvFile(t)}, envFor(t, srv, nil), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, errOut.String())
	}
	var snap ont.Snapshot
	if err := json.Unmarshal(out.Bytes(), &snap); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out.String())
	}
	if snap.Device.Model != "HG8245W5-6T" || !snap.WAN.BehindCGNAT || snap.PON.RxOctets != 681344514 {
		t.Fatalf("snapshot = %s", out.String())
	}
	all := out.String() + errOut.String()
	for _, leak := range []string{srv.Pass, srv.User, "XX:XX", "REDACTED"} {
		if strings.Contains(all, leak) {
			t.Fatalf("output contains %q", leak)
		}
	}
}

func TestOncePartialExitsNonZero(t *testing.T) {
	srv := onttest.Start(t, func(s *onttest.Server) { delete(s.Responses, ont.CmdOptic) })
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"--once", "--env", noEnvFile(t)}, envFor(t, srv, nil), &out, &errOut); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(out.String(), "Command is not existed") {
		t.Fatalf("errors not reported in JSON: %s", out.String())
	}
}

func TestOnceWithoutCredentialsFails(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"--once", "--env", noEnvFile(t)}, func(string) (string, bool) { return "", false }, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "ONT_USERNAME") {
		t.Fatalf("exit %d, stderr %s", code, errOut.String())
	}
}

func TestFlagErrors(t *testing.T) {
	var out, errOut bytes.Buffer
	none := func(string) (string, bool) { return "", false }
	if code := run(context.Background(), []string{"--once", "--test-alert"}, none, &out, &errOut); code != 2 {
		t.Fatalf("combined flags exit %d", code)
	}
	if code := run(context.Background(), []string{"--bogus"}, none, &out, &errOut); code != 2 {
		t.Fatalf("unknown flag exit %d", code)
	}
	out.Reset()
	if code := run(context.Background(), []string{"--version"}, none, &out, &errOut); code != 0 || strings.TrimSpace(out.String()) != "dev" {
		t.Fatalf("version: %d %q", code, out.String())
	}
}

// fakeTelegram records sendMessage calls and serves queued getUpdates.
type fakeTelegram struct {
	*httptest.Server
	mu      sync.Mutex
	texts   []string
	updates []string // raw JSON updates handed out by the next getUpdates
	polls   int
}

func startTelegram(t *testing.T) *fakeTelegram {
	ft := &fakeTelegram{}
	ft.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot123456:TEST-TOKEN/getUpdates":
			_, _ = io.Copy(io.Discard, r.Body)
			ft.mu.Lock()
			ft.polls++
			ups := ft.updates
			ft.updates = nil
			ft.mu.Unlock()
			if len(ups) == 0 { // a short long poll
				select {
				case <-r.Context().Done():
				case <-time.After(100 * time.Millisecond):
				}
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":[` + strings.Join(ups, ",") + `]}`))
			return
		case "/bot123456:TEST-TOKEN/answerCallbackQuery":
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			return
		case "/bot123456:TEST-TOKEN/sendMessage":
		default:
			http.NotFound(w, r)
			return
		}
		var p struct {
			ChatID    any    `json:"chat_id"`
			Text      string `json:"text"`
			ParseMode string `json:"parse_mode"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		if p.ParseMode != "HTML" || telegram.CheckHTML(p.Text) != nil { // what Telegram would refuse
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities"}`))
			return
		}
		ft.mu.Lock()
		ft.texts = append(ft.texts, fmt.Sprint(p.ChatID)+"|"+p.Text)
		ft.mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(ft.Close)
	return ft
}

func (ft *fakeTelegram) Texts() []string {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return append([]string(nil), ft.texts...)
}

func TestTestAlertSendsOneMessage(t *testing.T) {
	ft := startTelegram(t)
	env := map[string]string{"TELEGRAM_BOT_TOKEN": "123456:TEST-TOKEN", "TELEGRAM_CHAT_ID": "777", "TELEGRAM_API_BASE": ft.URL}
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"--test-alert", "--env", noEnvFile(t)}, func(k string) (string, bool) { v, ok := env[k]; return v, ok }, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	texts := ft.Texts()
	if len(texts) != 1 || !strings.HasPrefix(texts[0], "777|🧪 <b>Uji Notifikasi RumahNet</b>") {
		t.Fatalf("texts = %q", texts)
	}
	if strings.Contains(errOut.String(), "TEST-TOKEN") {
		t.Fatal("token logged")
	}
}

func TestTestAlertRequiresTelegram(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"--test-alert", "--env", noEnvFile(t)}, func(string) (string, bool) { return "", false }, &out, &errOut)
	if code != 1 {
		t.Fatalf("exit %d", code)
	}
}

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestDaemonServesStatusAndShutsDown runs the default mode against the fake
// ONT, reads /healthz and /api/status, then cancels like SIGTERM would.
func TestDaemonServesStatusAndShutsDown(t *testing.T) {
	srv := onttest.Start(t)
	bind := "127.0.0.1:" + strconv.Itoa(freePort(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var errOut bytes.Buffer
	var mu sync.Mutex
	done := make(chan int, 1)
	go func() {
		code := run(ctx, []string{"--env", noEnvFile(t)}, envFor(t, srv, map[string]string{"HTTP_BIND": bind}), &bytes.Buffer{}, lockedWriter{&mu, &errOut})
		done <- code
	}()

	var health map[string]any
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + bind + "/healthz")
		if err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&health)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if health["status"] != "ok" {
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("healthz = %v\nlog:\n%s", health, errOut.String())
	}

	resp, err := http.Get("http://" + bind + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Health   string        `json:"health"`
		Snapshot *ont.Snapshot `json:"snapshot"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st.Health != "ok" || st.Snapshot == nil || *st.Snapshot.Optic.RxPowerDBm != -16.04 {
		t.Fatalf("status = %+v", st)
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("daemon exit %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not stop on cancel")
	}
	cmds := srv.Commands()
	if len(cmds) == 0 || cmds[len(cmds)-1] != "quit" {
		t.Fatalf("session not closed with quit: %q", cmds)
	}
	mu.Lock()
	log := errOut.String()
	mu.Unlock()
	for _, leak := range []string{srv.Pass, srv.User} {
		if strings.Contains(log, leak) {
			t.Fatalf("log contains credential %q", leak)
		}
	}
	if !strings.Contains(log, "telegram=false") {
		t.Fatalf("startup summary missing:\n%s", log)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// TestDaemonAlertsWhenONTUnreachable checks the poll -> alert -> Telegram path.
func TestDaemonAlertsWhenONTUnreachable(t *testing.T) {
	srv := onttest.Start(t)
	srv.Close() // nothing listens: connection refused
	ft := startTelegram(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env := envFor(t, srv, map[string]string{
		"ALERT_FAIL_AFTER":   "1",
		"TELEGRAM_BOT_TOKEN": "123456:TEST-TOKEN",
		"TELEGRAM_CHAT_ID":   "777",
		"TELEGRAM_API_BASE":  ft.URL,
	})
	done := make(chan int, 1)
	var mu sync.Mutex
	var errOut bytes.Buffer
	go func() {
		done <- run(ctx, []string{"--env", noEnvFile(t)}, env, &bytes.Buffer{}, lockedWriter{&mu, &errOut})
	}()

	deadline := time.Now().Add(5 * time.Second)
	for len(ft.Texts()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	texts := ft.Texts()
	if len(texts) != 1 || !strings.HasPrefix(texts[0], "777|🔴 <b>ONT Tidak Terjangkau</b>") {
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("texts = %q\nlog:\n%s", texts, errOut.String())
	}
	if strings.Contains(texts[0], srv.Pass) || strings.Contains(texts[0], "TEST-TOKEN") {
		t.Fatal("secret in alert text")
	}
}

func TestAuthBackoffSchedule(t *testing.T) {
	t0 := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	b := authBackoff{min: authBackoffMin, max: authBackoffMax}
	want := []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, 80 * time.Minute, 160 * time.Minute, 320 * time.Minute, 6 * time.Hour, 6 * time.Hour}
	for i, w := range want {
		if d := b.failed(t0); d != w {
			t.Fatalf("failure %d: pause %v, want %v", i+1, d, w)
		}
	}
	for i := 0; i < 100; i++ { // no overflow after many failures
		if d := b.failed(t0); d != authBackoffMax {
			t.Fatalf("pause %v after many failures", d)
		}
	}
	if !b.blocked(t0.Add(time.Hour)) || b.blocked(t0.Add(6*time.Hour)) {
		t.Fatal("blocked window wrong")
	}
	b.reset()
	if b.blocked(t0) || b.failures != 0 {
		t.Fatal("reset did not clear the backoff")
	}
}

// TestPollerBacksOffAfterRejectedLogin simulates 24 hours of 60s ticks with
// a wrong password: about ten login attempts instead of 1,440, one Telegram
// alert, no "quit" at the Login: prompt, then recovery once the password is fixed.
func TestPollerBacksOffAfterRejectedLogin(t *testing.T) {
	srv := onttest.Start(t)
	ft := startTelegram(t)
	tg := map[string]string{"TELEGRAM_BOT_TOKEN": "123456:TEST-TOKEN", "TELEGRAM_CHAT_ID": "777", "TELEGRAM_API_BASE": ft.URL}
	tg["ONT_PASSWORD"] = "wrong-password"
	cfg, err := config.Load("", envFor(t, srv, tg))
	if err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	p := newPoller(cfg, openDB(t, cfg), slog.New(slog.NewTextHandler(&logBuf, nil)))
	t0 := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	now := t0
	p.now = func() time.Time { return now }

	for m := 0; m < 24*60; m++ {
		now = t0.Add(time.Duration(m) * time.Minute)
		p.tick(context.Background())
	}
	// attempts at minute 0, 5, 15, 35, 75, 155, 315, 635, 995, 1355
	if n := srv.LoginAttempts(); n != 10 {
		t.Fatalf("login attempts in 24h = %d, want 10", n)
	}
	if texts := ft.Texts(); len(texts) != 1 || !strings.HasPrefix(texts[0], "777|🔴 <b>Login Telnet ONT Ditolak</b>") {
		t.Fatalf("telegram texts = %q", texts)
	}
	st := p.status.Current()
	if st.Health != "auth_failed" || !st.LoginPausedUntil.Equal(t0.Add(1355*time.Minute+6*time.Hour)) {
		t.Fatalf("status = %s paused until %v", st.Health, st.LoginPausedUntil)
	}
	if strings.Contains(logBuf.String(), "wrong-password") || strings.Contains(logBuf.String(), "TEST-TOKEN") {
		t.Fatal("secret in log")
	}

	// Operator fixes the password and restarts nothing: the next allowed attempt succeeds.
	tg["ONT_PASSWORD"] = srv.Pass
	good, err := config.Load("", envFor(t, srv, tg))
	if err != nil {
		t.Fatal(err)
	}
	p.collector = newCollector(good)
	now = st.LoginPausedUntil
	p.tick(context.Background())
	if p.backoff.failures != 0 || p.status.Current().Health != "ok" {
		t.Fatalf("no recovery: failures=%d health=%s", p.backoff.failures, p.status.Current().Health)
	}
	texts := ft.Texts()
	if len(texts) != 2 || !strings.HasPrefix(texts[1], "777|🟢 <b>Login Telnet ONT Berhasil Lagi</b>") {
		t.Fatalf("telegram texts = %q", texts)
	}

	srv.Close()
	if got := srv.UnauthenticatedLines(); len(got) != 0 {
		t.Fatalf("lines sent at the Login: prompt after failures: %q", got)
	}
}

func openDB(t *testing.T, cfg config.Config) *store.Store {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: cfg.DBPath, Retention: cfg.SampleRetention, Location: time.Local})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestPollerPersistsSamplesAndTraffic checks that every tick lands in SQLite
// and that the PON counters feed the monthly totals.
func TestPollerPersistsSamplesAndTraffic(t *testing.T) {
	srv := onttest.Start(t)
	cfg, err := config.Load("", envFor(t, srv, nil))
	if err != nil {
		t.Fatal(err)
	}
	db := openDB(t, cfg)
	p := newPoller(cfg, db, slog.New(slog.DiscardHandler))
	for range 3 {
		p.tick(context.Background())
	}
	ctx := context.Background()
	if n, _ := db.CountSamples(ctx); n != 3 {
		t.Fatalf("samples = %d, want 3", n)
	}
	ms, err := db.Months(ctx, 5)
	if err != nil || len(ms) != 1 || ms[0].Month != time.Now().Format("2006-01") {
		t.Fatalf("months = %+v, %v", ms, err)
	}
	// The fake ONT replays the same counters, so nothing was counted twice.
	if ms[0].RxBytes != 0 || ms[0].TxBytes != 0 {
		t.Fatalf("static counters produced traffic: %+v", ms[0])
	}
	pts, err := db.History(ctx, time.Now().Add(-time.Hour), time.Now().Add(time.Minute), time.Minute)
	if err != nil || len(pts) == 0 || pts[0].RxPowerDBm == nil || *pts[0].RxPowerDBm != -16.04 {
		t.Fatalf("history = %+v, %v", pts, err)
	}
}

// TestDaemonDashboardLogin runs the daemon with a login and checks the
// dashboard end to end over real HTTP.
func TestDaemonDashboardLogin(t *testing.T) {
	srv := onttest.Start(t)
	bind := "127.0.0.1:" + strconv.Itoa(freePort(t))
	dbPath := filepath.Join(t.TempDir(), "data", "rumahnet.db")
	env := envFor(t, srv, map[string]string{
		"HTTP_BIND": bind, "DB_PATH": dbPath,
		"DASHBOARD_USER": "admin", "DASHBOARD_PASSWORD": "dashboard-pass-123",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var errOut bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"--env", noEnvFile(t)}, env, &bytes.Buffer{}, lockedWriter{&mu, &errOut})
	}()

	base := "http://" + bind
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var resp *http.Response
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if resp, err = noRedirect.Get(base + "/healthz"); err == nil && resp.StatusCode == 200 {
			resp.Body.Close()
			break
		}
		if err == nil {
			resp.Body.Close()
		}
	}
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("healthz never ok: %v", err)
	}
	resp, _ = noRedirect.Get(base + "/api/status")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/api/status without login = %d", resp.StatusCode)
	}
	resp, _ = noRedirect.Get(base + "/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/login" {
		t.Fatalf("/ without login = %d", resp.StatusCode)
	}

	resp, _ = noRedirect.Get(base + "/login")
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindSubmatch(page)
	if m == nil || len(resp.Cookies()) == 0 {
		t.Fatal("login page has no CSRF token")
	}
	csrf := resp.Cookies()[0]
	form := url.Values{"csrf": {string(m[1])}, "username": {"admin"}, "password": {"dashboard-pass-123"}}
	req, _ := http.NewRequest("POST", base+"/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrf)
	resp, err = noRedirect.Do(req)
	if err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login: %v %v", err, resp)
	}
	resp.Body.Close()
	var session *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "rumahnet_session" {
			session = c
		}
	}
	for _, path := range []string{"/api/status", "/api/traffic", "/api/history?range=7d", "/"} {
		req, _ := http.NewRequest("GET", base+path, nil)
		req.AddCookie(session)
		resp, err := noRedirect.Do(req)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s with session: %v %v", path, err, resp)
		}
		resp.Body.Close()
	}

	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("daemon exit %d", code)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("database file: %v", err)
	}
	mu.Lock()
	log := errOut.String()
	mu.Unlock()
	if strings.Contains(log, "dashboard-pass-123") || !strings.Contains(log, "login=true") {
		t.Fatalf("log:\n%s", log)
	}
}

func TestDaemonRefusesNetworkBindWithoutLogin(t *testing.T) {
	srv := onttest.Start(t)
	var errOut bytes.Buffer
	code := run(context.Background(), []string{"--env", noEnvFile(t)}, envFor(t, srv, map[string]string{"HTTP_BIND": "0.0.0.0:18080"}), &bytes.Buffer{}, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "DASHBOARD_USER") {
		t.Fatalf("exit %d, log:\n%s", code, errOut.String())
	}
	if len(srv.Commands()) != 0 {
		t.Fatal("ONT polled despite invalid configuration")
	}
}

// TestPollerThroughput checks the speed through real polls (the fake ONT
// replays fixed counters, so 0 bit/s) and the gap reasons in between.
func TestPollerThroughput(t *testing.T) {
	srv := onttest.Start(t)
	cfg, err := config.Load("", envFor(t, srv, nil))
	if err != nil {
		t.Fatal(err)
	}
	p := newPoller(cfg, openDB(t, cfg), slog.New(slog.DiscardHandler))
	now := time.Now()
	p.now = func() time.Time { return now }

	p.tick(context.Background())
	if st := p.status.Current(); st.Throughput != nil || st.ThroughputGap != "first_sample" {
		t.Fatalf("first poll: %+v %q", st.Throughput, st.ThroughputGap)
	}
	now = now.Add(time.Minute)
	p.tick(context.Background())
	st := p.status.Current()
	if st.Throughput == nil || st.RxBps != 0 || st.TxBps != 0 || st.WindowSec != 60 || st.ThroughputGap != "" {
		t.Fatalf("second poll: %+v %q", st.Throughput, st.ThroughputGap)
	}

	u := func(v uint64) *uint64 { return &v }
	i := func(v int64) *int64 { return &v }
	prev := *p.lastReading
	sample := func(at time.Time, rx, tx uint64, up int64) store.Sample {
		return store.Sample{At: at, OK: true, PONRxBytes: u(rx), PONTxBytes: u(tx), UptimeSec: i(up)}
	}
	// 7,500,000 bytes more in 60 s: 1 Mbit/s down.
	now = now.Add(time.Minute)
	p.updateThroughput(now, sample(now, prev.RxBytes+7_500_000, prev.TxBytes, prev.UptimeSec+60))
	if st := p.status.Current(); st.Throughput == nil || st.RxBps != 1e6 || st.TxBps != 0 {
		t.Fatalf("1 Mbit/s: %+v", st.Throughput)
	}
	now = now.Add(time.Minute)
	p.updateThroughput(now, store.Sample{At: now, ErrorKind: store.KindTimeout})
	if st := p.status.Current(); st.Throughput != nil || st.ThroughputGap != "no_sample" {
		t.Fatalf("failed poll: %+v %q", st.Throughput, st.ThroughputGap)
	}
	now = now.Add(time.Minute)
	p.updateThroughput(now, sample(now, 1_000, 500, 30))
	if st := p.status.Current(); st.Throughput != nil || st.ThroughputGap != "rebooted" {
		t.Fatalf("reboot: %+v %q", st.Throughput, st.ThroughputGap)
	}
}

func (ft *fakeTelegram) queue(updates ...string) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.updates = append(ft.updates, updates...)
}

// TestDaemonTelegramBot runs the daemon with the bot on: it answers /status
// from TELEGRAM_CHAT_ID only, from collector data, and stops with the daemon.
func TestDaemonTelegramBot(t *testing.T) {
	srv := onttest.Start(t)
	ft := startTelegram(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env := envFor(t, srv, map[string]string{
		"TELEGRAM_BOT_TOKEN": "123456:TEST-TOKEN",
		"TELEGRAM_CHAT_ID":   "777",
		"TELEGRAM_API_BASE":  ft.URL,
	})
	now := time.Now().Unix()
	ft.queue(
		fmt.Sprintf(`{"update_id":1,"message":{"message_id":1,"date":%d,"chat":{"id":555,"type":"private"},"text":"/status"}}`, now),
		fmt.Sprintf(`{"update_id":2,"message":{"message_id":2,"date":%d,"chat":{"id":777,"type":"private"},"text":"/status"}}`, now),
	)
	done := make(chan int, 1)
	var mu sync.Mutex
	var errOut bytes.Buffer
	go func() {
		done <- run(ctx, []string{"--env", noEnvFile(t)}, env, &bytes.Buffer{}, lockedWriter{&mu, &errOut})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(ft.Texts()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	stop := time.Now()
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit %d", code)
	}
	if d := time.Since(stop); d > 3*time.Second {
		t.Fatalf("shutdown took %v", d)
	}
	texts := ft.Texts()
	mu.Lock()
	logs := errOut.String()
	mu.Unlock()
	if len(texts) != 1 || !strings.Contains(texts[0], " <b>Status RumahNet</b>") || strings.Contains(texts[0], "TEST-TOKEN") {
		t.Fatalf("texts = %q\nlog:\n%s", texts, logs)
	}
	for _, want := range []string{"telegram bot started", "unlisted chat ignored", "chat_id=555", "bot=true", "telegram bot stopped"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "TEST-TOKEN") {
		t.Fatal("token in log")
	}
}
