package shopify

import (
	"context"
	"fmt"
	"io"
	"time"

	"net/http"
	"strings"

	"github.com/buckelew/go-monitor/internal/httpclient"
	"github.com/buckelew/go-monitor/internal/monitor"
)

type SearchShopify struct {
	URL     string
	baseURL string
	client  *httpclient.Client
}

func (s *SearchShopify) Platform() monitor.Platform {
	return monitor.Shopify
}

func (s *SearchShopify) Client() *httpclient.Client { return s.client }

func (s *SearchShopify) FetchProducts(ctx context.Context) (*monitor.FetchResult, error) {
	var allItems []monitor.Item
	var totalDuration time.Duration
	var totalBodySize int
	var lastCache string
	retries := 0

	for page := 1; ; page++ {
		resp, fetchedAt, err := s.fetchPage(ctx, page, &retries, &totalDuration)
		if err != nil {
			return nil, err
		}

		if page == 1 {
			if resp.StatusCode == 401 {
				resp.Body.Close()
				return nil, monitor.ErrPasswordPage
			}
			lastCache = cacheStatus(resp)
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			proxyIP, _, _ := strings.Cut(s.client.CurrentProxyRaw(), ":")
			return nil, monitor.NewStatusError(resp, s.URL, page, proxyIP)
		}

		// Stream-parse directly from the response body instead of io.ReadAll,
		// avoiding a full-body []byte allocation per page.
		cr := &monitor.CountingReader{R: resp.Body}
		items, err := parseItems(cr, s.URL)
		io.Copy(io.Discard, cr) // drain remaining bytes for accurate count + connection reuse
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		totalBodySize += cr.N

		proxyIP, _, _ := strings.Cut(s.client.CurrentProxyRaw(), ":")
		pageCache := cacheStatus(resp)
		for i := range items {
			items[i].Page = page
			items[i].ProxyIP = proxyIP
			items[i].FetchedAt = fetchedAt
			items[i].Cache = pageCache
		}
		allItems = append(allItems, items...)

		// Less than 250 means we've reached the last page
		if len(items) < 250 {
			break
		}
	}

	return &monitor.FetchResult{
		Items: allItems,
		Meta: monitor.FetchMeta{
			StatusCode:  200,
			CacheStatus: lastCache,
			Duration:    totalDuration,
			BodySize:    totalBodySize,
			Proxy:       s.client.CurrentProxyRaw(),
		},
	}, nil
}

// maxRetriesPerRun is how many 429'd pages one run may retry on another
// proxy, so a widespread limit cannot turn one check into a burst of requests.
const maxRetriesPerRun = 2

// defaultCooldown is how long a proxy cools after a 429 without Retry-After.
// Shopify sends Retry-After: 60.
const defaultCooldown = time.Minute

// fetchPage requests one products.json page through a proxy that is not
// cooling down for Shopify. A 429 cools that proxy for the store's
// Retry-After and retries the page on another proxy, up to maxRetriesPerRun
// per run. If every proxy is cooling it returns a monitor.CoolingError.
func (s *SearchShopify) fetchPage(ctx context.Context, page int, retries *int, totalDuration *time.Duration) (*http.Response, time.Time, error) {
	for {
		wait, err := s.client.RotateProxyFor(string(monitor.Shopify))
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("failed to rotate proxy: %w", err)
		}
		if wait > 0 {
			return nil, time.Time{}, &monitor.CoolingError{Wait: wait}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, productsURL(s.baseURL, page), nil)
		if err != nil {
			return nil, time.Time{}, err
		}
		start := time.Now()
		resp, err := s.client.Plain().Do(req)
		fetchedAt := time.Now()
		*totalDuration += fetchedAt.Sub(start)
		if err != nil {
			return nil, time.Time{}, err
		}
		if resp.StatusCode != http.StatusTooManyRequests {
			return resp, fetchedAt, nil
		}

		proxyIP, _, _ := strings.Cut(s.client.CurrentProxyRaw(), ":")
		limited := monitor.NewStatusError(resp, s.URL, page, proxyIP)
		resp.Body.Close()
		cool := limited.RetryAfter
		if cool <= 0 {
			cool = defaultCooldown
		}
		s.client.CoolCurrent(string(monitor.Shopify), cool)
		if *retries >= maxRetriesPerRun {
			// The proxy is cooling; the store itself need not wait 60 s.
			limited.RetryAfter = 0
			return nil, time.Time{}, limited
		}
		*retries++
	}
}

func cacheStatus(resp *http.Response) string {
	if v := resp.Header.Get("X-Cache"); v != "" {
		return v
	}
	return resp.Header.Get("Cf-Cache-Status")
}

func NewSearchShopify(URL string, client *httpclient.Client, opts ...*monitor.Opts) *SearchShopify {
	baseURL := URL
	if len(opts) > 0 && opts[0] != nil && opts[0].BaseURL != "" {
		baseURL = opts[0].BaseURL
	}
	return &SearchShopify{URL: URL, baseURL: baseURL, client: client}
}
