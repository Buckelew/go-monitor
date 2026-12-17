package squarespace

import (
	"context"
	"io"
	"time"

	"strings"

	"github.com/buckelew/go-monitor/internal/httpclient"
	"github.com/buckelew/go-monitor/internal/monitor"
)

type SearchSquarespace struct {
	URL     string
	baseURL string
	client  *httpclient.Client
}

func (s *SearchSquarespace) Platform() monitor.Platform {
	return monitor.Squarespace
}

func (s *SearchSquarespace) Client() *httpclient.Client { return s.client }

func (s *SearchSquarespace) FetchProducts(ctx context.Context) (*monitor.FetchResult, error) {
	var allItems []monitor.Item
	var totalDuration time.Duration
	var totalBodySize int
	var lastProxy string
	offset := 0

	budget := monitor.NewRetryBudget()

	for {
		resp, _, elapsed, err := monitor.FetchWithCooldown(ctx, s.client, monitor.Squarespace, productsURL(s.baseURL, offset), s.URL, 0, budget)
		totalDuration += elapsed
		if err != nil {
			return nil, err
		}
		lastProxy = s.client.CurrentProxyRaw()

		if resp.StatusCode != 200 {
			proxyIP, _, _ := strings.Cut(s.client.CurrentProxyRaw(), ":")
			statusErr := monitor.NewStatusError(resp, s.URL, 0, proxyIP)
			resp.Body.Close()
			return nil, statusErr
		}

		// Stream-parse items and pagination in a single pass, avoiding
		// both the io.ReadAll buffer and the old double-unmarshal.
		cr := &monitor.CountingReader{R: resp.Body}
		result, err := parseItems(cr, s.URL)
		io.Copy(io.Discard, cr) // drain remaining bytes for connection reuse
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		totalBodySize += cr.N

		allItems = append(allItems, result.items...)

		if !result.hasNext {
			break
		}
		offset = result.nextOffset
	}

	return &monitor.FetchResult{
		Items: allItems,
		Meta: monitor.FetchMeta{
			StatusCode: 200,
			Duration:   totalDuration,
			BodySize:   totalBodySize,
			Proxy:      lastProxy,
		},
	}, nil
}

func NewSearchSquarespace(URL string, client *httpclient.Client, opts ...*monitor.Opts) *SearchSquarespace {
	baseURL := URL
	if len(opts) > 0 && opts[0] != nil && opts[0].BaseURL != "" {
		baseURL = opts[0].BaseURL
	}
	return &SearchSquarespace{URL: URL, baseURL: baseURL, client: client}
}
