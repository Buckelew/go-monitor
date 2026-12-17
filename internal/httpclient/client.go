package httpclient

import (
	"fmt"
	"log"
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
	return c.switchTo(c.rotator.Next())
}

// RotateProxyFor switches to the next proxy that is not cooling down for key
// (a platform, e.g. "shopify"). If every proxy is cooling, it stays put and
// returns how long until the first one is free.
func (c *Client) RotateProxyFor(key string) (time.Duration, error) {
	if c.rotator == nil {
		return 0, nil
	}
	proxy, wait := c.rotator.NextFor(key)
	if proxy == "" {
		return wait, nil
	}
	return 0, c.switchTo(proxy)
}

// CoolCurrent puts the current proxy on a cooldown for key, for d.
func (c *Client) CoolCurrent(key string, d time.Duration) {
	if c.rotator != nil && c.currentProxy != "" {
		c.rotator.Cool(key, c.currentProxy, d)
	}
}

// switchTo makes proxy the current one. An empty or unchanged proxy is a no-op.
func (c *Client) switchTo(proxy string) error {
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

	// cool maps key+"|"+proxy to when that proxy may be used again for key
	// (a platform). Shared by every task on this proxy list, so one store's
	// 429 keeps all stores of that platform off the limited proxy.
	cool map[string]time.Time
	now  func() time.Time
}

func NewProxyRotator(proxies []string) *ProxyRotator {
	return &ProxyRotator{proxies: proxies, cool: make(map[string]time.Time), now: time.Now}
}

// NextFor returns the next proxy, round-robin, that is not cooling down for
// key. If all are cooling it returns "" and the time until the first is free.
func (r *ProxyRotator) NextFor(key string) (string, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.proxies) == 0 {
		return "", 0
	}
	now := r.now()
	var soonest time.Duration
	for i := 0; i < len(r.proxies); i++ {
		proxy := r.proxies[r.index]
		r.index = (r.index + 1) % len(r.proxies)
		until, cooling := r.cool[key+"|"+proxy]
		if !cooling || !now.Before(until) {
			delete(r.cool, key+"|"+proxy)
			return proxy, 0
		}
		if wait := until.Sub(now); soonest == 0 || wait < soonest {
			soonest = wait
		}
	}
	return "", soonest
}

// Cool keeps proxy off key's requests for d. A later expiry already set wins.
func (r *ProxyRotator) Cool(key, proxy string, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	until := r.now().Add(d)
	if prev, ok := r.cool[key+"|"+proxy]; ok && prev.After(until) {
		return
	}
	r.cool[key+"|"+proxy] = until
	log.Printf("[proxy] cooling %s for %s for %v", proxyHost(proxy), key, d)
}

// proxyHost is the proxy's host without its login, for logs.
func proxyHost(proxy string) string {
	u, err := url.Parse(proxy)
	if err != nil {
		return "?"
	}
	return u.Hostname()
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
