// Package config loads settings from environment variables and a .env file.
// Environment variables win over the file. Secrets are never logged.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/khorihutama/rumahnet/internal/alert"
	"github.com/khorihutama/rumahnet/internal/ont"
	"github.com/khorihutama/rumahnet/internal/telegram"
)

// Config is the validated runtime configuration.
type Config struct {
	ONTAddr     string // host:port
	ONTUsername string
	ONTPassword string
	DialTimeout time.Duration
	IOTimeout   time.Duration

	PollInterval time.Duration
	PollTimeout  time.Duration

	TelegramToken   string
	TelegramChatID  string
	TelegramBaseURL string
	// TelegramBot answers read-only commands from TELEGRAM_CHAT_ID through
	// getUpdates long polling (no webhook, no inbound port).
	TelegramBot bool

	HTTPBind string // empty disables the dashboard and status endpoints

	// DashboardUser and DashboardPassword enable the login page. They are
	// required when HTTPBind is not a loopback address.
	DashboardUser     string
	DashboardPassword string
	// TrustedOrigins are extra Origin values allowed to POST to the
	// dashboard, canonical "scheme://host[:port]" (for a reverse proxy).
	TrustedOrigins []string
	// AllowedHosts are host names (lower case, no port) accepted in the Host
	// header besides IP addresses on loopback, private and CGNAT ranges.
	AllowedHosts []string

	DBPath          string        // SQLite database file
	SampleRetention time.Duration // raw samples older than this are pruned

	Alert alert.Config
}

// DashboardLogin reports whether the dashboard requires a login.
func (c Config) DashboardLogin() bool { return c.DashboardUser != "" }

// TelegramEnabled reports whether both the bot token and chat id are set.
func (c Config) TelegramEnabled() bool { return c.TelegramToken != "" && c.TelegramChatID != "" }

// TelegramBotEnabled reports whether the interactive bot runs.
func (c Config) TelegramBotEnabled() bool { return c.TelegramEnabled() && c.TelegramBot }

// RequireONT checks that ONT credentials are present.
func (c Config) RequireONT() error {
	if c.ONTUsername == "" || c.ONTPassword == "" {
		return errors.New("ONT_USERNAME and ONT_PASSWORD must be set (in .env or the environment)")
	}
	return nil
}

// Summary describes the configuration without secrets, for the startup log.
func (c Config) Summary() string {
	bind := c.HTTPBind
	if bind == "" {
		bind = "off"
	}
	list := func(v []string) string {
		if len(v) == 0 {
			return "none"
		}
		return strings.Join(v, ",")
	}
	return fmt.Sprintf("ont=%s poll=%s timeout=%s telegram=%t bot=%t http=%s login=%t trusted_origins=%s allowed_hosts=%s db=%s retention=%s rx=[%.2f,%.2f]dBm soc<%.0fC optic<%.0fC cooldown=%s remind=%s fail_after=%d",
		c.ONTAddr, c.PollInterval, c.PollTimeout, c.TelegramEnabled(), c.TelegramBotEnabled(), bind, c.DashboardLogin(), list(c.TrustedOrigins), list(c.AllowedHosts), c.DBPath, c.SampleRetention,
		c.Alert.RxMinDBm, c.Alert.RxMaxDBm, c.Alert.SoCMaxC, c.Alert.OpticMaxC,
		c.Alert.Cooldown, c.Alert.Remind, c.Alert.FailAfter)
}

// Ports already used on the HG680P; the dashboard must not take them.
var reservedPorts = map[int]string{
	80:   "Nginx Proxy Manager",
	443:  "Nginx Proxy Manager",
	3000: "an existing container",
	3001: "an existing container",
	3002: "an existing container",
}

// Lookup reads one environment variable (os.LookupEnv in production).
type Lookup func(key string) (string, bool)

// Load reads envPath (a missing file is fine), applies the environment on
// top and validates. On Linux a .env file that group or others can access is
// refused.
func Load(envPath string, lookup Lookup) (Config, error) {
	file, err := readEnvFile(envPath)
	if err != nil {
		return Config{}, err
	}
	l := &loader{get: func(k string) string {
		if v, ok := lookup(k); ok && v != "" {
			return v
		}
		return file[k]
	}}

	def := alert.DefaultConfig()
	c := Config{
		ONTUsername:       l.secret("ONT_USERNAME"),
		ONTPassword:       l.secret("ONT_PASSWORD"),
		DialTimeout:       l.duration("ONT_DIAL_TIMEOUT", 5*time.Second),
		IOTimeout:         l.duration("ONT_IO_TIMEOUT", 10*time.Second),
		PollInterval:      l.duration("POLL_INTERVAL", 60*time.Second),
		PollTimeout:       l.duration("POLL_TIMEOUT", 45*time.Second),
		TelegramToken:     l.secret("TELEGRAM_BOT_TOKEN"),
		TelegramChatID:    l.str("TELEGRAM_CHAT_ID", ""),
		TelegramBaseURL:   l.str("TELEGRAM_API_BASE", telegram.DefaultBaseURL),
		DashboardUser:     l.secret("DASHBOARD_USER"),
		DashboardPassword: l.secret("DASHBOARD_PASSWORD"),
		DBPath:            l.str("DB_PATH", DefaultDBPath),
		Alert: alert.Config{
			RxMinDBm:  l.float("RX_POWER_MIN_DBM", def.RxMinDBm),
			RxMaxDBm:  l.float("RX_POWER_MAX_DBM", def.RxMaxDBm),
			SoCMaxC:   l.float("TEMP_SOC_MAX_C", def.SoCMaxC),
			OpticMaxC: l.float("TEMP_OPTIC_MAX_C", def.OpticMaxC),
			Cooldown:  l.duration("ALERT_COOLDOWN", def.Cooldown),
			Remind:    l.duration("ALERT_REMIND_INTERVAL", def.Remind),
			FailAfter: l.integer("ALERT_FAIL_AFTER", def.FailAfter),
		},
	}

	host := l.str("ONT_HOST", "192.168.100.1")
	port := l.integer("ONT_PORT", 23)
	if port < 1 || port > 65535 {
		l.fail("ONT_PORT: must be 1-65535")
	}
	c.ONTAddr = net.JoinHostPort(host, strconv.Itoa(port))

	bind, loopback, err := checkBind(l.str("HTTP_BIND", "127.0.0.1:8080"))
	if err != nil {
		l.errs = append(l.errs, err)
	}
	c.HTTPBind = bind

	origins, err := parseOrigins(l.str("TRUSTED_ORIGINS", ""))
	if err != nil {
		l.errs = append(l.errs, err)
	}
	c.TrustedOrigins = origins

	hosts, err := parseHosts(l.str("ALLOWED_HOSTS", ""))
	if err != nil {
		l.errs = append(l.errs, err)
	}
	c.AllowedHosts = hosts

	bot, explicit, err := parseSwitch(l.str("TELEGRAM_BOT_ENABLED", ""), true)
	if err != nil {
		l.fail("TELEGRAM_BOT_ENABLED: " + err.Error())
	}
	if bot && c.TelegramChatID != "" && !numericChatID(c.TelegramChatID) {
		if explicit {
			l.fail("TELEGRAM_BOT_ENABLED: the bot needs a numeric TELEGRAM_CHAT_ID (not @channel)")
		}
		bot = false
	}
	c.TelegramBot = bot

	if (c.DashboardUser == "") != (c.DashboardPassword == "") {
		l.fail("DASHBOARD_USER and DASHBOARD_PASSWORD must be set together")
	}
	if bind != "" && !loopback && !c.DashboardLogin() {
		l.fail("HTTP_BIND is reachable from the network: set DASHBOARD_USER and DASHBOARD_PASSWORD, or bind to 127.0.0.1")
	}
	if err := checkDashboardUser(c.DashboardUser); err != nil {
		l.errs = append(l.errs, err)
	}
	if err := checkDashboardPassword(c.DashboardPassword); err != nil {
		l.errs = append(l.errs, err)
	}

	days := l.integer("SAMPLE_RETENTION_DAYS", 30)
	if days < 1 || days > 3650 {
		l.fail("SAMPLE_RETENTION_DAYS: must be 1-3650")
	}
	c.SampleRetention = time.Duration(days) * 24 * time.Hour
	if strings.ContainsAny(c.DBPath, "?#") {
		l.fail("DB_PATH: must not contain '?' or '#'")
	}

	switch {
	case c.DialTimeout <= 0 || c.IOTimeout <= 0:
		l.fail("ONT_DIAL_TIMEOUT and ONT_IO_TIMEOUT must be positive")
	case c.PollInterval < 10*time.Second:
		l.fail("POLL_INTERVAL: must be at least 10s (the ONT allows one Telnet session)")
	case c.PollTimeout <= 0 || c.PollTimeout >= c.PollInterval:
		l.fail("POLL_TIMEOUT: must be positive and shorter than POLL_INTERVAL")
	}
	if c.Alert.RxMinDBm >= c.Alert.RxMaxDBm {
		l.fail("RX_POWER_MIN_DBM must be lower than RX_POWER_MAX_DBM")
	}
	if c.Alert.SoCMaxC <= 0 || c.Alert.OpticMaxC <= 0 {
		l.fail("TEMP_SOC_MAX_C and TEMP_OPTIC_MAX_C must be positive")
	}
	if c.Alert.Cooldown < 0 || c.Alert.Remind < 0 {
		l.fail("ALERT_COOLDOWN and ALERT_REMIND_INTERVAL must not be negative")
	}
	if c.Alert.FailAfter < 1 {
		l.fail("ALERT_FAIL_AFTER: must be at least 1")
	}
	if (c.TelegramToken == "") != (c.TelegramChatID == "") {
		l.fail("TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID must be set together")
	}
	// Messages name the variable only, never its value.
	if c.TelegramToken != "" && !telegram.ValidToken(c.TelegramToken) {
		l.fail("TELEGRAM_BOT_TOKEN: invalid format (expected <digits>:<letters, digits, _ or ->, no spaces or newlines)")
	}
	if ont.ValidateCredential(c.ONTUsername) != nil {
		l.fail("ONT_USERNAME: contains a control character (CR, LF, NUL, ...), DEL or byte 0xFF")
	}
	if ont.ValidateCredential(c.ONTPassword) != nil {
		l.fail("ONT_PASSWORD: contains a control character (CR, LF, NUL, ...), DEL or byte 0xFF")
	}
	if err := checkTelegramBase(c.TelegramBaseURL); err != nil {
		l.errs = append(l.errs, err)
	}
	return c, errors.Join(l.errs...)
}

// DefaultDBPath is relative to the working directory (the systemd unit sets
// it to the install folder).
const DefaultDBPath = "data/rumahnet.db"

// Dashboard credential limits. Errors never include the value.
const (
	minDashboardPassword = 8
	maxDashboardField    = 128
)

func checkDashboardUser(v string) error {
	switch {
	case v == "":
		return nil
	case len(v) > maxDashboardField:
		return fmt.Errorf("DASHBOARD_USER: longer than %d bytes", maxDashboardField)
	case !printable(v):
		return errors.New("DASHBOARD_USER: contains a control character or invalid UTF-8")
	}
	return nil
}

func checkDashboardPassword(v string) error {
	switch {
	case v == "":
		return nil
	case utf8.RuneCountInString(v) < minDashboardPassword:
		return fmt.Errorf("DASHBOARD_PASSWORD: must be at least %d characters", minDashboardPassword)
	case len(v) > maxDashboardField:
		return fmt.Errorf("DASHBOARD_PASSWORD: longer than %d bytes", maxDashboardField)
	case !printable(v):
		return errors.New("DASHBOARD_PASSWORD: contains a control character or invalid UTF-8")
	}
	return nil
}

func printable(v string) bool {
	if !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

type loader struct {
	get  func(string) string
	errs []error
}

func (l *loader) fail(msg string) { l.errs = append(l.errs, errors.New(msg)) }

// secret returns the raw value: credentials are not trimmed or echoed.
func (l *loader) secret(key string) string { return l.get(key) }

func (l *loader) str(key, def string) string {
	if v := strings.TrimSpace(l.get(key)); v != "" {
		return v
	}
	return def
}

func (l *loader) duration(key string, def time.Duration) time.Duration {
	v := l.str(key, "")
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		l.fail(fmt.Sprintf("%s: invalid duration %q (use e.g. 60s, 5m)", key, v))
		return def
	}
	return d
}

func (l *loader) float(key string, def float64) float64 {
	v := l.str(key, "")
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		l.fail(fmt.Sprintf("%s: invalid number %q", key, v))
		return def
	}
	return f
}

func (l *loader) integer(key string, def int) int {
	v := l.str(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		l.fail(fmt.Sprintf("%s: invalid integer %q", key, v))
		return def
	}
	return n
}

// checkBind validates HTTP_BIND and reports whether it is loopback-only.
// "" or "off" disables the HTTP server.
func checkBind(bind string) (string, bool, error) {
	if bind == "" || strings.EqualFold(bind, "off") {
		return "", false, nil
	}
	host, portStr, err := net.SplitHostPort(bind)
	if err != nil {
		return "", false, fmt.Errorf("HTTP_BIND: %q is not host:port", bind)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", false, fmt.Errorf("HTTP_BIND: invalid port %q", portStr)
	}
	if who, ok := reservedPorts[port]; ok {
		return "", false, fmt.Errorf("HTTP_BIND: port %d is used by %s on the HG680P; pick another (default 8080)", port, who)
	}
	if strings.EqualFold(host, "localhost") {
		return bind, true, nil
	}
	ip, err := netip.ParseAddr(host)
	return bind, err == nil && ip.IsLoopback(), nil
}

// parseOrigins reads TRUSTED_ORIGINS: comma-separated "scheme://host[:port]"
// with scheme http or https. Each entry is returned the way a browser writes
// the Origin header (lower case, default port dropped), because the
// dashboard compares Origin values exactly. A trailing "/" is accepted.
func parseOrigins(raw string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for i, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		o, err := canonicalOrigin(part)
		if err != nil {
			return nil, fmt.Errorf("TRUSTED_ORIGINS: entry %d %w", i+1, err)
		}
		if !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	return out, nil
}

func canonicalOrigin(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil {
		return "", errors.New("is not a URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("must start with http:// or https://")
	}
	if u.User != nil || u.Opaque != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("must be scheme://host[:port] with no user, path, query or fragment")
	}
	if !isASCII(u.Hostname()) {
		return "", errNonASCIIHost
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.ContainsAny(host, "*%") {
		return "", errors.New("needs an exact host name or address")
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("has an invalid port")
		}
		if !(scheme == "http" && n == 80) && !(scheme == "https" && n == 443) {
			host += ":" + strconv.Itoa(n)
		}
	}
	return scheme + "://" + host, nil
}

// checkTelegramBase allows https, or http only on loopback (for local tests).
func checkTelegramBase(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("TELEGRAM_API_BASE: invalid URL %q", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		h := u.Hostname()
		if ip, err := netip.ParseAddr(h); h == "localhost" || (err == nil && ip.IsLoopback()) {
			return nil
		}
	}
	return errors.New("TELEGRAM_API_BASE: must use https")
}

// checkPerms is false on Windows, where Unix permission bits are not meaningful.
var checkPerms = runtime.GOOS != "windows"

func readEnvFile(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if checkPerms {
		if err := envPermError(path, info.Mode()); err != nil {
			return nil, err
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	vals, err := parseDotEnv(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return vals, nil
}

// envPermError refuses a secrets file that group or others can access.
// 0600 and 0400 pass; anything with a group or other bit set fails.
func envPermError(path string, mode fs.FileMode) error {
	if perm := mode.Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s has permissions %04o and holds secrets; refusing to load it until you run: chmod 600 %s", path, perm, path)
	}
	return nil
}

var envKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// parseDotEnv reads KEY=VALUE lines. Comments must be on their own line, so
// "#" inside a value (common in passwords) is kept. Matching single or
// double quotes around a value are removed; nothing else is unescaped.
// Errors name the line number only, never its content.
func parseDotEnv(data []byte) (map[string]string, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	vals := make(map[string]string)
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || !envKey.MatchString(key) {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", i+1)
		}
		val = strings.TrimSpace(val)
		if n := len(val); n >= 2 && (val[0] == '"' || val[0] == '\'') && val[n-1] == val[0] {
			val = val[1 : n-1]
		}
		vals[key] = val
	}
	return vals, nil
}

// errNonASCIIHost: browsers send internationalized names in their punycode
// (xn--) form, so a Unicode entry could never match.
var errNonASCIIHost = errors.New("has a non-ASCII host; write it in its punycode form (xn--...) as browsers send it")

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// parseHosts reads ALLOWED_HOSTS: comma-separated host names or IP
// addresses, without scheme or port, matched exactly (no wildcards).
// Entries are lower-cased; a trailing dot is dropped.
func parseHosts(raw string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for i, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		h, err := canonicalHost(part)
		if err != nil {
			return nil, fmt.Errorf("ALLOWED_HOSTS: entry %d %w", i+1, err)
		}
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out, nil
}

func canonicalHost(s string) (string, error) {
	if !isASCII(s) {
		return "", errNonASCIIHost
	}
	s = strings.TrimSuffix(strings.ToLower(s), ".")
	if a, err := netip.ParseAddr(strings.Trim(s, "[]")); err == nil {
		if a.Zone() != "" {
			return "", errors.New("must not carry an IPv6 zone")
		}
		return a.String(), nil
	}
	if len(s) == 0 || len(s) > 253 {
		return "", errors.New("must be a host name or IP address without scheme or port")
	}
	for _, label := range strings.Split(s, ".") {
		if !hostLabel.MatchString(label) {
			return "", errors.New("must be a host name or IP address without scheme, port or wildcard")
		}
	}
	return s, nil
}

// parseSwitch reads an on/off setting. explicit is false when it was unset.
func parseSwitch(raw string, def bool) (on, explicit bool, err error) {
	switch strings.ToLower(raw) {
	case "":
		return def, false, nil
	case "1", "true", "yes", "on":
		return true, true, nil
	case "0", "false", "no", "off":
		return false, true, nil
	}
	return def, true, errors.New("use true or false")
}

// numericChatID reports whether id is a numeric chat id (groups are
// negative). The bot compares incoming chat ids with it.
func numericChatID(id string) bool {
	_, err := strconv.ParseInt(id, 10, 64)
	return err == nil
}
