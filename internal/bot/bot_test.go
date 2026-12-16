package bot

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/khorihutama/rumahnet/internal/alert"
	"github.com/khorihutama/rumahnet/internal/ont"
	"github.com/khorihutama/rumahnet/internal/status"
	"github.com/khorihutama/rumahnet/internal/store"
	"github.com/khorihutama/rumahnet/internal/telegram"
)

const (
	owner    int64 = -1001234 // TELEGRAM_CHAT_ID of the household group
	stranger int64 = 4242
)

var t0 = time.Date(2026, 12, 11, 12, 0, 0, 0, time.Local)

type sent struct {
	chat int64
	text string
	kb   telegram.Keyboard
}

// fakeAPI hands out queued errors, then queued update batches, then blocks
// like a long poll until the context ends.
type fakeAPI struct {
	mu      sync.Mutex
	errs    []error
	batches [][]telegram.Update
	offsets []int64
	sent    []sent
	answers [][2]string
	menuErr []error // setMyCommands results in order; nil once drained
	menus   []menuCall
	idle    chan struct{} // closed when the queue is empty and a poll blocks
	once    sync.Once
}

type menuCall struct {
	cmds  []telegram.BotCommand
	scope *telegram.BotCommandScope
	polls int // getUpdates calls made before this one
}

func newFakeAPI(batches ...[]telegram.Update) *fakeAPI {
	return &fakeAPI{batches: batches, idle: make(chan struct{})}
}

func (f *fakeAPI) GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]telegram.Update, error) {
	f.mu.Lock()
	f.offsets = append(f.offsets, offset)
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		f.mu.Unlock()
		return nil, err
	}
	if len(f.batches) > 0 {
		b := f.batches[0]
		f.batches = f.batches[1:]
		f.mu.Unlock()
		return b, nil
	}
	f.mu.Unlock()
	f.once.Do(func() { close(f.idle) })
	<-ctx.Done()
	return nil, ctx.Err()
}

// SendMessage refuses what Telegram would refuse with "can't parse
// entities", so a malformed reply shows up as a missing one.
func (f *fakeAPI) SendMessage(ctx context.Context, chatID int64, text string, kb telegram.Keyboard) error {
	if err := telegram.CheckHTML(text); err != nil {
		return &telegram.APIError{Code: 400, Description: "Bad Request: can't parse entities: " + err.Error()}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sent{chatID, text, kb})
	return nil
}

func (f *fakeAPI) AnswerCallback(ctx context.Context, id, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, [2]string{id, text})
	return nil
}

func (f *fakeAPI) SetMyCommands(ctx context.Context, cmds []telegram.BotCommand, scope *telegram.BotCommandScope) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.menus = append(f.menus, menuCall{cmds, scope, len(f.offsets)})
	if len(f.menuErr) > 0 {
		err := f.menuErr[0]
		f.menuErr = f.menuErr[1:]
		return err
	}
	return nil
}

type rig struct {
	t    *testing.T
	api  *fakeAPI
	bot  *Bot
	st   *status.Store
	db   *store.Store
	logs *bytes.Buffer
	now  time.Time
}

func f64(v float64) *float64 { return &v }

func newRig(t *testing.T, mods ...func(*Options)) *rig {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(t.TempDir(), "r.db"), Retention: 30 * 24 * time.Hour, Location: time.Local})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := &rig{t: t, db: db, logs: &bytes.Buffer{}, now: t0}
	r.st = status.NewStore(time.Minute)
	r.st.SetClock(func() time.Time { return r.now })
	r.st.Record(t0.Add(-38*time.Second), &ont.Snapshot{
		CollectedAt: t0.Add(-38 * time.Second),
		Device:      &ont.Device{Model: "HG8245W5-6T", UptimeSeconds: 8*86400 + 3600},
		Optic:       &ont.Optic{LinkStatus: "ok", RxPowerDBm: f64(-16.05), TxPowerDBm: f64(2.36)},
		Temps:       &ont.Temperatures{SoCC: f64(72), OpticC: f64(48)},
		WAN:         &ont.WAN{Status: "Connected", IPv4: "10.0.2.111", IPv4Class: ont.ClassRFC1918, BehindCGNAT: true, HasIPv6Prefix: true},
	}, nil)
	r.st.SetThroughput(&status.Throughput{RxBps: 1e6, TxBps: 1e5, WindowSec: 60, At: t0}, "")
	r.api = newFakeAPI()
	o := Options{API: r.api, ChatID: owner, Status: r.st, Store: db, Limits: alert.DefaultConfig(), Version: "test",
		Started: t0.Add(-3*time.Hour - 12*time.Minute), Log: slog.New(slog.NewTextHandler(r.logs, nil)),
		Now: func() time.Time { return r.now }, BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond}
	for _, m := range mods {
		m(&o)
	}
	r.bot = New(o)
	return r
}

// run feeds batches through Run and stops it once the queue is drained.
func (r *rig) run(batches ...[]telegram.Update) {
	r.t.Helper()
	r.api.batches = append(r.api.batches, batches...)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.bot.Run(ctx) }()
	select {
	case <-r.api.idle:
	case <-time.After(5 * time.Second):
		r.t.Fatal("bot did not drain the updates")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			r.t.Fatalf("Run = %v", err)
		}
	case <-time.After(2 * time.Second):
		r.t.Fatal("Run did not return after cancel")
	}
}

var nextID int64 = 100

func msg(chat int64, text string, at time.Time) telegram.Update {
	nextID++
	return telegram.Update{UpdateID: nextID, Message: &telegram.Message{MessageID: nextID, Date: at.Unix(), Chat: telegram.Chat{ID: chat, Type: "group"}, Text: text}}
}

func press(chat int64, data string) telegram.Update {
	nextID++
	return telegram.Update{UpdateID: nextID, CallbackQuery: &telegram.CallbackQuery{ID: "cb" + data,
		Message: &telegram.Message{MessageID: 1, Chat: telegram.Chat{ID: chat, Type: "group"}}, Data: data}}
}

func TestBotAnswersOnlyTheConfiguredChat(t *testing.T) {
	r := newRig(t)
	r.run([]telegram.Update{
		msg(stranger, "/status SECRET-TEXT", t0),
		press(stranger, "traffic"),
		{UpdateID: 999, CallbackQuery: &telegram.CallbackQuery{ID: "orphan", Data: "status"}}, // no message: unknown chat
		msg(owner, "/status", t0),
		press(owner, "health"),
	})
	if len(r.api.sent) != 2 {
		t.Fatalf("replies = %d, want 2: %+v", len(r.api.sent), r.api.sent)
	}
	for _, s := range r.api.sent {
		if s.chat != owner || len(s.kb) != 2 {
			t.Fatalf("reply to %d / keyboard %v", s.chat, s.kb)
		}
	}
	if len(r.api.answers) != 1 || r.api.answers[0] != [2]string{"cbhealth", ""} {
		t.Fatalf("answers = %v", r.api.answers)
	}
	logs := r.logs.String()
	if strings.Count(logs, "unlisted chat ignored") != 3 || !strings.Contains(logs, "chat_id=4242") {
		t.Fatalf("reject log:\n%s", logs)
	}
	if strings.Contains(logs, "SECRET-TEXT") {
		t.Fatal("message text logged")
	}
}

func TestBotCommands(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Burst = 20 })
	ctx := context.Background()
	f := func(v uint64) *uint64 { return &v }
	i := func(v int64) *int64 { return &v }
	for k := range 3 {
		at := t0.Add(time.Duration(k-3) * time.Minute)
		x := store.Sample{At: at, OK: true, RxPowerDBm: f64(-16 - float64(k)/10), SoCTempC: f64(70 + float64(k)), OpticTempC: f64(47),
			PONRxBytes: f(uint64(k) * 7_500_000), PONTxBytes: f(uint64(k) * 750_000), UptimeSec: i(int64(1000 + 60*k))}
		if err := r.db.InsertSample(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.db.InsertSample(ctx, store.Sample{At: t0.Add(-30 * time.Second), ErrorKind: store.KindTimeout}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.AddTraffic(ctx, time.Date(2026, 11, 20, 10, 0, 0, 0, time.Local), store.Counters{RxBytes: 0, TxBytes: 0, UptimeSec: 10}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.AddTraffic(ctx, time.Date(2026, 11, 20, 10, 1, 0, 0, time.Local), store.Counters{RxBytes: 3 << 30, TxBytes: 1 << 29, UptimeSec: 70}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.AddTraffic(ctx, t0.Add(-time.Minute), store.Counters{RxBytes: 3<<30 + 10<<20, TxBytes: 1<<29 + 1<<20, UptimeSec: 130}); err != nil {
		t.Fatal(err)
	}

	r.run([]telegram.Update{
		msg(owner, "/start", t0), msg(owner, "/help", t0), msg(owner, "/status@RumahNetBot", t0),
		msg(owner, "/traffic", t0), msg(owner, "/history", t0), msg(owner, "/health", t0),
	}, []telegram.Update{msg(owner, "/foo", t0), msg(owner, "halo semua", t0), press(owner, "history"), press(owner, "bogus")})

	want := [][]string{
		{"<b>🏠 RumahNet Command Center</b>", "<code>/start</code> Mulai", "<code>/status</code> Status ONT", "<code>/traffic</code> Pemakaian",
			"<code>/history</code> Ringkasan", "<code>/health</code> Kesehatan", "<code>/help</code> Daftar", "tidak membuka sesi Telnet"},
		{"<b>🏠 RumahNet Command Center</b>"},
		{"🟢 <b>Status RumahNet</b>", "Kesehatan: <code>normal</code>",
			"<b>Koneksi &amp; Kecepatan</b>", "Link optik: <code>ok</code>", "WAN: <code>Connected</code>", "IPv4: <code>10.0.2.111</code> · CGNAT (RFC 1918)", "IPv6: <code>aktif</code>",
			"⬇️ <code>1,00 Mbps</code>  ⬆️ <code>100,0 Kbps</code>  <i>rata-rata ~60 dtk</i>",
			"<b>Optik &amp; Perangkat</b>", "Rx: <code>-16,05 dBm</code> · Tx: <code>2,36 dBm</code>",
			"Suhu SoC: <code>72,0 °C</code> · optik: <code>48,0 °C</code>", "Uptime ONT: <code>8 hari 1 jam</code>",
			"<i>Sampel " + t0.Add(-38*time.Second).Format("15:04:05 MST") + " · 38 detik lalu</i>"},
		{"<b>📈 Trafik Bulanan</b>", "<i>Desember 2026 · counter PON</i>", "⬇️ Unduh: <code>10,00 MiB</code>", "⬆️ Unggah: <code>1,00 MiB</code>",
			"∑ Total: <code>11,00 MiB</code>", "<b>Arsip</b>", "November 2026: <code>3,50 GiB</code> (⬇️ 3,00 GiB · ⬆️ 512,00 MiB)", "<i>Diperbarui "},
		{"<b>🕒 Ringkasan 24 Jam</b>", "Sampel: <code>4</code> · gagal: <code>1</code> · sebagian: <code>0</code>",
			"Rx optik: <code>-16,20 s.d. -16,00 dBm</code>", "Suhu SoC: <code>70,0 s.d. 72,0 °C</code>",
			"⬇️ Rata-rata: <code>1,00 Mbps</code>", "⬆️ Rata-rata: <code>100,0 Kbps</code>"},
		{"<b>💚 Kesehatan Sistem</b>", "Collector: 🟢 <code>normal</code>", "Poll: <code>1</code> · gagal: <code>0</code>",
			"Versi: <code>test</code>", "Uptime proses: <code>3 jam 12 menit</code>", "SQLite: <code>ok · 4 sampel</code>"},
		{"❔ <b>Perintah tidak dikenal</b>", "Ketik /help"},
		{"<b>🕒 Ringkasan 24 Jam</b>"}, // the history button
	}
	if len(r.api.sent) != len(want) {
		for _, s := range r.api.sent {
			t.Log(s.text)
		}
		t.Fatalf("replies = %d, want %d", len(r.api.sent), len(want))
	}
	for k, parts := range want {
		for _, p := range parts {
			if !strings.Contains(r.api.sent[k].text, p) {
				t.Errorf("reply %d lacks %q:\n%s", k, p, r.api.sent[k].text)
			}
		}
		for _, leak := range []string{"2001:", "::", "192.168.100.1"} {
			if strings.Contains(strings.ToLower(r.api.sent[k].text), leak) {
				t.Errorf("reply %d leaks %q", k, leak)
			}
		}
		if k != 2 && ipv4Re.MatchString(r.api.sent[k].text) {
			t.Errorf("non-status reply %d has an ipv4:\n%s", k, r.api.sent[k].text)
		}
	}
	if len(r.api.answers) != 2 || r.api.answers[0] != [2]string{"cbhistory", ""} || r.api.answers[1] != [2]string{"cbbogus", "Tombol tidak dikenal."} {
		t.Fatalf("answers = %v", r.api.answers)
	}
}

func TestBotStatusWhenStaleOrFailing(t *testing.T) {
	r := newRig(t)
	r.st.Record(t0, nil, errors.New("ont: dial tcp 192.0.2.1:23: connect: connection refused"))
	r.st.SetThroughput(nil, "rebooted")
	r.now = t0.Add(10 * time.Minute)
	text := r.bot.statusText(context.Background())
	for _, want := range []string{"🔴 <b>Status RumahNet</b>", "Kesehatan: <code>ONT tidak terjangkau</code> · koneksi Telnet ke ONT gagal",
		"⚠️ <b>Data usang</b>", "Kecepatan: <code>—</code> <i>(ONT baru reboot, dihitung lagi di poll berikutnya)</i>"} {
		if !strings.Contains(text, want) {
			t.Errorf("lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "192.0.2.1") || strings.Contains(text, "refused") {
		t.Fatalf("error text leaked:\n%s", text)
	}
	if h := r.bot.healthText(context.Background()); !strings.Contains(h, "Error terakhir: <code>koneksi Telnet ke ONT gagal</code>") ||
		!strings.Contains(h, "gagal: <code>1</code>") || !strings.Contains(h, "Collector: 🔴") {
		t.Fatalf("health:\n%s", h)
	}

	empty := newRig(t)
	empty.st = status.NewStore(time.Minute)
	empty.bot.o.Status = empty.st
	if text := empty.bot.statusText(context.Background()); !strings.HasPrefix(text, "🟡 <b>") || !strings.Contains(text, "menunggu poll pertama") || !strings.Contains(text, "Belum ada sampel") {
		t.Fatalf("no data yet:\n%s", text)
	}
	if text := empty.bot.historyText(context.Background()); !strings.Contains(text, "Belum ada sampel dalam 24 jam") {
		t.Fatalf("empty history:\n%s", text)
	}
}

func TestBotRateLimit(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Burst, o.RefillEvery = 2, time.Hour })
	r.run([]telegram.Update{msg(owner, "/status", t0), msg(owner, "/health", t0), msg(owner, "/status", t0), msg(owner, "/traffic", t0), press(owner, "status")})
	if len(r.api.sent) != 2 {
		t.Fatalf("replies = %d, want 2", len(r.api.sent))
	}
	if len(r.api.answers) != 1 || !strings.Contains(r.api.answers[0][1], "Terlalu cepat") {
		t.Fatalf("over-limit button must still be answered: %v", r.api.answers)
	}
	r.now = r.now.Add(time.Hour) // one token back
	if !r.bot.limit.take() || r.bot.limit.take() {
		t.Fatal("refill")
	}
}

func TestBotSkipsBacklogAndAdvancesOffset(t *testing.T) {
	r := newRig(t)
	old := msg(owner, "/status", t0.Add(-10*time.Minute))
	fresh := msg(owner, "/health", t0.Add(-5*time.Second))
	r.run([]telegram.Update{old}, []telegram.Update{fresh})
	if len(r.api.sent) != 1 || !strings.Contains(r.api.sent[0].text, "Kesehatan Sistem") {
		t.Fatalf("replies: %+v", r.api.sent)
	}
	if len(r.api.offsets) != 3 || r.api.offsets[0] != 0 || r.api.offsets[1] != old.UpdateID+1 || r.api.offsets[2] != fresh.UpdateID+1 {
		t.Fatalf("offsets = %v", r.api.offsets)
	}
}

func TestBotRetriesAfterErrors(t *testing.T) {
	r := newRig(t)
	r.api.errs = []error{errors.New("dial tcp: i/o timeout"), &telegram.APIError{Code: 502, Description: "Bad Gateway"}}
	r.run([]telegram.Update{msg(owner, "/status", t0)})
	if len(r.api.sent) != 1 || strings.Count(r.logs.String(), "getUpdates failed") != 2 {
		t.Fatalf("sent %d, logs:\n%s", len(r.api.sent), r.logs.String())
	}
}

func TestBotBackoff(t *testing.T) {
	b := New(Options{BackoffMin: 2 * time.Second, BackoffMax: time.Minute})
	plain := errors.New("network down")
	for fails, want := range map[int]time.Duration{1: 2 * time.Second, 2: 4 * time.Second, 3: 8 * time.Second, 6: time.Minute, 50: time.Minute} {
		if got := b.backoff(plain, fails); got != want {
			t.Errorf("fails %d: %v, want %v", fails, got, want)
		}
	}
	if got := b.backoff(&telegram.APIError{Code: http.StatusTooManyRequests, RetryAfter: 7 * time.Second}, 1); got != 7*time.Second {
		t.Errorf("429: %v", got)
	}
	for _, code := range []int{http.StatusUnauthorized, http.StatusConflict} {
		if got := b.backoff(&telegram.APIError{Code: code}, 1); got != time.Minute {
			t.Errorf("%d: %v", code, got)
		}
	}
}

func TestBotStopsDuringBackoff(t *testing.T) {
	r := newRig(t, func(o *Options) { o.BackoffMin, o.BackoffMax = time.Hour, time.Hour })
	r.api.errs = []error{errors.New("down")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.bot.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run kept sleeping after cancel")
	}
	if !strings.Contains(r.logs.String(), "telegram bot stopped") {
		t.Fatalf("logs:\n%s", r.logs.String())
	}
}

func TestBotRegistersMenuForTheAllowedChat(t *testing.T) {
	r := newRig(t)
	r.run([]telegram.Update{msg(owner, "/status", t0)})
	if len(r.api.menus) != 1 {
		t.Fatalf("setMyCommands calls = %d, want 1", len(r.api.menus))
	}
	c := r.api.menus[0]
	if c.polls != 0 {
		t.Fatalf("menu registered after %d polls, want before the first", c.polls)
	}
	if c.scope == nil || *c.scope != (telegram.BotCommandScope{Type: "chat", ChatID: owner}) {
		t.Fatalf("scope = %+v", c.scope)
	}
	var names []string
	for _, x := range c.cmds {
		names = append(names, x.Command)
	}
	if strings.Join(names, " ") != "start status traffic history health help" {
		t.Fatalf("commands = %v", names)
	}
	if len(r.api.sent) != 1 || !strings.Contains(r.logs.String(), "telegram command menu registered") {
		t.Fatalf("sent %d, logs:\n%s", len(r.api.sent), r.logs.String())
	}
}

// A failed setMyCommands (here a permanent refusal) must not stop polling,
// and is not retried before its backoff (the rig's clock stands still).
func TestBotMenuFailureDoesNotStopPolling(t *testing.T) {
	r := newRig(t)
	r.api.menuErr = []error{&telegram.APIError{Code: http.StatusBadRequest, Description: "Bad Request: chat not found"}}
	r.run([]telegram.Update{msg(owner, "/status", t0)}, []telegram.Update{msg(owner, "/health", t0)})
	if len(r.api.sent) != 2 {
		t.Fatalf("replies = %d, want 2", len(r.api.sent))
	}
	if len(r.api.menus) != 1 {
		t.Fatalf("setMyCommands calls = %d, want 1 (retry must wait for its backoff)", len(r.api.menus))
	}
	logs := r.logs.String()
	if strings.Count(logs, "setMyCommands failed, polling continues") != 1 || strings.Contains(logs, "menu registered") {
		t.Fatalf("logs:\n%s", logs)
	}
	if strings.Contains(logs, "1001234") {
		t.Fatalf("chat id logged:\n%s", logs)
	}
}

// At boot the network is often not up yet: setMyCommands and the first poll
// fail, and the menu is set once a poll succeeds, then never again.
func TestBotRetriesMenuAfterPollRecovers(t *testing.T) {
	var tick atomic.Int64
	r := newRig(t, func(o *Options) {
		o.Now = func() time.Time { return t0.Add(time.Duration(tick.Add(1)) * time.Second) }
	})
	down := errors.New("dial tcp: connect: network is unreachable")
	r.api.menuErr = []error{down}
	r.api.errs = []error{down}
	r.run([]telegram.Update{}, []telegram.Update{}) // polls: error, empty, empty, then idle
	if len(r.api.menus) != 2 {
		t.Fatalf("setMyCommands calls = %d, want 2", len(r.api.menus))
	}
	if r.api.menus[0].polls != 0 || r.api.menus[1].polls != 2 {
		t.Fatalf("calls after polls %d and %d, want 0 and 2 (after the first good poll)", r.api.menus[0].polls, r.api.menus[1].polls)
	}
	if s := r.api.menus[1].scope; s == nil || s.Type != "chat" || s.ChatID != owner {
		t.Fatalf("retry scope = %+v", s)
	}
	if len(r.api.offsets) != 4 || len(r.api.sent) != 0 {
		t.Fatalf("polls = %d, sent = %d", len(r.api.offsets), len(r.api.sent))
	}
	logs := r.logs.String()
	if strings.Count(logs, "setMyCommands failed") != 1 || strings.Count(logs, "telegram command menu registered") != 1 {
		t.Fatalf("logs:\n%s", logs)
	}
}

func TestMenuMatchesCommands(t *testing.T) {
	valid := regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	seen := map[string]bool{}
	for _, c := range menu {
		if !valid.MatchString(c.Command) || c.Description == "" || len([]rune(c.Description)) > 256 {
			t.Errorf("invalid menu entry %+v", c)
		}
		if _, ok := commands[c.Command]; !ok || seen[c.Command] {
			t.Errorf("menu entry %q has no handler or repeats", c.Command)
		}
		seen[c.Command] = true
	}
	if len(seen) != len(commands) {
		t.Errorf("menu has %d commands, handlers %d", len(seen), len(commands))
	}
}

func TestCommandParsing(t *testing.T) {
	for in, want := range map[string]string{"/status": "status", "/STATUS@RumahNetBot": "status", "  /traffic now ": "traffic", "/": ""} {
		got, ok := command(in)
		if got != want || ok != (want != "") {
			t.Errorf("command(%q) = %q %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "status", "halo /status"} {
		if _, ok := command(in); ok {
			t.Errorf("command(%q) accepted", in)
		}
	}
}

func TestFormatting(t *testing.T) {
	for in, want := range map[float64]string{12_345_678: "12,35 Mbps", 850_000: "850,0 Kbps", 999: "999 bps", 0: "0 bps"} {
		if got := speed(in); got != want {
			t.Errorf("speed(%v) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[int64]string{0: "0", 999: "999", 1440: "1.440", 43200: "43.200", 1234567: "1.234.567"} {
		if got := count(in); got != want {
			t.Errorf("count(%d) = %q", in, got)
		}
	}
	if size(512) != "512 B" || size(3<<30) != "3,00 GiB" || monthLabel("2026-11") != "November 2026" {
		t.Error("size/monthLabel")
	}
}

func TestKeyboardKeepsCallbackData(t *testing.T) {
	want := map[string]string{"📊 Status": "status", "📈 Trafik": "traffic", "🕒 Riwayat 24j": "history", "💚 Kesehatan": "health"}
	n := 0
	for _, row := range keyboard {
		for _, b := range row {
			n++
			if want[b.Text] != b.CallbackData {
				t.Errorf("button %q sends %q", b.Text, b.CallbackData)
			}
			if _, ok := commands[b.CallbackData]; !ok {
				t.Errorf("button %q has no command", b.Text)
			}
		}
	}
	if n != len(want) {
		t.Fatalf("%d buttons", n)
	}
}

var (
	ipv4Re = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`)
	ipv6Re = regexp.MustCompile(`(?i)\b[0-9a-f]{1,4}(:[0-9a-f]{0,4}){3,7}\b|::`) // HH:MM:SS has two colons
	macRe  = regexp.MustCompile(`(?i)\b[0-9a-f]{2}([:-][0-9a-f]{2}){5}\b`)
)

// TestRepliesAreSafeHTML renders every reply, in good, failing and
// database-less states, with markup in every text the ONT or the build can
// supply, and checks each is valid Telegram HTML with the values escaped
// and no ONT management address, IPv6, MAC, chat id or secret. Only /status
// carries the WAN IPv4 address.
func TestRepliesAreSafeHTML(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Version = `v1<script>&"x"` })
	r.st.Record(t0.Add(-5*time.Second), &ont.Snapshot{
		CollectedAt: t0.Add(-5 * time.Second),
		Device:      &ont.Device{Model: "<b>HG</b>", UptimeSeconds: 100},
		Optic:       &ont.Optic{LinkStatus: "<i>los</i> & 'x'", RxPowerDBm: f64(-30), TxPowerDBm: f64(2)},
		Temps:       &ont.Temperatures{SoCC: f64(90), OpticC: f64(70)},
		WAN:         &ont.WAN{Status: "a<b>c", IPv4: "203.0.113.56", IPv4Class: ont.ClassPublic, HasIPv6Prefix: false},
		Errors:      []string{"dial 192.168.100.1 password=hunter2"},
	}, nil)
	ctx := context.Background()
	var texts []string
	for _, name := range []string{"start", "status", "traffic", "history", "health"} {
		texts = append(texts, commands[name](r.bot, ctx))
	}
	r.st.Record(t0, nil, errors.New("ont: dial tcp 192.0.2.1:23: connect: connection refused"))
	r.now = t0.Add(10 * time.Minute)
	texts = append(texts, r.bot.statusText(ctx), r.bot.healthText(ctx), unknownCommand)
	r.bot.o.Store = nil
	texts = append(texts, r.bot.trafficText(ctx), r.bot.historyText(ctx), r.bot.healthText(ctx))

	for k, text := range texts {
		if err := telegram.CheckHTML(text); err != nil {
			t.Errorf("reply %d: %v\n%s", k, err, text)
		}
		if n := len([]rune(text)); n > 1500 {
			t.Errorf("reply %d: %d characters", k, n)
		}
		first, _, _ := strings.Cut(text, "\n")
		if !strings.Contains(first, "<b>") {
			t.Errorf("reply %d: no bold header: %q", k, first)
		}
		for _, leak := range []string{"<script", "<i>los", "a<b>c", "<b>HG", "hunter2", "refused", "192.168.100.1", "192.0.2.1", "1001234", "TEST-TOKEN"} {
			if strings.Contains(text, leak) {
				t.Errorf("reply %d leaks %q:\n%s", k, leak, text)
			}
		}
		if ipv6Re.MatchString(text) || macRe.MatchString(text) {
			t.Errorf("reply %d has ipv6/mac:\n%s", k, text)
		}
		isStatus := k == 1 || k == 5
		if !isStatus && ipv4Re.MatchString(text) {
			t.Errorf("non-status reply %d has an ipv4:\n%s", k, text)
		}
	}
	status := texts[1]
	for _, want := range []string{"🟡 <b>Status RumahNet</b>", "<code>&lt;i&gt;los&lt;/i&gt; &amp; &#39;x&#39;</code>", "WAN: <code>a&lt;b&gt;c</code>",
		"IPv4: <code>203.0.113.56</code> · IP publik",
		"IPv6: <code>tidak aktif</code>", "⚠️ <code>1</code> bagian data gagal dibaca.", "⚠️ Rx di luar batas <code>-25 s.d. -8 dBm</code>"} {
		if !strings.Contains(status, want) {
			t.Errorf("status lacks %q:\n%s", want, status)
		}
	}
	if !strings.Contains(texts[4], "Versi: <code>v1&lt;script&gt;&amp;&#34;x&#34;</code>") {
		t.Errorf("version not escaped:\n%s", texts[4])
	}
	if !strings.Contains(texts[8], "🔴 Database tidak tersedia.") || !strings.Contains(texts[10], "SQLite: <code>error (no database)</code>") {
		t.Errorf("no-database replies:\n%s\n%s", texts[8], texts[10])
	}
}

func TestBotStatusWANIPv4Variants(t *testing.T) {
	for _, tc := range []struct {
		name string
		wan  ont.WAN
		want string
	}{
		{"rfc1918", ont.WAN{Status: "Enable", IPv4: "10.0.2.111", IPv4Class: ont.ClassRFC1918, BehindCGNAT: true}, "IPv4: <code>10.0.2.111</code> · CGNAT (RFC 1918)"},
		{"rfc6598", ont.WAN{Status: "Enable", IPv4: "100.64.3.4", IPv4Class: ont.ClassRFC6598, BehindCGNAT: true}, "IPv4: <code>100.64.3.4</code> · CGNAT (RFC 6598)"},
		{"public", ont.WAN{Status: "Enable", IPv4: "203.0.113.56", IPv4Class: ont.ClassPublic}, "IPv4: <code>203.0.113.56</code> · IP publik"},
		{"other", ont.WAN{Status: "Enable", IPv4: "169.254.1.1", IPv4Class: ont.ClassOther}, "IPv4: <code>169.254.1.1</code> · alamat khusus"},
		{"none", ont.WAN{Status: "Disconnected", IPv4: "", IPv4Class: ont.ClassNone}, "IPv4: <code>tidak ada</code>"},
		{"empty", ont.WAN{Status: "Disconnected"}, "IPv4: <code>tidak ada</code>"},
		{"html-escape", ont.WAN{Status: "Enable", IPv4: "10.0.0.1<x>", IPv4Class: ont.ClassRFC1918, BehindCGNAT: true}, "IPv4: <code>10.0.0.1&lt;x&gt;</code> · CGNAT (RFC 1918)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := wanIPv4Line(&tc.wan)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "()") {
				t.Fatalf("empty parens in %q", got)
			}
			if err := telegram.CheckHTML(got); err != nil {
				t.Fatalf("invalid HTML %q: %v", got, err)
			}
		})
	}
}
