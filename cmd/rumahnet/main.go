// Command rumahnet polls a Huawei ONT over local Telnet (read-only), keeps
// samples and monthly PON traffic in SQLite, sends Telegram alerts on state
// changes and serves a local dashboard.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/khorihutama/rumahnet/internal/alert"
	"github.com/khorihutama/rumahnet/internal/bot"
	"github.com/khorihutama/rumahnet/internal/config"
	"github.com/khorihutama/rumahnet/internal/ont"
	"github.com/khorihutama/rumahnet/internal/status"
	"github.com/khorihutama/rumahnet/internal/store"
	"github.com/khorihutama/rumahnet/internal/telegram"
	"github.com/khorihutama/rumahnet/internal/web"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// started is the process start, reported by the bot's /health.
var started = time.Now()

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, lookup config.Lookup, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rumahnet", flag.ContinueOnError)
	fs.SetOutput(stderr)
	once := fs.Bool("once", false, "poll the ONT once, print a sanitized JSON snapshot and exit (0 = complete)")
	testAlert := fs.Bool("test-alert", false, "send one test message to Telegram and exit")
	envPath := fs.String("env", ".env", "path to the .env file; a missing file is ignored")
	showVersion := fs.Bool("version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, version)
		return 0
	}
	if *once && *testAlert {
		fmt.Fprintln(stderr, "--once and --test-alert cannot be combined")
		return 2
	}

	log := slog.New(slog.NewTextHandler(stderr, nil))
	cfg, err := config.Load(*envPath, lookup)
	if err != nil {
		log.Error("invalid configuration", "err", err)
		return 1
	}

	switch {
	case *testAlert:
		return sendTestAlert(ctx, cfg, log)
	case *once:
		return pollOnce(ctx, cfg, stdout, log)
	default:
		return daemon(ctx, cfg, log)
	}
}

func newCollector(cfg config.Config) *ont.Collector {
	return ont.NewCollector(ont.Config{
		Addr:        cfg.ONTAddr,
		Username:    cfg.ONTUsername,
		Password:    cfg.ONTPassword,
		DialTimeout: cfg.DialTimeout,
		IOTimeout:   cfg.IOTimeout,
	})
}

func newTelegram(cfg config.Config) *telegram.Client {
	return telegram.New(telegram.Options{BaseURL: cfg.TelegramBaseURL, Token: cfg.TelegramToken, ChatID: cfg.TelegramChatID})
}

func pollOnce(ctx context.Context, cfg config.Config, stdout io.Writer, log *slog.Logger) int {
	if err := cfg.RequireONT(); err != nil {
		log.Error("cannot poll", "err", err)
		return 1
	}
	pctx, cancel := context.WithTimeout(ctx, cfg.PollTimeout)
	defer cancel()
	snap, err := newCollector(cfg).Poll(pctx)
	if err != nil {
		log.Error("poll failed", "err", err)
		return 1
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(snap); err != nil {
		log.Error("write snapshot", "err", err)
		return 1
	}
	if !snap.Complete() {
		log.Warn("poll finished with errors", "errors", len(snap.Errors))
		return 1
	}
	return 0
}

func sendTestAlert(ctx context.Context, cfg config.Config, log *slog.Logger) int {
	if !cfg.TelegramEnabled() {
		log.Error("TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID must be set to send a test alert")
		return 1
	}
	a := alert.Alert{
		Key:   alert.KeyTest,
		Level: alert.LevelEvent,
		Title: "Uji Notifikasi RumahNet",
		Note:  "Notifier Telegram terhubung. Tidak ada tindakan yang diperlukan.",
		At:    time.Now(),
	}
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := newTelegram(cfg).Send(sctx, a.HTML()); err != nil {
		log.Error("test alert failed", "err", err)
		return 1
	}
	log.Info("test alert sent")
	return 0
}

func daemon(ctx context.Context, cfg config.Config, log *slog.Logger) int {
	if err := cfg.RequireONT(); err != nil {
		log.Error("cannot start", "err", err)
		return 1
	}
	db, err := store.Open(ctx, store.Options{Path: cfg.DBPath, Retention: cfg.SampleRetention, Location: time.Local})
	if err != nil {
		log.Error("cannot open database", "err", err)
		return 1
	}
	defer db.Close()

	p := newPoller(cfg, db, log)
	if p.tg == nil {
		log.Warn("Telegram is not configured; alerts are only logged")
	}

	srvErr := make(chan error, 1)
	if cfg.HTTPBind != "" {
		dash, err := web.New(web.Options{
			Status: p.status, Store: db, Limits: cfg.Alert,
			User: cfg.DashboardUser, Password: cfg.DashboardPassword, TrustedOrigins: cfg.TrustedOrigins, AllowedHosts: cfg.AllowedHosts,
			Version: version, Log: log,
		})
		if err != nil {
			log.Error("dashboard", "err", err)
			return 1
		}
		ln, err := web.Listen(cfg.HTTPBind) // IPv4 only unless HTTP_BIND names an IPv6 address
		if err != nil {
			log.Error("dashboard", "err", err)
			return 1
		}
		srv := &http.Server{
			Handler:           dash,
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       10 * time.Second,
			WriteTimeout:      10 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    8 << 10,
		}
		go func() { srvErr <- srv.Serve(ln) }()
		defer func() {
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
		}()
		log.Info("dashboard listening", "addr", ln.Addr().String(), "login", cfg.DashboardLogin())
	}

	// The bot stops with the daemon: cancel runs before Wait (defers are LIFO),
	// also when the daemon returns because the dashboard failed.
	var bots sync.WaitGroup
	defer bots.Wait()
	botCtx, stopBot := context.WithCancel(ctx)
	defer stopBot()
	if cfg.TelegramBotEnabled() {
		chatID, _ := strconv.ParseInt(cfg.TelegramChatID, 10, 64) // config checked it is numeric
		b := bot.New(bot.Options{
			API:    telegram.NewAPI(telegram.Options{BaseURL: cfg.TelegramBaseURL, Token: cfg.TelegramToken}),
			ChatID: chatID, Status: p.status, Store: db, Limits: cfg.Alert,
			Version: version, Started: started, Log: log,
		})
		bots.Go(func() { _ = b.Run(botCtx) })
	}

	log.Info("collector started", "version", version, "config", cfg.Summary())
	tick := time.NewTicker(cfg.PollInterval)
	defer tick.Stop()
	for {
		p.tick(ctx)
		select {
		case <-ctx.Done():
			log.Info("shutting down")
			return 0
		case err := <-srvErr:
			if !errors.Is(err, http.ErrServerClosed) {
				log.Error("dashboard stopped", "err", err)
				return 1
			}
		case <-tick.C:
		}
	}
}

// Login backoff after the ONT rejects the credentials: 5m, 10m, 20m, ... up
// to 6h between attempts. A wrong password then costs about a dozen login
// attempts on the first day instead of one per poll (~1,440 at 60s), which
// keeps the ONT account from being locked and limits plaintext retries.
const (
	authBackoffMin = 5 * time.Minute
	authBackoffMax = 6 * time.Hour
)

type authBackoff struct {
	min, max time.Duration
	failures int
	until    time.Time
}

func (b *authBackoff) blocked(now time.Time) bool { return now.Before(b.until) }

// failed records a rejected login and returns the pause before the next try.
func (b *authBackoff) failed(now time.Time) time.Duration {
	d := b.max
	if b.failures < 32 {
		if next := b.min << b.failures; next > 0 && next < b.max {
			d = next
		}
	}
	b.failures++
	b.until = now.Add(d)
	return d
}

func (b *authBackoff) reset() { b.failures, b.until = 0, time.Time{} }

// pruneEvery is how often samples past the retention period are deleted.
const pruneEvery = time.Hour

// poller runs one poll per tick and turns the result into status, stored
// samples, monthly traffic and alerts.
type poller struct {
	cfg       config.Config
	collector *ont.Collector
	status    *status.Store
	db        *store.Store
	engine    *alert.Engine
	tg        *telegram.Client
	log       *slog.Logger
	backoff   authBackoff
	now       func() time.Time
	lastPrune time.Time
	// lastReading is the previous good PON counter reading, for the speed.
	lastReading *store.Reading
}

func newPoller(cfg config.Config, db *store.Store, log *slog.Logger) *poller {
	p := &poller{
		cfg:       cfg,
		collector: newCollector(cfg),
		status:    status.NewStore(cfg.PollInterval),
		db:        db,
		engine:    alert.NewEngine(cfg.Alert),
		log:       log,
		backoff:   authBackoff{min: authBackoffMin, max: authBackoffMax},
		now:       time.Now,
	}
	p.status.SetClock(func() time.Time { return p.now() })
	if cfg.TelegramEnabled() {
		p.tg = newTelegram(cfg)
	}
	return p
}

func (p *poller) tick(ctx context.Context) {
	if p.backoff.blocked(p.now()) {
		return // login paused after a rejected password
	}
	pctx, cancel := context.WithTimeout(ctx, p.cfg.PollTimeout)
	snap, err := p.collector.Poll(pctx)
	cancel()
	if ctx.Err() != nil {
		return // shutting down: not an ONT failure
	}
	now := p.now()
	switch {
	case errors.Is(err, ont.ErrAuth):
		pause := p.backoff.failed(now)
		p.log.Error("ONT rejected the login; pausing login attempts. Fix ONT_USERNAME/ONT_PASSWORD and restart",
			"attempt", p.backoff.failures, "retry_in", pause.String(), "retry_at", p.backoff.until.Format(time.RFC3339))
	case err == nil:
		if p.backoff.failures > 0 {
			p.log.Info("ONT accepted the login again")
		}
		p.backoff.reset()
	}
	p.status.Record(now, snap, err)
	p.status.SetLoginPausedUntil(p.backoff.until)
	p.persist(ctx, now, snap, err)
	if err != nil {
		p.log.Warn("poll failed", "err", err)
	} else {
		p.log.Info("poll ok", "duration_ms", snap.DurationMS, "errors", len(snap.Errors))
		for _, e := range snap.Errors {
			p.log.Warn("poll section failed", "err", e)
		}
	}

	for _, a := range p.engine.Observe(now, snap, err) {
		p.log.Warn("alert", "key", a.Key, "level", a.Level, "title", a.Title)
		if p.tg == nil {
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if err := p.tg.Send(sctx, a.HTML()); err != nil {
			p.log.Error("telegram send failed", "key", a.Key, "err", err)
		}
		cancel()
	}
}

// updateThroughput turns the last two good counter readings into an
// average speed. A poll without counters clears the speed but keeps the
// previous reading, so the next good poll measures over the longer window
// (up to store.MaxRateWindow).
func (p *poller) updateThroughput(now time.Time, x store.Sample) {
	c, ok := x.Counters()
	if !ok {
		p.status.SetThroughput(nil, "no_sample")
		return
	}
	cur := store.Reading{At: now, Counters: c}
	prev := p.lastReading
	p.lastReading = &cur
	if prev == nil {
		p.status.SetThroughput(nil, string(store.GapFirst))
		return
	}
	t, gap := store.Rate(*prev, cur)
	if gap != store.GapNone {
		p.status.SetThroughput(nil, string(gap))
		return
	}
	p.status.SetThroughput(&status.Throughput{RxBps: t.RxBps, TxBps: t.TxBps, WindowSec: t.Window.Seconds(), At: t.At}, "")
}

// persist stores the sample and folds the PON counters into the monthly
// totals. Database errors are logged; polling and alerts carry on.
func (p *poller) persist(ctx context.Context, now time.Time, snap *ont.Snapshot, pollErr error) {
	x := store.SampleFromPoll(now, snap, pollErr)
	if err := p.db.InsertSample(ctx, x); err != nil {
		p.log.Error("store sample", "err", err)
	}
	p.updateThroughput(now, x)
	if c, ok := x.Counters(); ok {
		u, err := p.db.AddTraffic(ctx, now, c)
		switch {
		case err != nil:
			p.log.Error("store traffic", "err", err)
		case u.Step == store.StepReset || u.Step == store.StepWrap || u.Step == store.StepAnomaly:
			p.log.Info("traffic counter adjusted", "step", u.Step, "month", u.Month, "rx_delta", u.RxDelta, "tx_delta", u.TxDelta)
		}
	}
	if now.Sub(p.lastPrune) >= pruneEvery {
		n, err := p.db.Prune(ctx, now)
		if err != nil {
			p.log.Error("prune samples", "err", err)
		} else if n > 0 {
			p.log.Info("pruned old samples", "rows", n)
		}
		p.lastPrune = now
	}
}
