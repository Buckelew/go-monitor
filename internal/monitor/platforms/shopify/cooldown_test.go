package shopify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/buckelew/go-monitor/internal/httpclient"
	"github.com/buckelew/go-monitor/internal/monitor"
)

// fakeProxy is an HTTP proxy that answers every request itself: 429 with
// Retry-After: 60 when limited, else one small products.json page.
type fakeProxy struct {
	srv     *httptest.Server
	hits    atomic.Int32
	limited atomic.Bool
}

func newFakeProxy(t *testing.T, limited bool) *fakeProxy {
	p := &fakeProxy{}
	p.limited.Store(limited)
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.hits.Add(1)
		if p.limited.Load() {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"products":[{"id":1,"title":"Tee","handle":"tee","variants":[{"id":11,"title":"S","available":true,"price":"10.00"}],"images":[]}]}`)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func newTestSearch(t *testing.T, proxies ...*fakeProxy) *SearchShopify {
	var urls []string
	for _, p := range proxies {
		urls = append(urls, p.srv.URL)
	}
	client, err := httpclient.New(httpclient.NewProxyRotator(urls))
	require.NoError(t, err)
	// http:// store URL, so the request goes to the proxy as a plain GET.
	return NewSearchShopify("http://store.test", client)
}

func TestRateLimitedProxyIsCooledAndPageRetried(t *testing.T) {
	a, b := newFakeProxy(t, true), newFakeProxy(t, false)
	s := newTestSearch(t, a, b)

	// Every run succeeds: when A answers 429 the page is retried through B.
	for i := 0; i < 4; i++ {
		res, err := s.FetchProducts(context.Background())
		require.NoError(t, err, "run %d", i+1)
		require.Len(t, res.Items, 1)
	}
	// A was tried once, then kept off for its 60 s cooldown.
	assert.EqualValues(t, 1, a.hits.Load(), "a cooling proxy must not be used again")
	assert.EqualValues(t, 4, b.hits.Load())
}

func TestRetryBudgetPerRun(t *testing.T) {
	ps := []*fakeProxy{newFakeProxy(t, true), newFakeProxy(t, true), newFakeProxy(t, true), newFakeProxy(t, true)}
	s := newTestSearch(t, ps...)

	_, err := s.FetchProducts(context.Background())
	var se *monitor.StatusError
	require.True(t, errors.As(err, &se), "got %v", err)
	assert.Equal(t, 429, se.Code)
	assert.Zero(t, se.RetryAfter, "the store must not be paused for 60 s; the proxies are")
	total := 0
	for _, p := range ps {
		total += int(p.hits.Load())
	}
	assert.Equal(t, 1+monitor.MaxRetriesPerRun, total, "one try plus the retry budget, no more")
}

func TestAllProxiesCoolingSendsNothing(t *testing.T) {
	a, b := newFakeProxy(t, true), newFakeProxy(t, true)
	s := newTestSearch(t, a, b)
	_, _ = s.FetchProducts(context.Background()) // both answer 429 and cool
	sent := a.hits.Load() + b.hits.Load()
	require.EqualValues(t, 2, sent, "the run stops once every proxy is cooling")

	_, err := s.FetchProducts(context.Background())
	var ce *monitor.CoolingError
	require.True(t, errors.As(err, &ce), "got %v", err)
	assert.Greater(t, ce.Wait.Seconds(), 50.0)
	assert.Equal(t, sent, a.hits.Load()+b.hits.Load(), "no request while every proxy is cooling")
	assert.True(t, strings.Contains(err.Error(), "cooling"))
}
