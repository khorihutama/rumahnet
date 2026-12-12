// Package bot answers read-only Telegram commands about the home network.
//
// It long-polls getUpdates (no webhook, so nothing listens for inbound
// connections), answers only the one configured chat, and reads from the
// collector's in-memory status and the SQLite store. It never opens a Telnet
// session: the ONT allows one at a time and the collector owns it.
package bot

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/khorihutama/rumahnet/internal/alert"
	"github.com/khorihutama/rumahnet/internal/status"
	"github.com/khorihutama/rumahnet/internal/store"
	"github.com/khorihutama/rumahnet/internal/telegram"
)

// API is the part of the Bot API the bot uses (telegram.API in production).
type API interface {
	GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]telegram.Update, error)
	SendMessage(ctx context.Context, chatID int64, text string, kb telegram.Keyboard) error
	AnswerCallback(ctx context.Context, id, text string) error
	SetMyCommands(ctx context.Context, commands []telegram.BotCommand, scope *telegram.BotCommandScope) error
}

// Options configures a Bot.
type Options struct {
	API     API
	ChatID  int64 // the only chat that gets answers
	Status  *status.Store
	Store   *store.Store
	Limits  alert.Config
	Version string
	Started time.Time // process start, for /health
	Log     *slog.Logger
	Now     func() time.Time

	PollWait    time.Duration // getUpdates long-poll wait; default 50s
	BackoffMin  time.Duration // first retry after an error; default 2s
	BackoffMax  time.Duration // default 5m
	MaxAge      time.Duration // older messages are skipped (backlog after downtime); default 2m
	Burst       int           // commands answered back to back; default 6
	RefillEvery time.Duration // one more command allowed per interval; default 2s
}

// Bot is created with New and started with Run.
type Bot struct {
	o       Options
	limit   *bucket
	rejects *bucket // caps "unlisted chat" log lines
}

// New fills in defaults.
func New(o Options) *Bot {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Started.IsZero() {
		o.Started = o.Now()
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&o.PollWait, 50*time.Second)
	def(&o.BackoffMin, 2*time.Second)
	def(&o.BackoffMax, 5*time.Minute)
	def(&o.MaxAge, 2*time.Minute)
	def(&o.RefillEvery, 2*time.Second)
	if o.Burst <= 0 {
		o.Burst = 6
	}
	return &Bot{
		o:       o,
		limit:   newBucket(o.Burst, o.RefillEvery, o.Now),
		rejects: newBucket(10, 6*time.Second, o.Now),
	}
}

// Run polls until ctx is canceled, then returns nil. Network and API errors
// are retried with exponential backoff; alerts are sent separately and are
// not affected. It first registers the "/" command menu for the allowed
// chat; when that fails, polling starts anyway and the menu is retried
// after successful polls until it is set once.
func (b *Bot) Run(ctx context.Context) error {
	b.o.Log.Info("telegram bot started", "mode", "getUpdates long polling")
	var m menuState
	b.setMenu(ctx, &m)
	var offset int64
	fails := 0
	for ctx.Err() == nil {
		ups, err := b.o.API.GetUpdates(ctx, offset, b.o.PollWait)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			fails++
			wait := b.backoff(err, fails)
			b.o.Log.Warn("telegram getUpdates failed", "err", err, "retry_in", wait.String())
			if !sleep(ctx, wait) {
				break
			}
			continue
		}
		fails = 0
		b.setMenu(ctx, &m) // Telegram answered, so the network is back
		for _, u := range ups {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			b.handle(ctx, u)
		}
	}
	b.o.Log.Info("telegram bot stopped")
	return nil
}

// backoff doubles from BackoffMin up to BackoffMax. Telegram's retry_after
// wins on 429; a revoked token (401) or another poller/webhook (409) wait
// the maximum, because retrying sooner cannot help.
func (b *Bot) backoff(err error, fails int) time.Duration {
	if e, ok := telegram.AsAPIError(err); ok {
		switch {
		case e.Code == http.StatusTooManyRequests && e.RetryAfter > 0:
			return min(e.RetryAfter, b.o.BackoffMax)
		case e.Code == http.StatusUnauthorized || e.Code == http.StatusNotFound || e.Code == http.StatusConflict:
			return b.o.BackoffMax
		}
	}
	d := b.o.BackoffMin
	for i := 1; i < fails && d < b.o.BackoffMax; i++ {
		d *= 2
	}
	return min(d, b.o.BackoffMax)
}

// menu is the "/" list Telegram shows in the allowed chat. It names every
// key of commands; TestMenuMatchesCommands keeps the two in step.
var menu = []telegram.BotCommand{
	{Command: "start", Description: "Mulai dan tampilkan tombol cepat"},
	{Command: "status", Description: "Status ONT, optik, suhu, dan kecepatan rata-rata"},
	{Command: "traffic", Description: "Pemakaian trafik bulan ini dan arsip"},
	{Command: "history", Description: "Ringkasan 24 jam terakhir"},
	{Command: "health", Description: "Kesehatan collector, versi, dan SQLite"},
	{Command: "help", Description: "Daftar perintah dan tombol cepat"},
}

// menuState tracks the menu registration within one Run.
type menuState struct {
	done  bool
	fails int
	next  time.Time // no retry before this, spaced like the poll backoff
}

// setMenu registers menu for the allowed chat only (scope "chat"), so the
// list is not public. A failure is logged and never stops polling. It sends
// no chat message.
func (b *Bot) setMenu(ctx context.Context, m *menuState) {
	if m.done || b.o.Now().Before(m.next) {
		return
	}
	err := b.o.API.SetMyCommands(ctx, menu, &telegram.BotCommandScope{Type: "chat", ChatID: b.o.ChatID})
	if err == nil {
		m.done = true
		b.o.Log.Info("telegram command menu registered", "commands", len(menu), "scope", "chat")
		return
	}
	if ctx.Err() != nil {
		return
	}
	m.fails++
	wait := b.backoff(err, m.fails)
	m.next = b.o.Now().Add(wait)
	b.o.Log.Warn("telegram setMyCommands failed, polling continues", "err", err, "retry_after_poll_in", wait.String())
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// commands maps a command or button to its reply.
var commands = map[string]func(*Bot, context.Context) string{
	"start":   (*Bot).help,
	"help":    (*Bot).help,
	"status":  (*Bot).statusText,
	"traffic": (*Bot).trafficText,
	"history": (*Bot).historyText,
	"health":  (*Bot).healthText,
}

// keyboard labels carry an icon; callback_data stays the command name.
var keyboard = telegram.Keyboard{
	{{Text: "📊 Status", CallbackData: "status"}, {Text: "📈 Trafik", CallbackData: "traffic"}},
	{{Text: "🕒 Riwayat 24j", CallbackData: "history"}, {Text: "💚 Kesehatan", CallbackData: "health"}},
}

// unknownCommand leaves /help as plain text so Telegram makes it tappable.
var unknownCommand = "❔ " + telegram.B("Perintah tidak dikenal") + "\n" + telegram.Esc("Ketik /help untuk daftar perintah.")

func (b *Bot) handle(ctx context.Context, u telegram.Update) {
	switch {
	case u.Message != nil:
		m := u.Message
		if m.Chat.ID != b.o.ChatID {
			b.reject("message", m.Chat)
			return
		}
		if b.o.Now().Sub(time.Unix(m.Date, 0)) > b.o.MaxAge {
			return // queued while the bot was down: answering now would confuse
		}
		name, ok := command(m.Text)
		if !ok {
			return // plain chat text: stay quiet
		}
		if !b.limit.take() {
			return
		}
		reply, known := commands[name]
		text := unknownCommand
		if known {
			text = reply(b, ctx)
		}
		b.send(ctx, text)

	case u.CallbackQuery != nil:
		q := u.CallbackQuery
		if q.Message == nil || q.Message.Chat.ID != b.o.ChatID {
			chat := telegram.Chat{}
			if q.Message != nil {
				chat = q.Message.Chat
			}
			b.reject("callback_query", chat)
			return
		}
		if !b.limit.take() {
			b.answer(ctx, q.ID, "Terlalu cepat. Coba lagi beberapa detik lagi.")
			return
		}
		reply, known := commands[q.Data]
		if !known || q.Data == "start" {
			b.answer(ctx, q.ID, "Tombol tidak dikenal.")
			return
		}
		b.answer(ctx, q.ID, "")
		b.send(ctx, reply(b, ctx))
	}
}

// command returns the command name of "/status" or "/status@SomeBot args".
func command(text string) (string, bool) {
	f := strings.Fields(text)
	if len(f) == 0 || !strings.HasPrefix(f[0], "/") {
		return "", false
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(f[0], "/"), "@")
	return strings.ToLower(name), name != ""
}

// reject logs an update from a chat that is not TELEGRAM_CHAT_ID: chat id
// and type only, never the text, at most a few lines a minute.
func (b *Bot) reject(kind string, chat telegram.Chat) {
	if b.rejects.take() {
		b.o.Log.Warn("telegram update from an unlisted chat ignored", "kind", kind, "chat_id", chat.ID, "chat_type", clip(chat.Type))
	}
}

func (b *Bot) send(ctx context.Context, text string) {
	if err := b.o.API.SendMessage(ctx, b.o.ChatID, text, keyboard); err != nil && ctx.Err() == nil {
		b.o.Log.Error("telegram reply failed", "err", err)
	}
}

func (b *Bot) answer(ctx context.Context, id, text string) {
	if err := b.o.API.AnswerCallback(ctx, id, text); err != nil && ctx.Err() == nil {
		b.o.Log.Warn("telegram answerCallbackQuery failed", "err", err)
	}
}

func clip(s string) string {
	if len(s) > 32 {
		return s[:32]
	}
	return s
}

// bucket is a token bucket: burst tokens, one more every refill.
type bucket struct {
	mu     sync.Mutex
	burst  int
	refill time.Duration
	now    func() time.Time
	tokens float64
	last   time.Time
}

func newBucket(burst int, refill time.Duration, now func() time.Time) *bucket {
	return &bucket{burst: burst, refill: refill, now: now, tokens: float64(burst), last: now()}
}

func (k *bucket) take() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	if el := now.Sub(k.last); el > 0 {
		k.tokens = min(float64(k.burst), k.tokens+el.Seconds()/k.refill.Seconds())
	}
	k.last = now
	if k.tokens < 1 {
		return false
	}
	k.tokens--
	return true
}

// errNoStore is reported when the bot runs without a database.
var errNoStore = errors.New("no database")
