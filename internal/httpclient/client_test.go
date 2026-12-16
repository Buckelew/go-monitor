package httpclient

import (
	"net/http"
	"testing"
)

func plainProxy(t *testing.T, c *Client) string {
	t.Helper()
	u, err := c.Plain().Transport.(*http.Transport).Proxy(&http.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if u == nil {
		return ""
	}
	return u.String()
}

func TestPlainClientFollowsRotation(t *testing.T) {
	r := NewProxyRotator([]string{"http://u:p@10.0.0.1:1", "http://u:p@10.0.0.2:1"})
	c, err := New(r)
	if err != nil {
		t.Fatal(err)
	}
	if got := plainProxy(t, c); got != "http://u:p@10.0.0.1:1" {
		t.Fatalf("proxy = %q, want first", got)
	}
	if err := c.RotateProxy(); err != nil {
		t.Fatal(err)
	}
	if got := plainProxy(t, c); got != "http://u:p@10.0.0.2:1" {
		t.Fatalf("proxy = %q, want second after rotate", got)
	}
}

func TestSetRotatorNilGoesDirect(t *testing.T) {
	c, err := New(NewProxyRotator([]string{"http://u:p@10.0.0.1:1"}))
	if err != nil {
		t.Fatal(err)
	}
	c.SetRotator(nil)
	if got := plainProxy(t, c); got != "" {
		t.Fatalf("proxy = %q, want direct", got)
	}
	if c.CurrentProxyRaw() != "" {
		t.Fatalf("currentProxy = %q, want empty", c.CurrentProxyRaw())
	}
}

func TestBadProxyURLIsAnError(t *testing.T) {
	if _, err := New(NewProxyRotator([]string{"http://u:p@host:port%zz"})); err == nil {
		t.Fatal("want an error for an unparsable proxy URL")
	}
}
