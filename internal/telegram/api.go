package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// API is a minimal Bot API client for the interactive bot: long polling
// with getUpdates (no webhook, so no inbound port), sendMessage with an
// inline keyboard, answerCallbackQuery and setMyCommands. It dials IPv4
// first like Client.
type API struct {
	base  string // .../bot<token>/
	token string
	http  *http.Client
}

// NewAPI returns an API for one bot. Options.ChatID and Timeout are not
// used: each call carries its chat, and each call its own deadline.
func NewAPI(o Options) *API {
	if o.BaseURL == "" {
		o.BaseURL = DefaultBaseURL
	}
	return &API{
		base:  strings.TrimRight(o.BaseURL, "/") + "/bot" + o.Token + "/",
		token: o.Token,
		http:  &http.Client{Transport: newTransport()}, // deadlines come from the context
	}
}

// Update is one incoming event. Fields the bot does not use are not decoded.
type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message,omitempty"`
	CallbackQuery *CallbackQuery `json:"callback_query,omitempty"`
}

type Message struct {
	MessageID int64  `json:"message_id"`
	Date      int64  `json:"date"` // unix seconds
	Chat      Chat   `json:"chat"`
	Text      string `json:"text,omitempty"`
}

type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type CallbackQuery struct {
	ID      string   `json:"id"`
	Message *Message `json:"message,omitempty"`
	Data    string   `json:"data,omitempty"`
}

// Button is an inline keyboard button that sends CallbackData back.
type Button struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

// Keyboard is rows of inline buttons.
type Keyboard [][]Button

// BotCommand is one entry of the "/" menu: command without the slash
// (1-32 of a-z, 0-9, _) and a 1-256 character description.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// BotCommandScope picks who sees a command list. The bot uses Type "chat"
// with ChatID, so the menu shows in that one chat only.
type BotCommandScope struct {
	Type   string `json:"type"`
	ChatID int64  `json:"chat_id,omitempty"`
}

// APIError is a Bot API refusal. RetryAfter is set on 429.
type APIError struct {
	Code        int
	Description string
	RetryAfter  time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram: HTTP %d: %s", e.Code, e.Description)
}

// call posts payload as JSON to method and decodes "result" into out.
func (a *API) call(ctx context.Context, method string, payload, out any, limit int64) error {
	if !ValidToken(a.token) {
		return ErrInvalidToken
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+method, bytes.NewReader(body))
	if err != nil {
		return redact(a.token, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		return redact(a.token, err)
	}
	defer resp.Body.Close()
	var reply struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(&reply); err != nil {
		if resp.StatusCode != http.StatusOK {
			return &APIError{Code: resp.StatusCode, Description: http.StatusText(resp.StatusCode)}
		}
		return fmt.Errorf("telegram: unreadable %s reply: %w", method, redact(a.token, err))
	}
	if resp.StatusCode != http.StatusOK || !reply.OK {
		e := &APIError{Code: resp.StatusCode, Description: reply.Description,
			RetryAfter: time.Duration(reply.Parameters.RetryAfter) * time.Second}
		return redact(a.token, e)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(reply.Result, out); err != nil {
		return fmt.Errorf("telegram: unreadable %s result: %w", method, err)
	}
	return nil
}

// GetUpdates long-polls for messages and button presses after offset. The
// request waits up to wait for something to arrive.
func (a *API) GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]Update, error) {
	ctx, cancel := context.WithTimeout(ctx, wait+15*time.Second)
	defer cancel()
	var ups []Update
	err := a.call(ctx, "getUpdates", map[string]any{
		"offset":          offset,
		"timeout":         int(wait / time.Second),
		"allowed_updates": []string{"message", "callback_query"},
	}, &ups, 4<<20)
	return ups, err
}

// SendMessage sends text in HTML parse mode (see Client.Send) with an
// optional keyboard.
func (a *API) SendMessage(ctx context.Context, chatID int64, text string, kb Keyboard) error {
	payload, err := htmlMessage(chatID, text)
	if err != nil {
		return err
	}
	if len(kb) > 0 {
		payload["reply_markup"] = map[string]any{"inline_keyboard": kb}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return a.call(ctx, "sendMessage", payload, nil, 64<<10)
}

// AnswerCallback stops the button's loading spinner, optionally with a
// short notice shown to the user.
func (a *API) AnswerCallback(ctx context.Context, id, text string) error {
	payload := map[string]any{"callback_query_id": id}
	if text != "" {
		payload["text"] = text
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return a.call(ctx, "answerCallbackQuery", payload, nil, 64<<10)
}

// SetMyCommands replaces the "/" command menu for scope (nil: Telegram's
// default scope, every chat). It sends nothing into any chat.
func (a *API) SetMyCommands(ctx context.Context, commands []BotCommand, scope *BotCommandScope) error {
	payload := map[string]any{"commands": commands}
	if scope != nil {
		payload["scope"] = scope
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return a.call(ctx, "setMyCommands", payload, nil, 64<<10)
}

// AsAPIError unwraps an *APIError, also through token redaction.
func AsAPIError(err error) (*APIError, bool) {
	var e *APIError
	ok := errors.As(err, &e)
	return e, ok
}
