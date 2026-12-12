package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAPIGetUpdates(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+token+"/getUpdates" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"ok":true,"result":[
			{"update_id":7,"message":{"message_id":3,"date":1700000000,"chat":{"id":-1001234,"type":"group"},"text":"/status"}},
			{"update_id":8,"callback_query":{"id":"q1","data":"traffic","message":{"message_id":4,"chat":{"id":-1001234,"type":"group"}}}}]}`))
	}))
	defer srv.Close()
	ups, err := NewAPI(Options{BaseURL: srv.URL, Token: token}).GetUpdates(context.Background(), 7, 50*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got["offset"] != float64(7) || got["timeout"] != float64(50) {
		t.Fatalf("payload = %v", got)
	}
	if a, _ := got["allowed_updates"].([]any); len(a) != 2 || a[0] != "message" || a[1] != "callback_query" {
		t.Fatalf("allowed_updates = %v", got["allowed_updates"])
	}
	if len(ups) != 2 || ups[0].Message.Text != "/status" || ups[0].Message.Chat.ID != -1001234 ||
		ups[1].CallbackQuery.Data != "traffic" || ups[1].CallbackQuery.Message.Chat.ID != -1001234 {
		t.Fatalf("updates = %+v", ups)
	}
}

func TestAPISendMessageWithKeyboardAndAnswer(t *testing.T) {
	calls := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls[strings.TrimPrefix(r.URL.Path, "/bot"+token+"/")] = body
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer srv.Close()
	a := NewAPI(Options{BaseURL: srv.URL, Token: token})
	kb := Keyboard{{{Text: "Status", CallbackData: "status"}}}
	if err := a.SendMessage(context.Background(), -1001234, "halo", kb); err != nil {
		t.Fatal(err)
	}
	if err := a.AnswerCallback(context.Background(), "q1", "Terlalu cepat"); err != nil {
		t.Fatal(err)
	}
	m := calls["sendMessage"]
	lp, _ := m["link_preview_options"].(map[string]any)
	if m["chat_id"] != float64(-1001234) || m["text"] != "halo" || m["parse_mode"] != "HTML" || lp["is_disabled"] != true {
		t.Fatalf("sendMessage = %v", m)
	}
	b, _ := json.Marshal(m["reply_markup"])
	if string(b) != `{"inline_keyboard":[[{"callback_data":"status","text":"Status"}]]}` {
		t.Fatalf("reply_markup = %s", b)
	}
	if c := calls["answerCallbackQuery"]; c["callback_query_id"] != "q1" || c["text"] != "Terlalu cepat" {
		t.Fatalf("answerCallbackQuery = %v", c)
	}
}

func TestAPIErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 9","parameters":{"retry_after":9}}`))
		default:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":409,"description":"Conflict: terminated by other getUpdates request"}`))
		}
	}))
	a := NewAPI(Options{BaseURL: srv.URL, Token: token})
	_, err := a.GetUpdates(context.Background(), 0, time.Second)
	e, ok := AsAPIError(err)
	if !ok || e.Code != 429 || e.RetryAfter != 9*time.Second {
		t.Fatalf("429: %v", err)
	}
	if e, ok := AsAPIError(a.SendMessage(context.Background(), 1, "x", nil)); !ok || e.Code != 409 {
		t.Fatalf("409: %v", e)
	}
	srv.Close()
	err = a.SendMessage(context.Background(), 1, "x", nil)
	if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("transport error must hide the token: %v", err)
	}
	if err := NewAPI(Options{BaseURL: srv.URL, Token: "bad token"}).AnswerCallback(context.Background(), "q", ""); err != ErrInvalidToken {
		t.Fatalf("invalid token: %v", err)
	}
}

func TestAPISetMyCommands(t *testing.T) {
	var path string
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		raw, _ = io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected %s %q", r.Method, r.Header.Get("Content-Type"))
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer srv.Close()
	a := NewAPI(Options{BaseURL: srv.URL, Token: token})
	cmds := []BotCommand{{Command: "status", Description: "Status ONT"}, {Command: "help", Description: "Daftar perintah"}}
	if err := a.SetMyCommands(context.Background(), cmds, &BotCommandScope{Type: "chat", ChatID: -1001234}); err != nil {
		t.Fatal(err)
	}
	if path != "/bot"+token+"/setMyCommands" {
		t.Fatalf("path = %q", path)
	}
	want := `{"commands":[{"command":"status","description":"Status ONT"},{"command":"help","description":"Daftar perintah"}],"scope":{"type":"chat","chat_id":-1001234}}`
	if string(raw) != want {
		t.Fatalf("body = %s\nwant   %s", raw, want)
	}
	if err := a.SetMyCommands(context.Background(), cmds, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "scope") {
		t.Fatalf("nil scope must be left out: %s", raw)
	}
}

func TestAPISetMyCommandsErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/http500/") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("<html>oops</html>"))
			return
		}
		// Telegram sometimes answers HTTP 200 with ok:false; the description echoes the token here
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: chat not found for ` + token + `"}`))
	}))
	cmds := []BotCommand{{Command: "help", Description: "Daftar perintah"}}
	scope := &BotCommandScope{Type: "chat", ChatID: 42}
	err := NewAPI(Options{BaseURL: srv.URL, Token: token}).SetMyCommands(context.Background(), cmds, scope)
	e, ok := AsAPIError(err)
	if !ok || !strings.Contains(e.Description, "chat not found") {
		t.Fatalf("ok:false: %v", err)
	}
	if strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("API error must hide the token: %v", err)
	}
	err = NewAPI(Options{BaseURL: srv.URL + "/http500", Token: token}).SetMyCommands(context.Background(), cmds, scope)
	if e, ok := AsAPIError(err); !ok || e.Code != http.StatusInternalServerError {
		t.Fatalf("HTTP 500: %v", err)
	}
	srv.Close()
	err = NewAPI(Options{BaseURL: srv.URL, Token: token}).SetMyCommands(context.Background(), cmds, scope)
	if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("transport error must hide the token: %v", err)
	}
	if err := NewAPI(Options{BaseURL: srv.URL, Token: "bad token"}).SetMyCommands(context.Background(), cmds, scope); err != ErrInvalidToken {
		t.Fatalf("invalid token: %v", err)
	}
}

func TestAPIGetUpdatesHonorsCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // lets the server notice the client hanging up
		select {                           // a long poll that does not answer in time
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := NewAPI(Options{BaseURL: srv.URL, Token: token}).GetUpdates(ctx, 0, 50*time.Second)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil || strings.Contains(err.Error(), token) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("GetUpdates ignored the canceled context")
	}
}
