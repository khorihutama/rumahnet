package telegram

import (
	"errors"
	"fmt"
	"html"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Messages use Telegram's HTML parse mode with three tags only: <b>, <i>
// and <code>. Every dynamic value goes through Esc (or B, I, Code, which
// escape), so text from the ONT, the build or an error cannot open a tag.
// A tag never spans a line break, which lets a long message be cut at any
// line without leaving a tag open.

// Esc escapes <, >, &, ' and " for Telegram HTML.
func Esc(s string) string { return html.EscapeString(s) }

// B is s in bold.
func B(s string) string { return "<b>" + Esc(s) + "</b>" }

// I is s in italics.
func I(s string) string { return "<i>" + Esc(s) + "</i>" }

// Code is s in monospace.
func Code(s string) string { return "<code>" + Esc(s) + "</code>" }

var (
	tagAt    = regexp.MustCompile(`^<(/?)(b|i|code)>`)
	entityAt = regexp.MustCompile(`^&(lt|gt|amp|quot|#[0-9]{1,7}|#x[0-9a-fA-F]{1,6});`)
)

// CheckHTML reports whether s is a message Telegram's HTML mode accepts as
// written here: at most maxMessageRunes, only <b>, <i> and <code>, each
// closed on the line it opens, nothing nested in <code>, no bare < or >,
// and & only as one of the entities Telegram knows.
func CheckHTML(s string) error {
	if n := utf8.RuneCountInString(s); n > maxMessageRunes {
		return fmt.Errorf("telegram html: %d characters, limit %d", n, maxMessageRunes)
	}
	for ln, line := range strings.Split(s, "\n") {
		var open []string
		for i := 0; i < len(line); {
			switch line[i] {
			case '<':
				m := tagAt.FindStringSubmatch(line[i:])
				if m == nil {
					return fmt.Errorf("telegram html: line %d: unsupported tag or bare <", ln+1)
				}
				closing, name := m[1] == "/", m[2]
				switch {
				case closing && (len(open) == 0 || open[len(open)-1] != name):
					return fmt.Errorf("telegram html: line %d: </%s> does not close the open tag", ln+1, name)
				case closing:
					open = open[:len(open)-1]
				case len(open) > 0 && open[len(open)-1] == "code":
					return fmt.Errorf("telegram html: line %d: <%s> inside <code>", ln+1, name)
				case slices.Contains(open, name):
					return fmt.Errorf("telegram html: line %d: <%s> nested in itself", ln+1, name)
				default:
					open = append(open, name)
				}
				i += len(m[0])
			case '>':
				return fmt.Errorf("telegram html: line %d: bare >", ln+1)
			case '&':
				m := entityAt.FindString(line[i:])
				if m == "" {
					return fmt.Errorf("telegram html: line %d: bare & or unsupported entity", ln+1)
				}
				i += len(m)
			default:
				i++
			}
		}
		if len(open) > 0 {
			return fmt.Errorf("telegram html: line %d: <%s> not closed", ln+1, open[len(open)-1])
		}
	}
	return nil
}

// errLineTooLong means the first line alone exceeds the limit, which no
// formatter in this program produces.
var errLineTooLong = errors.New("telegram html: first line exceeds the message limit")

// fitHTML drops whole lines from the end until text fits the Bot API limit,
// marking the cut with "…", and then checks the result with CheckHTML.
func fitHTML(text string) (string, error) {
	if utf8.RuneCountInString(text) > maxMessageRunes {
		lines := strings.Split(text, "\n")
		n, keep := 0, 0
		for _, l := range lines {
			c := utf8.RuneCountInString(l) + 1 // the line and its newline
			if n+c+1 > maxMessageRunes {       // room for the "…"
				break
			}
			n += c
			keep++
		}
		if keep == 0 {
			return "", errLineTooLong
		}
		text = strings.Join(lines[:keep], "\n") + "\n…"
	}
	if err := CheckHTML(text); err != nil {
		return "", err
	}
	return text, nil
}

// htmlMessage is the sendMessage payload shared by Client and API.
func htmlMessage(chatID any, text string) (map[string]any, error) {
	text, err := fitHTML(text)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"chat_id":              chatID,
		"text":                 text,
		"parse_mode":           "HTML",
		"link_preview_options": map[string]bool{"is_disabled": true},
	}, nil
}
