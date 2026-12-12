package web

import (
	"fmt"
	"testing"
	"time"
)

func TestLimiterKey(t *testing.T) {
	for ip, want := range map[string]string{
		"192.0.2.10":                      "192.0.2.10",
		"::ffff:192.0.2.10":               "192.0.2.10",
		"2001:db8:1:2::1":                 "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff:ffff:ffff:fff": "2001:db8:1:2::/64",
		"2001:db8:1:3::1":                 "2001:db8:1:3::/64",
		"fe80::1%eth0":                    "fe80::/64",
		"::1":                             "::/64",
		"not-an-ip":                       "not-an-ip",
	} {
		if got := limiterKey(ip); got != want {
			t.Errorf("limiterKey(%q) = %q, want %q", ip, got, want)
		}
	}
}

// The key map is a hard cap: with every entry still inside its window,
// new keys evict the oldest instead of growing the map.
func TestLimiterHardCap(t *testing.T) {
	l := newLimiter()
	start := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for i := range 6000 {
		now := start.Add(time.Duration(i) * time.Millisecond) // all within one window
		l.failure(limiterKey(fmt.Sprintf("2001:db8:%x:%x::1", i>>16, i&0xffff)), now)
		if n := len(l.m); n > maxLimiterKeys {
			t.Fatalf("after %d keys: map has %d > %d", i+1, n, maxLimiterKeys)
		}
	}
	if len(l.m) != maxLimiterKeys {
		t.Fatalf("map has %d keys, want %d", len(l.m), maxLimiterKeys)
	}
	if _, ok := l.m["2001:db8::/64"]; ok {
		t.Fatal("oldest key was not evicted")
	}
	if _, ok := l.m[limiterKey("2001:db8:0:176f::1")]; !ok { // key 5999
		t.Fatal("newest key missing")
	}
	// Eviction never reopens guessing: the global count still blocks.
	now := start.Add(6 * time.Second)
	if wait := l.blocked("2001:db8::/64", now); wait <= 0 {
		t.Fatalf("evicted key not blocked by the global limit (wait %v)", wait)
	}
	if wait := l.blocked("2001:db8::/64", start.Add(loginWindow)); wait != 0 {
		t.Fatalf("still blocked after the window: %v", wait)
	}
}

func TestLimiterPerKeyAndSuccess(t *testing.T) {
	l := newLimiter()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for range loginMaxFailures - 1 {
		l.failure("a", now)
	}
	if l.blocked("a", now) != 0 {
		t.Fatal("blocked before the limit")
	}
	l.failure("a", now)
	if l.blocked("a", now) != loginWindow || l.blocked("b", now) != 0 {
		t.Fatal("per-key block wrong")
	}
	l.success("a")
	if l.blocked("a", now) != 0 || l.global.n != loginMaxFailures {
		t.Fatalf("success must clear the key but keep the global count (%d)", l.global.n)
	}
}
