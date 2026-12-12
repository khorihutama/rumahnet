package telegram

import (
	"strings"
	"testing"
)

func TestHelpersEscapeEverything(t *testing.T) {
	in := `<script>alert("x")</script> & 'y'`
	for _, got := range []string{Esc(in), B(in), I(in), Code(in)} {
		if strings.Contains(got, "<script") || strings.Contains(got, `"x"`) || strings.Contains(got, "'y'") {
			t.Errorf("not escaped: %s", got)
		}
		if err := CheckHTML(got); err != nil {
			t.Errorf("%s: %v", got, err)
		}
	}
	if got := Code("a<b&c>d"); got != "<code>a&lt;b&amp;c&gt;d</code>" {
		t.Fatalf("Code = %s", got)
	}
}

func TestCheckHTML(t *testing.T) {
	good := []string{
		"",
		"plain",
		"🟢 <b>Status</b>\n<i>12:00:00 WIB</i>",
		"<b>Rx <code>-16,05 dBm</code></b>",
		"a &lt; b &amp;&amp; c &gt; d &quot;e&quot; &#39;f&#39; &#x1F7E2;",
	}
	for _, s := range good {
		if err := CheckHTML(s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	bad := []string{
		"<b>open",
		"</b>",
		"<b><i>x</b></i>",
		"<b>x\n</b>",
		"<code><b>x</b></code>",
		"<b><b>x</b></b>",
		"<a href=\"https://example.com\">x</a>",
		"<pre>x</pre>",
		"<B>x</B>",
		"a < b",
		"a > b",
		"a & b",
		"&apos;",
		"&nbsp;",
		"&#;",
		strings.Repeat("x", maxMessageRunes+1),
	}
	for _, s := range bad {
		if CheckHTML(s) == nil {
			t.Errorf("%.40q accepted", s)
		}
	}
	if CheckHTML(strings.Repeat("é", maxMessageRunes)) != nil {
		t.Error("limit counts runes, not bytes")
	}
}
