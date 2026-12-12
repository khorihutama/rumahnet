package web

import (
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// cgnat is 100.64.0.0/10, the shared address space Tailscale uses for its
// IPv4 addresses (and carriers use for CGNAT).
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// hostGuard answers 421 Misdirected Request when the Host header is not an
// address or name this dashboard is reached by. Against DNS rebinding: a
// page on an attacker's domain whose DNS later points at the LAN address
// would otherwise be same-origin with the dashboard for the browser.
// Direct access by a loopback, private (RFC 1918, IPv6 ULA) or CGNAT/
// Tailscale address always passes; names must be listed.
type hostGuard struct {
	names map[string]bool
	log   *logLimiter
	next  http.Handler
}

func newHostGuard(names []string, log *logLimiter, next http.Handler) *hostGuard {
	g := &hostGuard{names: make(map[string]bool, len(names)), log: log, next: next}
	for _, n := range names {
		g.names[n] = true
	}
	return g
}

func (g *hostGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if allowedHost(r.Host, g.names) {
		g.next.ServeHTTP(w, r)
		return
	}
	g.log.Warn("dashboard request for an unknown host rejected",
		"method", r.Method, "path", clip(r.URL.Path), "client", clientIP(r), "host", clip(r.Host))
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "Nama host tidak dikenal. Buka dashboard lewat alamat IP LAN atau Tailscale, "+
		"atau tambahkan nama host ini ke ALLOWED_HOSTS.", http.StatusMisdirectedRequest)
}

// allowedHost reports whether a Host header value (host or host:port)
// names this server.
func allowedHost(hostport string, names map[string]bool) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return false
	}
	if host == "localhost" || names[host] {
		return true
	}
	a, err := netip.ParseAddr(host)
	if err != nil || a.Zone() != "" {
		return false
	}
	a = a.Unmap()
	return a.IsLoopback() || a.IsPrivate() || cgnat.Contains(a)
}

// allowedHostNames merges ALLOWED_HOSTS with the host names of
// TRUSTED_ORIGINS, so a reverse proxy listed once works for both checks.
func allowedHostNames(trustedOrigins, allowed []string) []string {
	out := append([]string(nil), allowed...)
	for _, o := range trustedOrigins {
		if u, err := url.Parse(o); err == nil && u.Hostname() != "" {
			out = append(out, strings.ToLower(u.Hostname()))
		}
	}
	return out
}

// rejectLogBurst caps rejection log lines per minute, so a device on the
// LAN cannot flood the journal with refused requests.
const rejectLogBurst = 20

// logLimiter writes at most burst warnings per period and then one line
// saying how many were dropped.
type logLimiter struct {
	log    *slog.Logger
	burst  int
	period time.Duration
	now    func() time.Time

	mu      sync.Mutex
	start   time.Time
	n       int
	dropped int
}

func newLogLimiter(log *slog.Logger, burst int, period time.Duration) *logLimiter {
	return &logLimiter{log: log, burst: burst, period: period, now: time.Now}
}

func (l *logLimiter) Warn(msg string, args ...any) {
	l.mu.Lock()
	now := l.now()
	if now.Sub(l.start) >= l.period {
		if l.dropped > 0 {
			l.log.Warn("dashboard rejection log lines dropped", "count", l.dropped, "period", l.period.String())
		}
		l.start, l.n, l.dropped = now, 0, 0
	}
	l.n++
	ok := l.n <= l.burst
	if !ok {
		l.dropped++
	}
	l.mu.Unlock()
	if ok {
		l.log.Warn(msg, args...)
	}
}
