// Package web serves the local dashboard: HTML, CSS and JS embedded in the
// binary (no CDN, works offline on the LAN), a JSON API backed by the live
// status and the SQLite store, and an optional admin login.
package web

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/khorihutama/rumahnet/internal/alert"
	"github.com/khorihutama/rumahnet/internal/status"
	"github.com/khorihutama/rumahnet/internal/store"
)

//go:embed assets
var assets embed.FS

// Options configures the dashboard.
type Options struct {
	Status *status.Store
	Store  *store.Store
	Limits alert.Config // thresholds drawn on the dashboard
	// User and Password switch the login on. Empty means no login, which
	// the config only allows on a loopback bind.
	User, Password string
	// TrustedOrigins are exact Origin values ("https://host[:port]") whose
	// POSTs are accepted although they do not match the Host header, for a
	// reverse proxy in front of the dashboard. config.Load canonicalizes them.
	TrustedOrigins []string
	// AllowedHosts are extra host names (no port) accepted in the Host
	// header besides loopback, private and CGNAT addresses and the hosts of
	// TrustedOrigins. Anything else is refused against DNS rebinding.
	AllowedHosts []string
	Version      string
	Log          *slog.Logger
	Now          func() time.Time
}

// Server is an http.Handler.
type Server struct {
	opt      Options
	creds    credentials
	auth     bool
	sessions *sessions
	limiter  *limiter
	csrf     *csrfSigner
	pages    *template.Template
	handler  http.Handler
}

// New builds the dashboard handler.
func New(o Options) (*Server, error) {
	if o.Status == nil || o.Store == nil {
		return nil, errors.New("web: Status and Store are required")
	}
	if (o.User == "") != (o.Password == "") {
		return nil, errors.New("web: set both User and Password, or neither")
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	pages, err := template.ParseFS(assets, "assets/index.html", "assets/login.html")
	if err != nil {
		return nil, fmt.Errorf("web: templates: %w", err)
	}
	signer, err := newCSRFSigner()
	if err != nil {
		return nil, fmt.Errorf("web: csrf key: %w", err)
	}
	s := &Server{
		csrf:     signer,
		opt:      o,
		auth:     o.User != "",
		creds:    newCredentials(o.User, o.Password),
		sessions: newSessions(),
		limiter:  newLimiter(),
		pages:    pages,
	}
	static, err := fs.Sub(assets, "assets/static")
	if err != nil {
		return nil, err
	}
	files, err := fs.ReadDir(static, ".")
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	// One exact route per embedded file: /assets/ itself and unknown names
	// fall through to the mux's 404, so there is no directory listing.
	for _, f := range files {
		if !f.Type().IsRegular() {
			continue
		}
		name := f.Name()
		mux.HandleFunc("GET /assets/"+name, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeFileFS(w, r, static, name)
		})
	}
	mux.HandleFunc("GET /{$}", s.page(s.index))
	mux.HandleFunc("GET /api/status", s.api(s.apiStatus))
	mux.HandleFunc("GET /api/traffic", s.api(s.apiTraffic))
	mux.HandleFunc("GET /api/history", s.api(s.apiHistory))
	if s.auth {
		mux.HandleFunc("GET /login", s.loginPage)
		mux.HandleFunc("POST /login", s.login)
		mux.HandleFunc("POST /logout", s.logout)
	}
	// Rejects cross-origin POSTs (Sec-Fetch-Site / Origin) on top of the
	// double-submit CSRF token checked by the login and logout handlers.
	logs := newLogLimiter(o.Log, rejectLogBurst, time.Minute)
	guarded := newOriginGuard(o.TrustedOrigins, logs, mux)
	// The Host check runs first: a page served under a rebound DNS name
	// never reaches the API, even with a stolen-looking same-origin request.
	s.handler = securityHeaders(newHostGuard(allowedHostNames(o.TrustedOrigins, o.AllowedHosts), logs, guarded))
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

// contentSecurityPolicy allows only same-origin files: no inline script or
// style, no framing, forms post only to this origin.
const contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; " +
	"connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		// same-origin, not no-referrer: no-referrer also makes the browser
		// send "Origin: null" on the dashboard's own form POSTs. Other sites
		// still receive no Referer at all.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

// ListenNetwork picks the socket family for HTTP_BIND. Go's "tcp" listener
// on 0.0.0.0 or an empty host is dual-stack and also accepts IPv6 from any
// global address, so everything except an explicit IPv6 literal listens on
// IPv4 only. "[::1]:8080" or "[::]:8080" opts into IPv6 (IPv6 only).
func ListenNetwork(bind string) string {
	host, _, err := net.SplitHostPort(bind)
	if err != nil {
		return "tcp4"
	}
	if a, err := netip.ParseAddr(host); err == nil && a.Is6() && !a.Is4In6() {
		return "tcp6"
	}
	return "tcp4"
}

// Listen opens the dashboard socket for HTTP_BIND (see ListenNetwork).
func Listen(bind string) (net.Listener, error) {
	return net.Listen(ListenNetwork(bind), bind)
}

func (s *Server) signedIn(r *http.Request) bool {
	if !s.auth {
		return true
	}
	c, err := r.Cookie(sessionCookie)
	return err == nil && s.sessions.valid(c.Value, s.opt.Now())
}

// page guards an HTML page: without a session it redirects to /login.
func (s *Server) page(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.signedIn(r) {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		h(w, r)
	}
}

// api guards a JSON endpoint: without a session it answers 401.
func (s *Server) api(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.signedIn(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		h(w, r)
	}
}

// healthz stays public and minimal for local probes: the health word only.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	st := s.opt.Status.Current()
	code := http.StatusOK
	if st.Health != "ok" {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]string{"status": st.Health})
}

type pageData struct {
	Auth    bool
	CSRF    string
	Error   string
	Version string
}

func (s *Server) render(w http.ResponseWriter, code int, name string, d pageData) {
	d.Auth, d.Version = s.auth, s.opt.Version
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if err := s.pages.ExecuteTemplate(w, name, d); err != nil {
		s.opt.Log.Error("dashboard template", "page", name, "err", err)
	}
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	d := pageData{}
	if s.auth {
		tok, err := s.csrfToken(w, r)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		d.CSRF = tok
	}
	s.render(w, http.StatusOK, "index.html", d)
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if s.signedIn(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderLogin(w, r, http.StatusOK, "")
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, code int, msg string) {
	tok, err := s.csrfToken(w, r)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.render(w, code, "login.html", pageData{CSRF: tok, Error: msg})
}

const maxFormBytes = 4 << 10

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	now := s.opt.Now()
	ip := clientIP(r)
	key := limiterKey(ip)
	if wait := s.limiter.blocked(key, now); wait > 0 {
		mins := int(math.Ceil(wait.Minutes()))
		w.Header().Set("Retry-After", fmt.Sprint(int(math.Ceil(wait.Seconds()))))
		s.renderLogin(w, r, http.StatusTooManyRequests,
			fmt.Sprintf("Terlalu banyak percobaan gagal. Coba lagi dalam %d menit.", mins))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, r, http.StatusBadRequest, "Formulir tidak terbaca. Muat ulang halaman lalu coba lagi.")
		return
	}
	if !s.csrfOK(r) {
		s.renderLogin(w, r, http.StatusForbidden, "Formulir kedaluwarsa. Muat ulang halaman lalu masuk lagi.")
		return
	}
	if !s.creds.match(r.PostFormValue("username"), r.PostFormValue("password")) {
		s.limiter.failure(key, now)
		s.opt.Log.Warn("dashboard login failed", "client", ip) // never the submitted values
		s.renderLogin(w, r, http.StatusUnauthorized, "Username atau password salah.")
		return
	}
	s.limiter.success(key)
	tok, err := s.sessions.create(now)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	setCookie(w, r, sessionCookie, tok, sessionTTL, http.SameSiteLaxMode)
	s.opt.Log.Info("dashboard login", "client", ip)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil || !s.csrfOK(r) {
		http.Error(w, "invalid form, reload the page", http.StatusForbidden)
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.sessions.revoke(c.Value)
	}
	setCookie(w, r, sessionCookie, "", -1, http.SameSiteLaxMode)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// limits are the alert thresholds, drawn as bands on the dashboard.
type limits struct {
	RxMinDBm  float64 `json:"rx_min_dbm"`
	RxMaxDBm  float64 `json:"rx_max_dbm"`
	SoCMaxC   float64 `json:"soc_max_c"`
	OpticMaxC float64 `json:"optic_max_c"`
}

type statusBody struct {
	status.State
	Limits limits `json:"limits"`
}

func (s *Server) apiStatus(w http.ResponseWriter, r *http.Request) {
	l := s.opt.Limits
	writeJSON(w, http.StatusOK, statusBody{
		State:  s.opt.Status.Current(),
		Limits: limits{RxMinDBm: l.RxMinDBm, RxMaxDBm: l.RxMaxDBm, SoCMaxC: l.SoCMaxC, OpticMaxC: l.OpticMaxC},
	})
}

type trafficBody struct {
	Month    store.Month   `json:"month"`   // current month, zero bytes if nothing counted yet
	Archive  []store.Month `json:"archive"` // earlier months, newest first
	TimeZone string        `json:"time_zone"`
}

const archiveMonths = 24

func (s *Server) apiTraffic(w http.ResponseWriter, r *http.Request) {
	ms, err := s.opt.Store.Months(r.Context(), archiveMonths+1)
	if err != nil {
		s.opt.Log.Error("dashboard traffic", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "database read failed"})
		return
	}
	now := s.opt.Now().In(s.opt.Store.Location())
	body := trafficBody{Month: store.Month{Month: now.Format("2006-01")}, Archive: []store.Month{}, TimeZone: zoneName(now)}
	for _, m := range ms {
		switch {
		case m.Month == body.Month.Month:
			body.Month = m
		case m.Month < body.Month.Month && len(body.Archive) < archiveMonths:
			body.Archive = append(body.Archive, m)
		}
	}
	writeJSON(w, http.StatusOK, body)
}

// zoneName reads "WIB (UTC+07:00)", or "UTC+07:00" when the zone has no
// letter abbreviation; time.Local alone would print "Local".
func zoneName(t time.Time) string {
	offset := "UTC" + t.Format("-07:00")
	abbr, _ := t.Zone()
	if abbr == "" || abbr[0] == '+' || abbr[0] == '-' {
		return offset
	}
	return abbr + " (" + offset + ")"
}

// History ranges: about 300 points each keeps the JSON and the SVG small.
var historyRanges = map[string]struct{ span, step time.Duration }{
	"24h": {24 * time.Hour, 5 * time.Minute},
	"7d":  {7 * 24 * time.Hour, 30 * time.Minute},
}

type historyBody struct {
	Range       string        `json:"range"`
	StepSeconds int64         `json:"step_seconds"`
	From        time.Time     `json:"from"`
	To          time.Time     `json:"to"`
	Points      []store.Point `json:"points"`
}

func (s *Server) apiHistory(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("range")
	if name == "" {
		name = "24h"
	}
	rg, ok := historyRanges[name]
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "range must be 24h or 7d"})
		return
	}
	to := s.opt.Now()
	from := to.Add(-rg.span)
	pts, err := s.opt.Store.History(r.Context(), from, to, rg.step)
	if err != nil {
		s.opt.Log.Error("dashboard history", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "database read failed"})
		return
	}
	if pts == nil {
		pts = []store.Point{}
	}
	writeJSON(w, http.StatusOK, historyBody{Range: name, StepSeconds: int64(rg.step / time.Second), From: from, To: to, Points: pts})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
