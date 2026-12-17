package monitor

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewStatusError(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Retry-After", "17")
	rec.WriteHeader(http.StatusTooManyRequests)
	rec.WriteString("Too   many\nrequests " + strings.Repeat("x", 500))

	e := NewStatusError(rec.Result(), "https://shop.example.com", 3, "161.77.1.2")
	if e.Code != 429 || e.RetryAfter != 17*time.Second || e.Page != 3 || e.ProxyIP != "161.77.1.2" {
		t.Fatalf("got %+v", e)
	}
	if len(e.Body) > 120 || !strings.HasPrefix(e.Body, "Too many requests x") {
		t.Fatalf("body %q: want one line, at most 120 bytes", e.Body)
	}
	msg := e.Error()
	for _, want := range []string{"unexpected status 429 from https://shop.example.com", "page 3", "via 161.77.1.2", "retry-after 17s", "body: Too many"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
}

func TestNewStatusErrorRetryAfterDate(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Retry-After", time.Now().Add(90*time.Second).UTC().Format(http.TimeFormat))
	rec.WriteHeader(http.StatusTooManyRequests)
	e := NewStatusError(rec.Result(), "https://x.com", 1, "")
	if e.RetryAfter < 85*time.Second || e.RetryAfter > 91*time.Second {
		t.Fatalf("RetryAfter = %v, want about 90s", e.RetryAfter)
	}
}

func TestNewStatusErrorNoRetryAfter(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.WriteHeader(http.StatusTooManyRequests)
	e := NewStatusError(rec.Result(), "https://x.com", 1, "")
	if e.RetryAfter != 0 || strings.Contains(e.Error(), "retry-after") {
		t.Fatalf("got %+v / %q", e, e.Error())
	}
}
