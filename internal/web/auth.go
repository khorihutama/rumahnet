package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "rumahnet_session"
	csrfCookie    = "rumahnet_csrf"
	csrfField     = "csrf"

	sessionTTL  = 24 * time.Hour
	maxSessions = 32

	loginMaxFailures    = 5  // per client key (IPv4 address or IPv6 /64)
	loginGlobalFailures = 30 // all clients together
	loginWindow         = 5 * time.Minute
	maxLimiterKeys      = 4096
)

// newToken returns 32 random bytes, base64url without padding (43 chars).
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func validTokenShape(t string) bool {
	if len(t) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(t)
	return err == nil
}

// credentials compares a login attempt in constant time. Both sides are
// hashed first so the comparison does not leak the length of the secret,
// and both fields are always compared.
type credentials struct {
	user, pass [32]byte
}

func newCredentials(user, pass string) credentials {
	return credentials{user: sha256.Sum256([]byte(user)), pass: sha256.Sum256([]byte(pass))}
}

func (c credentials) match(user, pass string) bool {
	u := sha256.Sum256([]byte(user))
	p := sha256.Sum256([]byte(pass))
	return subtle.ConstantTimeCompare(u[:], c.user[:])&subtle.ConstantTimeCompare(p[:], c.pass[:]) == 1
}

// sessions keeps the SHA-256 of each session token in memory, so a map
// lookup never compares secrets directly. A restart signs everyone out.
type sessions struct {
	mu  sync.Mutex
	ttl time.Duration
	max int
	m   map[[32]byte]time.Time // token hash -> expiry
}

func newSessions() *sessions {
	return &sessions{ttl: sessionTTL, max: maxSessions, m: make(map[[32]byte]time.Time)}
}

func (s *sessions) create(now time.Time) (string, error) {
	tok, err := newToken()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(now)
	for len(s.m) >= s.max { // drop the session closest to expiry
		var oldest [32]byte
		var at time.Time
		for k, exp := range s.m {
			if at.IsZero() || exp.Before(at) {
				oldest, at = k, exp
			}
		}
		delete(s.m, oldest)
	}
	s.m[sha256.Sum256([]byte(tok))] = now.Add(s.ttl)
	return tok, nil
}

func (s *sessions) valid(tok string, now time.Time) bool {
	if !validTokenShape(tok) {
		return false
	}
	k := sha256.Sum256([]byte(tok))
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.m[k]
	if ok && !now.Before(exp) {
		delete(s.m, k)
		return false
	}
	return ok
}

func (s *sessions) revoke(tok string) {
	s.mu.Lock()
	delete(s.m, sha256.Sum256([]byte(tok)))
	s.mu.Unlock()
}

func (s *sessions) expire(now time.Time) {
	for k, exp := range s.m {
		if !now.Before(exp) {
			delete(s.m, k)
		}
	}
}

// limiter counts failed logins in fixed windows of loginWindow, starting at
// the first failure. A client key is blocked after loginMaxFailures; every
// client is blocked after loginGlobalFailures in total, so rotating through
// many addresses or subnets does not buy more guesses. The per-key map never
// holds more than maxKeys entries.
type limiter struct {
	mu        sync.Mutex
	max       int
	globalMax int
	maxKeys   int
	window    time.Duration
	global    failures
	m         map[string]*failures
}

type failures struct {
	start time.Time
	n     int
}

func (f *failures) expired(now time.Time, window time.Duration) bool {
	return !now.Before(f.start.Add(window))
}

// wait returns how long f blocks logins once it reaches limit, or 0.
func (f *failures) wait(limit int, now time.Time, window time.Duration) time.Duration {
	if f.n < limit || f.expired(now, window) {
		return 0
	}
	return f.start.Add(window).Sub(now)
}

func (f *failures) add(now time.Time, window time.Duration) {
	if f.n == 0 || f.expired(now, window) {
		f.start, f.n = now, 0
	}
	f.n++
}

func newLimiter() *limiter {
	return &limiter{
		max: loginMaxFailures, globalMax: loginGlobalFailures, maxKeys: maxLimiterKeys,
		window: loginWindow, m: make(map[string]*failures),
	}
}

// blocked returns how long the client key must wait, or 0.
func (l *limiter) blocked(key string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	wait := l.global.wait(l.globalMax, now, l.window)
	if f := l.m[key]; f != nil {
		if f.expired(now, l.window) {
			delete(l.m, key)
		} else {
			wait = max(wait, f.wait(l.max, now, l.window))
		}
	}
	return wait
}

func (l *limiter) failure(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.global.add(now, l.window)
	f := l.m[key]
	if f == nil {
		if len(l.m) >= l.maxKeys {
			l.prune(now)
		}
		if len(l.m) >= l.maxKeys {
			l.evictOldest()
		}
		f = &failures{}
		l.m[key] = f
	}
	f.add(now, l.window)
}

// success clears the client key. The global count stays: one good login
// must not reset the budget an attacker is spending from other addresses.
func (l *limiter) success(key string) {
	l.mu.Lock()
	delete(l.m, key)
	l.mu.Unlock()
}

func (l *limiter) prune(now time.Time) {
	for k, f := range l.m {
		if f.expired(now, l.window) {
			delete(l.m, k)
		}
	}
}

// evictOldest drops the entry whose window started first. The global limit
// still counts its failures, so eviction does not reopen guessing.
func (l *limiter) evictOldest() {
	var oldest string
	var at time.Time
	for k, f := range l.m {
		if at.IsZero() || f.start.Before(at) {
			oldest, at = k, f.start
		}
	}
	delete(l.m, oldest)
}

// clientIP is the TCP peer address. X-Forwarded-For is ignored: the
// dashboard is served directly, and the header is trivial to forge.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// limiterKey groups the addresses one client controls. An IPv6 host usually
// owns a whole /64 and can pick any address in it, so IPv6 counts per /64.
// IPv4, including IPv4-mapped IPv6, counts per address.
func limiterKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap()
	if a.Is4() {
		return a.String()
	}
	p, err := a.WithZone("").Prefix(64)
	if err != nil {
		return ip
	}
	return p.Masked().String()
}

func setCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge time.Duration, sameSite http.SameSite) {
	c := &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		SameSite: sameSite,
		Secure:   r.TLS != nil, // plain HTTP on the LAN cannot carry Secure cookies
	}
	switch {
	case maxAge > 0:
		c.MaxAge = int(maxAge / time.Second)
	case maxAge < 0:
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

// csrfSigner signs double-submit tokens with a random key that lives only
// in this process. A token is "<nonce>.<HMAC-SHA256(key, nonce)>", both
// base64url. Another service on the same host (cookies are not separated by
// port) can still set a csrf cookie, but cannot sign one, so a planted
// cookie and form value no longer pass. A restart makes old forms expire.
type csrfSigner struct {
	key []byte
}

const csrfTokenLen = 43 + 1 + 43

func newCSRFSigner() (*csrfSigner, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return &csrfSigner{key: key}, nil
}

func (s *csrfSigner) mac(nonce string) []byte {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte("rumahnet csrf v1\x00"))
	m.Write([]byte(nonce))
	return m.Sum(nil)
}

func (s *csrfSigner) issue() (string, error) {
	nonce, err := newToken()
	if err != nil {
		return "", err
	}
	return nonce + "." + base64.RawURLEncoding.EncodeToString(s.mac(nonce)), nil
}

// valid checks the shape and the signature; the comparison is constant time.
func (s *csrfSigner) valid(tok string) bool {
	nonce, sig, ok := strings.Cut(tok, ".")
	if !ok || len(tok) != csrfTokenLen || !validTokenShape(nonce) || !validTokenShape(sig) {
		return false
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	return err == nil && hmac.Equal(got, s.mac(nonce))
}

// csrfToken returns the double-submit token for this browser, setting the
// cookie when it is missing, malformed or not signed by this process.
func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request) (string, error) {
	if c, err := r.Cookie(csrfCookie); err == nil && s.csrf.valid(c.Value) {
		return c.Value, nil
	}
	tok, err := s.csrf.issue()
	if err != nil {
		return "", err
	}
	setCookie(w, r, csrfCookie, tok, 0, http.SameSiteStrictMode)
	return tok, nil
}

// csrfOK requires a cookie signed by this process and an identical form
// field, compared in constant time.
func (s *Server) csrfOK(r *http.Request) bool {
	c, err := r.Cookie(csrfCookie)
	if err != nil || !s.csrf.valid(c.Value) {
		return false
	}
	form := r.PostFormValue(csrfField)
	return len(form) == len(c.Value) && subtle.ConstantTimeCompare([]byte(form), []byte(c.Value)) == 1
}
