package httpclient

import (
	"testing"
	"time"
)

func fakeClockRotator(proxies ...string) (*ProxyRotator, *time.Time) {
	r := NewProxyRotator(proxies)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	return r, &now
}

func TestNextForSkipsCoolingProxies(t *testing.T) {
	r, _ := fakeClockRotator("a", "b", "c")
	r.Cool("shopify", "b", time.Minute)
	var got []string
	for i := 0; i < 4; i++ {
		p, wait := r.NextFor("shopify")
		if wait != 0 {
			t.Fatalf("wait = %v, want 0", wait)
		}
		got = append(got, p)
	}
	for _, p := range got {
		if p == "b" {
			t.Fatalf("cooling proxy b was handed out: %v", got)
		}
	}
}

func TestCooldownIsPerKey(t *testing.T) {
	r, _ := fakeClockRotator("a")
	r.Cool("shopify", "a", time.Minute)
	if p, _ := r.NextFor("squarespace"); p != "a" {
		t.Fatalf("squarespace got %q, want a: a cooldown for shopify must not block other platforms", p)
	}
	if p, _ := r.NextFor("shopify"); p != "" {
		t.Fatalf("shopify got %q, want none", p)
	}
}

func TestCooldownExpires(t *testing.T) {
	r, now := fakeClockRotator("a")
	r.Cool("shopify", "a", time.Minute)
	*now = now.Add(61 * time.Second)
	if p, wait := r.NextFor("shopify"); p != "a" || wait != 0 {
		t.Fatalf("got %q %v, want a after the cooldown", p, wait)
	}
}

func TestAllCoolingReturnsSoonestWait(t *testing.T) {
	r, _ := fakeClockRotator("a", "b")
	r.Cool("shopify", "a", time.Minute)
	r.Cool("shopify", "b", 20*time.Second)
	if p, wait := r.NextFor("shopify"); p != "" || wait != 20*time.Second {
		t.Fatalf("got %q %v, want none and 20s", p, wait)
	}
}

func TestLaterExpiryWins(t *testing.T) {
	r, now := fakeClockRotator("a")
	r.Cool("shopify", "a", time.Minute)
	r.Cool("shopify", "a", 5*time.Second) // must not shorten the minute
	*now = now.Add(30 * time.Second)
	if p, _ := r.NextFor("shopify"); p != "" {
		t.Fatalf("got %q, want a still cooling", p)
	}
}
