package service

import (
	"math"
	"testing"
	"time"
)

func TestPrices(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	cases := []struct {
		m    SessionMessage
		want float64
	}{
		{SessionMessage{Model: "claude-opus-5-5", Input: 1e6, Output: 1e6}, 24},
		{SessionMessage{Model: "claude-opus-5-5[1m]", CacheWrite1h: 1e6, CacheWrite5m: 1e6, CacheRead: 1e6}, 8 + 5 + 0.20},
		{SessionMessage{Model: "claude-opus-5-5", Input: 1e6, Output: 1e6, Fast: true}, 48},
		{SessionMessage{Model: "claude-haiku-5-5", Input: 50_000, Output: 1e6}, 0.005 + 0.50},
		{SessionMessage{Model: "claude-haiku-5-5", Input: 50_000, CacheRead: 60_000, Output: 1e6}, 0.025 + 0.003 + 2.50}, // over 100k: long prices
		{SessionMessage{Model: "claude-haiku-4-5-20251001", Output: 1e6}, 5},
	}
	for _, c := range cases {
		c.m.At = day
		got, ok := c.m.cost()
		if !ok || !near(got, c.want) {
			t.Errorf("%s: %v %v, want %v", c.m.Model, got, ok, c.want)
		}
	}
	if _, ok := (SessionMessage{Model: "claude-opus-5-5", Input: 1, At: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}).cost(); ok {
		t.Error("a price before its date")
	}
	if _, ok := (SessionMessage{Model: "unknown", Input: 1, At: day}).cost(); ok {
		t.Error("an unknown model priced")
	}
}

func TestRedact(t *testing.T) {
	in := `curl https://hc-ping.com/abc-123 ; export TOKEN=s3cr3tvalue123 ; "api_key": "abcdefghijkl" dvp_abcdefghijklmnopqrstuvwxyz0123 sk-ant-api03-abcdefghijklmnopqrstuv ghp_abcdefghijklmnopqrstuvwxyz0123456789 keep this`
	out := string(Redact([]byte(in)))
	for _, bad := range []string{"abc-123", "s3cr3tvalue123", "abcdefghijkl\"", "dvp_abc", "sk-ant-api03", "ghp_abc"} {
		if contains(out, bad) {
			t.Errorf("left %q in %s", bad, out)
		}
	}
	if !contains(out, "keep this") || !contains(out, "TOKEN=[redacted]") {
		t.Errorf("redacted too much: %s", out)
	}
}

func contains(s, sub string) bool {
	return len(sub) > 0 && len(s) >= len(sub) && (stringIndex(s, sub) >= 0)
}

func stringIndex(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
