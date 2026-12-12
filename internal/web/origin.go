package web

import (
	"net/http"
	"net/url"
	"strings"
)

// originGuard rejects cross-origin browser requests that use an unsafe
// method. It replaces http.CrossOriginProtection, which refuses a
// same-origin form POST on plain HTTP to a LAN or Tailscale address:
// browsers send Fetch Metadata (Sec-Fetch-Site) only to trustworthy origins
// (HTTPS or loopback), and a privacy setting or extension can still make
// the form send "Origin: null". Neither header proves a cross-site request,
// so those requests go on to the handler, and every unsafe route (POST
// /login, POST /logout) checks the double-submit CSRF token. A cross-site
// page can neither read that token nor make the browser send the
// SameSite=Strict cookie that holds it.
type originGuard struct {
	trusted map[string]bool // exact Origin values, e.g. "https://rumahnet.example"
	log     *logLimiter
	next    http.Handler
}

func newOriginGuard(trusted []string, log *logLimiter, next http.Handler) *originGuard {
	g := &originGuard{trusted: make(map[string]bool, len(trusted)), log: log, next: next}
	for _, o := range trusted {
		g.trusted[o] = true
	}
	return g
}

func (g *originGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.allow(r) {
		g.next.ServeHTTP(w, r)
		return
	}
	site := r.Header.Get("Sec-Fetch-Site")
	if site == "" {
		site = "absent"
	}
	// Headers only: no cookie, form field or credential is logged.
	g.log.Warn("dashboard cross-origin request rejected",
		"method", r.Method, "path", clip(r.URL.Path), "client", clientIP(r),
		"sec_fetch_site", clip(site), "origin", clip(r.Header.Get("Origin")), "host", clip(r.Host))
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "Permintaan lintas situs ditolak. Buka dashboard langsung dari alamatnya, muat ulang halaman, lalu coba lagi.", http.StatusForbidden)
}

func (g *originGuard) allow(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true // safe methods never change state here
	}
	origin := r.Header.Get("Origin")
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "":
		// No Fetch Metadata: plain HTTP to a non-loopback host, an old
		// browser, or a non-browser client. Decide on Origin below.
	default: // cross-site, same-site, or an unknown value
		return g.trusted[origin]
	}
	if origin == "" || origin == "null" {
		return true // no claim either way; the CSRF token decides
	}
	return sameOrigin(origin, r) || g.trusted[origin]
}

// sameOrigin reports whether origin ("scheme://host[:port]") is this
// server as the request reached it: the Host header, and http unless the
// connection is TLS. A different port or scheme is a different origin; a
// TLS-terminating reverse proxy belongs in TRUSTED_ORIGINS.
func sameOrigin(origin string, r *http.Request) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return u.Scheme == scheme && strings.EqualFold(u.Host, r.Host)
}

// clip bounds attacker-controlled header values in the log.
func clip(s string) string {
	const limit = 200
	if len(s) > limit {
		return s[:limit] + "..."
	}
	return s
}
