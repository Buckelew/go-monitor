package httpclient

import (
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

type Client struct {
	inner        tls_client.HttpClient
	plain        *http.Client
	proxyURL     atomic.Pointer[url.URL] // proxy the plain client sends through; nil = direct
	rotator      *ProxyRotator
	currentProxy string // last proxy URL set by RotateProxy
}

const plainTimeout = 30 * time.Second

var clientOptions = []tls_client.HttpClientOption{
	tls_client.WithTimeoutSeconds(30),
	tls_client.WithClientProfile(profiles.Chrome_144),
}

func newInner(proxy string) (tls_client.HttpClient, error) {
	inner, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), clientOptions...)
	if err != nil {
		return nil, fmt.Errorf("failed to create tls client: %w", err)
	}
	if proxy != "" {
		inner.SetProxy(proxy)
	}
	return inner, nil
}

func New(rotator *ProxyRotator) (*Client, error) {
	var proxy string
	if rotator != nil {
		proxy = rotator.Next()
	}
	inner, err := newInner(proxy)
	if err != nil {
		return nil, err
	}
	c := &Client{inner: inner, rotator: rotator, currentProxy: proxy}
	c.plain = &http.Client{
		Timeout: plainTimeout,
		Transport: &http.Transport{
			Proxy:               func(*http.Request) (*url.URL, error) { return c.proxyURL.Load(), nil },
			MaxIdleConnsPerHost: 2,
			IdleConnTimeout:     90 * time.Second,
		},
	}
	if err := c.setPlainProxy(proxy); err != nil {
		return nil, err
	}
	return c, nil
}

// Plain returns a standard Go HTTP client that uses the same proxy as the
// tls-client. Shopify, BigCartel and Squarespace use it: since 2026-12 a
// browser TLS fingerprint or User-Agent gets Shopify's 403 bot check or a 429,
// while Go's own client with its default User-Agent gets 200.
func (c *Client) Plain() *http.Client {
	return c.plain
}

// setPlainProxy points the plain client at proxy ("" = direct) and drops its
// idle connections, so tunnels to the old proxy do not linger. A proxy that
// does not parse is an error, never a silent switch to direct.
func (c *Client) setPlainProxy(proxy string) error {
	var u *url.URL
	if proxy != "" {
		var err error
		if u, err = url.Parse(proxy); err != nil {
			return fmt.Errorf("invalid proxy URL: %w", err)
		}
	}
	c.proxyURL.Store(u)
	if t, ok := c.plain.Transport.(*http.Transport); ok {
		t.CloseIdleConnections()
	}
	return nil
}

// RotateProxy switches to the next proxy. If the proxy hasn't changed,
// this is a no-op (avoids creating a new transport). When the proxy
// changes, we create a fresh tls_client so the old transport's connections
// can be GC'd — tls_client.SetProxy() internally creates a new transport
// but orphans the old one's connection goroutines.
func (c *Client) RotateProxy() error {
	if c.rotator == nil {
		return nil
	}
	proxy := c.rotator.Next()
	if proxy == "" || proxy == c.currentProxy {
		return nil
	}
	inner, err := newInner(proxy)
	if err != nil {
		return err
	}
	if err := c.setPlainProxy(proxy); err != nil {
		return err
	}
	c.inner.CloseIdleConnections()
	c.inner = inner
	c.currentProxy = proxy
	return nil
}

// CurrentProxyRaw returns the current proxy in host:port:user:pass format
// suitable for external APIs like the Shape solver.
func (c *Client) CurrentProxyRaw() string {
	if c.currentProxy == "" {
		return ""
	}
	return ProxyURLToRaw(c.currentProxy)
}

// SetRotator swaps the proxy rotator and immediately sets the first proxy.
// A nil rotator switches the client to direct connections.
func (c *Client) SetRotator(rotator *ProxyRotator) {
	c.rotator = rotator
	proxy := ""
	if rotator != nil {
		if proxy = rotator.Next(); proxy == "" {
			return
		}
	}
	if proxy == c.currentProxy {
		return
	}
	inner, err := newInner(proxy)
	if err != nil {
		return
	}
	if err := c.setPlainProxy(proxy); err != nil {
		return
	}
	c.inner.CloseIdleConnections()
	c.inner = inner
	c.currentProxy = proxy
}

// Inner returns the underlying tls-client for direct use.
func (c *Client) Inner() tls_client.HttpClient {
	return c.inner
}

// ProxyURLToRaw converts a proxy URL (http://user:pass@host:port) to
// the raw format (host:port:user:pass) expected by external APIs.
func ProxyURLToRaw(proxyURL string) string {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return proxyURL
	}
	host := u.Hostname()
	port := u.Port()
	if u.User == nil {
		return host + ":" + port
	}
	user := u.User.Username()
	pass, _ := u.User.Password()
	return fmt.Sprintf("%s:%s:%s:%s", host, port, user, pass)
}

// ProxyRotator selects proxies in round-robin order.
type ProxyRotator struct {
	proxies []string
	mu      sync.Mutex
	index   int
}

func NewProxyRotator(proxies []string) *ProxyRotator {
	return &ProxyRotator{proxies: proxies}
}

func (r *ProxyRotator) Next() string {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.proxies) == 0 {
		return ""
	}

	proxy := r.proxies[r.index]
	r.index = (r.index + 1) % len(r.proxies)
	return proxy
}
