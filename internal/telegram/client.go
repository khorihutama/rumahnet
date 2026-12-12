// Package telegram sends HTML-formatted messages through the Telegram Bot API.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the public Bot API endpoint.
const DefaultBaseURL = "https://api.telegram.org"

const maxMessageRunes = 4096 // Bot API limit for sendMessage text

// Options configures a Client.
type Options struct {
	BaseURL string        // defaults to DefaultBaseURL
	Token   string        // bot token; never logged or returned in errors
	ChatID  string        // numeric chat id or @channel
	Timeout time.Duration // defaults to 10s
}

// Client is safe for concurrent use.
type Client struct {
	endpoint string
	token    string
	chatID   string
	http     *http.Client
}

// New returns a client for one bot and chat.
func New(o Options) *Client {
	if o.BaseURL == "" {
		o.BaseURL = DefaultBaseURL
	}
	if o.Timeout <= 0 {
		o.Timeout = 10 * time.Second
	}
	return &Client{
		endpoint: strings.TrimRight(o.BaseURL, "/") + "/bot" + o.Token + "/sendMessage",
		token:    o.Token,
		chatID:   o.ChatID,
		http:     &http.Client{Timeout: o.Timeout, Transport: newTransport()},
	}
}

// newTransport is http.DefaultTransport with IPv4 tried first. The HG680P
// gets AAAA records for api.telegram.org but has no public IPv6 route, so a
// plain dial wastes its first attempt on IPv6 and can time out.
func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = dialPreferIPv4(&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second})
	return t
}

// dialPreferIPv4 dials over IPv4 and falls back to IPv6 only when IPv4 fails
// (for example a host name with AAAA records only).
func dialPreferIPv4(d *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" {
			return d.DialContext(ctx, network, addr)
		}
		c, err4 := d.DialContext(ctx, "tcp4", addr)
		if err4 == nil {
			return c, nil
		}
		if ctx.Err() != nil {
			return nil, err4
		}
		c, err6 := d.DialContext(ctx, "tcp6", addr)
		if err6 == nil {
			return c, nil
		}
		return nil, errors.Join(err4, err6)
	}
}

var tokenFormat = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)

// ErrInvalidToken means the bot token is not "<digits>:<letters, digits, _ or ->".
var ErrInvalidToken = errors.New("telegram: bot token has an invalid format (expected <digits>:<letters, digits, _ or ->)")

// ValidToken reports whether token has the Bot API format. Anything else
// (spaces, newlines, URL metacharacters) is refused before it reaches a URL,
// because escaped forms of a malformed token could slip past redaction.
func ValidToken(token string) bool { return tokenFormat.MatchString(token) }

// Send posts text in HTML parse mode (see CheckHTML) without a link
// preview. Text that is not valid Telegram HTML is refused before any
// request, because Telegram would reject it too.
func (c *Client) Send(ctx context.Context, text string) error {
	if !ValidToken(c.token) {
		return ErrInvalidToken
	}
	payload, err := htmlMessage(c.chatID, text)
	if err != nil {
		return err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return c.redact(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return c.redact(err)
	}
	defer resp.Body.Close()

	var reply struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&reply); err != nil && resp.StatusCode == http.StatusOK {
		return fmt.Errorf("telegram: unreadable reply: %w", c.redact(err))
	}
	if resp.StatusCode != http.StatusOK || !reply.OK {
		return c.redact(fmt.Errorf("telegram: HTTP %d: %s", resp.StatusCode, reply.Description))
	}
	return nil
}

// redact removes the bot token, which is part of the request URL and so
// appears in net/http errors, in raw, URL-escaped and Go-quoted form. The
// result still unwraps to the original error, so errors.Is keeps working
// (for example context.DeadlineExceeded); only its message changes.
func (c *Client) redact(err error) error { return redact(c.token, err) }

// redact replaces token in err (see Client.redact).
func redact(token string, err error) error {
	if err == nil || token == "" {
		return err
	}
	msg := err.Error()
	changed := false
	quoted := strconv.Quote(token)
	for _, form := range []string{token, url.PathEscape(token), url.QueryEscape(token), quoted[1 : len(quoted)-1]} {
		if form != "" && strings.Contains(msg, form) {
			msg = strings.ReplaceAll(msg, form, "[REDACTED]")
			changed = true
		}
	}
	if !changed {
		return err
	}
	return &redactedError{msg: msg, err: err}
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }
