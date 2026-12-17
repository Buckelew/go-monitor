package squarespace

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/buckelew/go-monitor/internal/httpclient"
	"github.com/buckelew/go-monitor/internal/monitor"
)

// fakeProxy answers every request itself: 429 with a short Retry-After (as
// Squarespace sends) when limited, else a one-item store page.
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
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, "<html><title>429 Too Many Requests</title></html>")
			return
		}
		fmt.Fprint(w, `{"items":[{"id":"1","title":"Print","urlId":"print","assetUrl":"","structuredContent":{"variants":[{"id":"v1","unlimited":true}]}}],"pagination":{"nextPage":false}}`)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func newTestSearch(t *testing.T, proxies ...*fakeProxy) *SearchSquarespace {
	var urls []string
	for _, p := range proxies {
		urls = append(urls, p.srv.URL)
	}
	client, err := httpclient.New(httpclient.NewProxyRotator(urls))
	require.NoError(t, err)
	return NewSearchSquarespace("http://store.test/shop", client)
}

func TestSquarespaceRateLimitedProxyIsCooledAndRetried(t *testing.T) {
	a, b := newFakeProxy(t, true), newFakeProxy(t, false)
	s := newTestSearch(t, a, b)
	for i := 0; i < 4; i++ {
		res, err := s.FetchProducts(context.Background())
		require.NoError(t, err, "run %d", i+1)
		require.Len(t, res.Items, 1)
	}
	assert.EqualValues(t, 1, a.hits.Load(), "a cooling proxy must not be used again within its Retry-After")
	assert.EqualValues(t, 4, b.hits.Load())
}

func TestSquarespaceAllCoolingSendsNothing(t *testing.T) {
	a, b := newFakeProxy(t, true), newFakeProxy(t, true)
	s := newTestSearch(t, a, b)
	_, _ = s.FetchProducts(context.Background())
	sent := a.hits.Load() + b.hits.Load()

	_, err := s.FetchProducts(context.Background())
	var ce *monitor.CoolingError
	require.True(t, errors.As(err, &ce), "got %v", err)
	assert.LessOrEqual(t, ce.Wait.Seconds(), 7.0, "waits only the short Retry-After")
	assert.Equal(t, sent, a.hits.Load()+b.hits.Load())
}
