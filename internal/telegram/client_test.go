package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const token = "123456:TEST-token-not-real"

func TestSendPostsHTMLMessage(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/bot"+token+"/sendMessage" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("content-type = %q", ct)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	defer srv.Close()

	c := New(Options{BaseURL: srv.URL + "/", Token: token, ChatID: "-1001234"})
	msg := "🔴 " + B("ONT Tidak Terjangkau") + "\nPenyebab: " + Code("a<b & c>d")
	if err := c.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	want := "🔴 <b>ONT Tidak Terjangkau</b>\nPenyebab: <code>a&lt;b &amp; c&gt;d</code>"
	if got["chat_id"] != "-1001234" || got["text"] != want || got["parse_mode"] != "HTML" {
		t.Fatalf("payload = %v", got)
	}
	if lp, _ := got["link_preview_options"].(map[string]any); lp["is_disabled"] != true {
		t.Fatalf("link_preview_options = %v", got["link_preview_options"])
	}
	if _, ok := got["disable_web_page_preview"]; ok {
		t.Fatal("deprecated disable_web_page_preview sent")
	}
}

func TestSendRefusesInvalidHTMLWithoutARequest(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	c := New(Options{BaseURL: srv.URL, Token: token, ChatID: "1"})
	for _, bad := range []string{"<b>open", "a < b", "x & y", "<a href=\"x\">y</a>", "<b>x\n</b>"} {
		if err := c.Send(context.Background(), bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if calls != 0 {
		t.Fatalf("%d requests for invalid HTML", calls)
	}
}

func TestSendAPIErrorHidesToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
	}))
	defer srv.Close()
	err := New(Options{BaseURL: srv.URL, Token: token, ChatID: "1"}).Send(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401: Unauthorized") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatal("token leaked")
	}
}

func TestSendOKFalseWithStatus200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: chat not found"}`))
	}))
	defer srv.Close()
	err := New(Options{BaseURL: srv.URL, Token: token, ChatID: "1"}).Send(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "chat not found") {
		t.Fatalf("err = %v", err)
	}
}

func TestSendNetworkErrorHidesToken(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // connection refused
	err := New(Options{BaseURL: url, Token: token, ChatID: "1"}).Send(context.Background(), "x")
	if err == nil {
		t.Fatal("want error")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("token leaked: %v", err)
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected redacted URL in %q", err)
	}
}

func TestSendTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)
	start := time.Now()
	err := New(Options{BaseURL: srv.URL, Token: token, ChatID: "1", Timeout: 150 * time.Millisecond}).Send(context.Background(), "x")
	if err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("timeout not enforced")
	}
}

func TestSendRefusesMalformedTokenWithoutRequest(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	for _, bad := range []string{"123:abc def", "123:abc\ndef", "abc", "123:abc/def", " 123:abc", ""} {
		err := New(Options{BaseURL: srv.URL, Token: bad, ChatID: "1"}).Send(context.Background(), "x")
		if !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("%q: err = %v", bad, err)
		}
		if bad != "" && strings.Contains(err.Error(), bad) {
			t.Fatalf("token in error: %v", err)
		}
	}
	if hits != 0 {
		t.Fatalf("%d requests sent with a malformed token", hits)
	}
}

func TestValidToken(t *testing.T) {
	for _, ok := range []string{"123456:ABC-def_789", token} {
		if !ValidToken(ok) {
			t.Errorf("ValidToken(%q) = false", ok)
		}
	}
}

// TestRedactEscapedForms covers the audit reproduction: a token with a space
// appears as %20 inside net/http errors and must still be hidden.
func TestRedactEscapedForms(t *testing.T) {
	c := &Client{token: "123:abc def\n"}
	for _, msg := range []string{
		`Post "http://127.0.0.1:1/bot123:abc%20def%0A/sendMessage": dial tcp: connection refused`,
		`parse "http://x/bot123:abc def\n/sendMessage": invalid control character in URL`,
		`net/url: invalid control character in URL "123:abc def\n"`,
		`query bot=123%3Aabc+def%0A`,
	} {
		got := c.redact(errors.New(msg)).Error()
		if strings.Contains(got, "abc") {
			t.Fatalf("not redacted: %q", got)
		}
	}
}

func TestRedactKeepsErrorChain(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release) // runs first, so Close does not wait on the handler
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := New(Options{BaseURL: srv.URL, Token: token, ChatID: "1"}).Send(ctx, "x")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("errors.Is(DeadlineExceeded) lost: %v", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("token leaked: %v", err)
	}
}

func TestDefaultTimeoutIsTenSeconds(t *testing.T) {
	if c := New(Options{Token: token}); c.http.Timeout != 10*time.Second {
		t.Fatalf("timeout = %v", c.http.Timeout)
	}
}

func TestSendCutsLongTextAtALine(t *testing.T) {
	var text string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		text, _ = p["text"].(string)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	line := B("é") + " " + Code(strings.Repeat("é", 90)) // 112 runes, tags balanced per line
	long := strings.TrimSuffix(strings.Repeat(line+"\n", 60), "\n")
	if err := New(Options{BaseURL: srv.URL, Token: token, ChatID: "1"}).Send(context.Background(), long); err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(text); n > maxMessageRunes || n < maxMessageRunes-120 {
		t.Fatalf("runes = %d", n)
	}
	if !strings.HasSuffix(text, line+"\n…") || CheckHTML(text) != nil {
		t.Fatalf("cut is not at a line boundary: %q", text[len(text)-40:])
	}

	one := Code(strings.Repeat("é", 5000))
	if err := New(Options{BaseURL: srv.URL, Token: token, ChatID: "1"}).Send(context.Background(), one); !errors.Is(err, errLineTooLong) {
		t.Fatalf("one huge line: %v", err)
	}
}

func TestDialPreferIPv4(t *testing.T) {
	dial := dialPreferIPv4(&net.Dialer{Timeout: 2 * time.Second})
	ctx := context.Background()

	ln4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln4.Close()
	_, port, _ := net.SplitHostPort(ln4.Addr().String())
	c, err := dial(ctx, "tcp", net.JoinHostPort("localhost", port))
	if err != nil {
		t.Fatalf("localhost over IPv4: %v", err)
	}
	if ip := c.RemoteAddr().(*net.TCPAddr).IP; ip.To4() == nil {
		t.Fatalf("dialed %v, want IPv4", ip)
	}
	c.Close()

	ln6, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback:", err)
	}
	defer ln6.Close()
	c, err = dial(ctx, "tcp", ln6.Addr().String())
	if err != nil {
		t.Fatalf("IPv6-only address must fall back to tcp6: %v", err)
	}
	c.Close()
}

func TestClientUsesIPv4FirstTransport(t *testing.T) {
	c := New(Options{Token: token, ChatID: "1"})
	tr, ok := c.http.Transport.(*http.Transport)
	if !ok || tr.DialContext == nil || tr.Proxy == nil || tr.TLSHandshakeTimeout == 0 {
		t.Fatalf("transport: %#v", c.http.Transport)
	}
}
