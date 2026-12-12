package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) Lookup {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func writeEnv(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaults(t *testing.T) {
	c, err := Load("", env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.DBPath != "data/rumahnet.db" || c.SampleRetention != 30*24*time.Hour || c.DashboardLogin() {
		t.Fatalf("storage/dashboard defaults: %+v", c)
	}
	if c.ONTAddr != "192.168.100.1:23" || c.PollInterval != 60*time.Second || c.HTTPBind != "127.0.0.1:8080" {
		t.Fatalf("defaults: %+v", c)
	}
	if c.Alert.RxMinDBm != -25 || c.Alert.RxMaxDBm != -8 || c.Alert.SoCMaxC != 82 || c.Alert.OpticMaxC != 60 {
		t.Fatalf("thresholds: %+v", c.Alert)
	}
	if c.TelegramEnabled() {
		t.Fatal("telegram should be off")
	}
	if c.RequireONT() == nil {
		t.Fatal("RequireONT should fail without credentials")
	}
}

func TestEnvFileAndEnvironmentPrecedence(t *testing.T) {
	p := writeEnv(t, "\xef\xbb\xbf# comment\n"+
		"ONT_USERNAME=file-user\r\n"+
		"ONT_PASSWORD=\"p@ss #word \"\n"+
		"export POLL_INTERVAL=2m\n"+
		"HTTP_BIND='127.0.0.1:8088'\n"+
		"RX_POWER_MIN_DBM=-24.5\n"+
		"TELEGRAM_BOT_TOKEN=123456:file-token\n"+
		"TELEGRAM_CHAT_ID=42\n")
	c, err := Load(p, env(map[string]string{"ONT_USERNAME": "env-user", "POLL_INTERVAL": ""}))
	if err != nil {
		t.Fatal(err)
	}
	if c.ONTUsername != "env-user" {
		t.Fatalf("environment should win: %q", c.ONTUsername)
	}
	if c.ONTPassword != "p@ss #word " {
		t.Fatalf("password = %q (quotes and # must be preserved)", c.ONTPassword)
	}
	if c.PollInterval != 2*time.Minute || c.HTTPBind != "127.0.0.1:8088" || c.Alert.RxMinDBm != -24.5 {
		t.Fatalf("file values: %+v", c)
	}
	if !c.TelegramEnabled() || c.RequireONT() != nil {
		t.Fatal("telegram and ONT should be configured")
	}
}

func TestMissingEnvFileIsFine(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.env"), env(nil)); err != nil {
		t.Fatal(err)
	}
}

func TestMalformedLineDoesNotEchoContent(t *testing.T) {
	p := writeEnv(t, "ONT_HOST=1.2.3.4\nthis is secret-ish garbage\n")
	_, err := Load(p, env(nil))
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "garbage") {
		t.Fatal("line content leaked into error")
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]map[string]string{
		"reserved port 80":   {"HTTP_BIND": "127.0.0.1:80"},
		"reserved port 443":  {"HTTP_BIND": "0.0.0.0:443"},
		"reserved port 3000": {"HTTP_BIND": "127.0.0.1:3000"},
		"reserved port 3001": {"HTTP_BIND": "127.0.0.1:3001"},
		"reserved port 3002": {"HTTP_BIND": "127.0.0.1:3002"},
		"bad bind":           {"HTTP_BIND": "8080"},
		"short interval":     {"POLL_INTERVAL": "5s"},
		"timeout >= poll":    {"POLL_INTERVAL": "30s", "POLL_TIMEOUT": "30s"},
		"bad duration":       {"POLL_INTERVAL": "sixty"},
		"rx inverted":        {"RX_POWER_MIN_DBM": "-5", "RX_POWER_MAX_DBM": "-8"},
		"bad float":          {"TEMP_SOC_MAX_C": "hot"},
		"bad port":           {"ONT_PORT": "70000"},
		"fail after zero":    {"ALERT_FAIL_AFTER": "0"},
		"token without chat": {"TELEGRAM_BOT_TOKEN": "x"},
		"plain http api":     {"TELEGRAM_API_BASE": "http://api.telegram.org"},
	}
	for name, vars := range cases {
		if _, err := Load("", env(vars)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestBindOffAndLoopback(t *testing.T) {
	c, err := Load("", env(map[string]string{"HTTP_BIND": "off"}))
	if err != nil || c.HTTPBind != "" {
		t.Fatalf("off: %q, %v", c.HTTPBind, err)
	}
	for _, bind := range []string{"127.0.0.1:8080", "[::1]:8080", "localhost:8090", "LOCALHOST:8090"} {
		if _, err := Load("", env(map[string]string{"HTTP_BIND": bind})); err != nil {
			t.Errorf("%s without login should be allowed on loopback: %v", bind, err)
		}
	}
	if _, err := Load("", env(map[string]string{"TELEGRAM_API_BASE": "http://127.0.0.1:9999"})); err != nil {
		t.Fatalf("loopback http should be allowed for tests: %v", err)
	}
}

func TestNetworkBindRequiresDashboardLogin(t *testing.T) {
	for _, bind := range []string{"0.0.0.0:8080", "[::]:8080", ":8080", "192.0.2.199:8080", "100.101.102.103:8080"} {
		_, err := Load("", env(map[string]string{"HTTP_BIND": bind}))
		if err == nil || !strings.Contains(err.Error(), "DASHBOARD_USER") {
			t.Errorf("%s without credentials must be refused: %v", bind, err)
		}
	}
	c, err := Load("", env(map[string]string{"HTTP_BIND": "0.0.0.0:8080", "DASHBOARD_USER": "admin", "DASHBOARD_PASSWORD": "correct horse"}))
	if err != nil || !c.DashboardLogin() || c.DashboardPassword != "correct horse" {
		t.Fatalf("with credentials: %+v %v", c, err)
	}
	// Credentials on loopback switch the login on as well.
	c, err = Load("", env(map[string]string{"DASHBOARD_USER": "admin", "DASHBOARD_PASSWORD": "12345678"}))
	if err != nil || !c.DashboardLogin() {
		t.Fatalf("loopback with credentials: %v", err)
	}
}

func TestDashboardCredentialRules(t *testing.T) {
	const secret = "s3cret-value"
	for name, vars := range map[string]map[string]string{
		"user only":          {"DASHBOARD_USER": "admin"},
		"password only":      {"DASHBOARD_PASSWORD": secret},
		"short password":     {"DASHBOARD_USER": "admin", "DASHBOARD_PASSWORD": "1234567"},
		"newline in pass":    {"DASHBOARD_USER": "admin", "DASHBOARD_PASSWORD": secret + "\n"},
		"tab in user":        {"DASHBOARD_USER": "ad\tmin", "DASHBOARD_PASSWORD": secret},
		"invalid utf-8":      {"DASHBOARD_USER": "admin", "DASHBOARD_PASSWORD": secret + "\xff"},
		"overlong password":  {"DASHBOARD_USER": "admin", "DASHBOARD_PASSWORD": strings.Repeat("x", 129)},
		"retention zero":     {"SAMPLE_RETENTION_DAYS": "0"},
		"retention too long": {"SAMPLE_RETENTION_DAYS": "4000"},
		"db path with query": {"DB_PATH": "data/r.db?mode=memory"},
	} {
		_, err := Load("", env(vars))
		if err == nil {
			t.Errorf("%s: want error", name)
			continue
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "ad\tmin") {
			t.Errorf("%s: value leaked: %v", name, err)
		}
	}
	c, err := Load("", env(map[string]string{"DB_PATH": "/home/armbian/rumahnet/data/rumahnet.db", "SAMPLE_RETENTION_DAYS": "7"}))
	if err != nil || c.DBPath != "/home/armbian/rumahnet/data/rumahnet.db" || c.SampleRetention != 7*24*time.Hour {
		t.Fatalf("storage settings: %+v %v", c, err)
	}
}

func TestEnvPermError(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o400, 0o700} {
		if err := envPermError(".env", mode); err != nil {
			t.Fatalf("mode %04o should load: %v", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o660, 0o666, 0o610, 0o601} {
		if err := envPermError(".env", mode); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Fatalf("mode %04o: err = %v, want refusal", mode, err)
		}
	}
}

// TestLoadRefusesLooseEnvFile exercises the real file check. Unix permission
// bits only mean something off Windows, so it runs on Linux (WSL, HG680P).
func TestLoadRefusesLooseEnvFile(t *testing.T) {
	if !checkPerms {
		t.Skip("permission bits are not enforced on Windows")
	}
	p := writeEnv(t, "ONT_USERNAME=u\nONT_PASSWORD=secret-value\n")
	for mode, wantOK := range map[os.FileMode]bool{0o600: true, 0o400: true, 0o640: false, 0o644: false, 0o604: false} {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p, env(nil))
		switch {
		case wantOK && (err != nil || c.ONTPassword != "secret-value"):
			t.Fatalf("mode %04o: err = %v", mode, err)
		case !wantOK && err == nil:
			t.Fatalf("mode %04o: loaded a file readable by group/others", mode)
		case !wantOK && strings.Contains(err.Error(), "secret-value"):
			t.Fatal("secret leaked into error")
		}
	}
}

func TestCredentialControlCharactersRefused(t *testing.T) {
	for _, tc := range []map[string]string{
		{"ONT_USERNAME": "admin\r\nreboot"},
		{"ONT_PASSWORD": "pass\nsave-secret"},
		{"ONT_PASSWORD": "pa\x00ss-secret"},
		{"ONT_PASSWORD": "pa\xffss-secret"},
		{"ONT_PASSWORD": "tab\tsecret"},
	} {
		_, err := Load("", env(tc))
		if err == nil {
			t.Fatalf("%q: want error", tc)
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "reboot") {
			t.Fatalf("value leaked into error: %v", err)
		}
	}
	// .env values are split on LF; a CR inside a quoted value must still be refused.
	p := writeEnv(t, "ONT_USERNAME=admin\nONT_PASSWORD=\"pass\rsave\"\n")
	if _, err := Load(p, env(nil)); err == nil || !strings.Contains(err.Error(), "ONT_PASSWORD") {
		t.Fatalf("CR in .env value: err = %v", err)
	}
	if c, err := Load("", env(map[string]string{"ONT_USERNAME": "admin", "ONT_PASSWORD": "p@ss #word!"})); err != nil || c.ONTPassword != "p@ss #word!" {
		t.Fatalf("printable password refused: %v", err)
	}
}

func TestTelegramTokenFormat(t *testing.T) {
	for _, bad := range []string{
		"123456:abc def-secret",
		"123456:abc\ndef-secret",
		" 123456:abcdef",
		"123456:abcdef ",
		"abcdef-secret",
		"123456:",
		":abcdef",
		"123456:abc/def",
		"123456:abc%20def",
	} {
		_, err := Load("", env(map[string]string{"TELEGRAM_BOT_TOKEN": bad, "TELEGRAM_CHAT_ID": "1"}))
		if err == nil || !strings.Contains(err.Error(), "TELEGRAM_BOT_TOKEN: invalid format") {
			t.Fatalf("%q: err = %v", bad, err)
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "abc") {
			t.Fatalf("token leaked into error: %v", err)
		}
	}
	if _, err := Load("", env(map[string]string{"TELEGRAM_BOT_TOKEN": "123456789:AAH-x_Y9", "TELEGRAM_CHAT_ID": "-100123"})); err != nil {
		t.Fatalf("valid token refused: %v", err)
	}
}

func TestSummaryHasNoSecrets(t *testing.T) {
	c, err := Load("", env(map[string]string{
		"ONT_USERNAME": "user-secret", "ONT_PASSWORD": "pass-secret",
		"TELEGRAM_BOT_TOKEN": "987654:token-secret", "TELEGRAM_CHAT_ID": "chat-secret",
	}))
	if err != nil {
		t.Fatal(err)
	}
	s := c.Summary()
	for _, secret := range []string{"user-secret", "pass-secret", "token-secret", "chat-secret"} {
		if strings.Contains(s, secret) {
			t.Fatalf("summary leaks %q: %s", secret, s)
		}
	}
	if !strings.Contains(s, "telegram=true") {
		t.Fatalf("summary = %s", s)
	}
}

func TestTrustedOrigins(t *testing.T) {
	c, err := Load("", env(nil))
	if err != nil || c.TrustedOrigins != nil || !strings.Contains(c.Summary(), "trusted_origins=none") {
		t.Fatalf("default: %v %v %s", c.TrustedOrigins, err, c.Summary())
	}

	c, err = Load(writeEnv(t, "TRUSTED_ORIGINS=HTTPS://RumahNet.Example:443/ , http://192.0.2.199:8080,,https://rumahnet.example,http://[FD00::1]:80,http://box.lan:9000\n"), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://rumahnet.example", "http://192.0.2.199:8080", "http://[fd00::1]", "http://box.lan:9000"}
	if strings.Join(c.TrustedOrigins, " ") != strings.Join(want, " ") {
		t.Fatalf("canonical origins = %q, want %q", c.TrustedOrigins, want)
	}
	if !strings.Contains(c.Summary(), "trusted_origins="+strings.Join(want, ",")) {
		t.Fatalf("summary: %s", c.Summary())
	}

	for _, bad := range []string{
		"rumahnet.example", "ftp://rumahnet.example", "https://", "https://rumahnet.example/app",
		"https://rumahnet.example?x=1", "https://rumahnet.example#x", "https://user@rumahnet.example",
		"https://*.example", "https://rumahnet.example:0", "https://rumahnet.example:70000",
		"https://rumahnet.example:port", "null", "https://ok.example, mailto:x@y",
	} {
		_, err := Load("", env(map[string]string{"TRUSTED_ORIGINS": bad}))
		if err == nil || !strings.Contains(err.Error(), "TRUSTED_ORIGINS: entry") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

func TestTrustedOriginsRejectNonASCIIHost(t *testing.T) {
	for _, bad := range []string{"https://bücher.example", "https://b%C3%BCcher.example", "http://dashbоard.example"} { // the last one has a Cyrillic o
		_, err := Load("", env(map[string]string{"TRUSTED_ORIGINS": bad}))
		if err == nil || !strings.Contains(err.Error(), "non-ASCII host") || !strings.Contains(err.Error(), "xn--") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
	c, err := Load("", env(map[string]string{"TRUSTED_ORIGINS": "https://xn--bcher-kva.example"}))
	if err != nil || len(c.TrustedOrigins) != 1 || c.TrustedOrigins[0] != "https://xn--bcher-kva.example" {
		t.Fatalf("punycode: %v %v", c.TrustedOrigins, err)
	}
}

func TestAllowedHosts(t *testing.T) {
	c, err := Load("", env(map[string]string{"ALLOWED_HOSTS": " RumahNet.LAN. , box.tail-net.ts.net,192.0.2.10, [2001:DB8::1],rumahnet.lan"}))
	if err != nil {
		t.Fatal(err)
	}
	want := "rumahnet.lan box.tail-net.ts.net 192.0.2.10 2001:db8::1"
	if strings.Join(c.AllowedHosts, " ") != want || !strings.Contains(c.Summary(), "allowed_hosts=rumahnet.lan,") {
		t.Fatalf("hosts = %q, summary %s", c.AllowedHosts, c.Summary())
	}
	for _, bad := range []string{"http://rumahnet.lan", "rumahnet.lan:8080", "*.lan", "bücher.example", "a..b", "-x.lan",
		"rumah net", "fe80::1%eth0", strings.Repeat("a", 64) + ".lan"} {
		_, err := Load("", env(map[string]string{"ALLOWED_HOSTS": bad}))
		if err == nil || !strings.Contains(err.Error(), "ALLOWED_HOSTS: entry 1") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

func TestTelegramBotSwitch(t *testing.T) {
	base := map[string]string{"TELEGRAM_BOT_TOKEN": "123456:abc-DEF_1", "TELEGRAM_CHAT_ID": "-1001234"}
	load := func(extra map[string]string) (Config, error) {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return Load("", env(m))
	}
	if c, err := load(nil); err != nil || !c.TelegramBotEnabled() || !strings.Contains(c.Summary(), "bot=true") {
		t.Fatalf("default on: %v %v", c.TelegramBotEnabled(), err)
	}
	if c, err := load(map[string]string{"TELEGRAM_BOT_ENABLED": "false"}); err != nil || c.TelegramBotEnabled() || !c.TelegramEnabled() {
		t.Fatalf("off keeps alerts: %v", err)
	}
	if _, err := load(map[string]string{"TELEGRAM_BOT_ENABLED": "maybe"}); err == nil || !strings.Contains(err.Error(), "TELEGRAM_BOT_ENABLED") {
		t.Fatalf("bad value: %v", err)
	}
	// A channel name cannot be matched against incoming chat ids.
	if c, err := load(map[string]string{"TELEGRAM_CHAT_ID": "@rumahnet"}); err != nil || c.TelegramBotEnabled() {
		t.Fatalf("channel, default: %v %v", c.TelegramBotEnabled(), err)
	}
	if _, err := load(map[string]string{"TELEGRAM_CHAT_ID": "@rumahnet", "TELEGRAM_BOT_ENABLED": "true"}); err == nil || !strings.Contains(err.Error(), "numeric TELEGRAM_CHAT_ID") {
		t.Fatalf("channel, explicit: %v", err)
	}
	if c, err := Load("", env(nil)); err != nil || c.TelegramBotEnabled() {
		t.Fatalf("no telegram: %v", err)
	}
}
