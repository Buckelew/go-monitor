package monitor

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/buckelew/go-monitor/internal/httpclient"
)

// MaxRetriesPerRun is how many rate-limited (429) requests one run may retry
// on another proxy, so a widespread limit cannot turn one check into a burst.
const MaxRetriesPerRun = 2

// defaultCooldown is how long a proxy cools after a 429 without Retry-After.
const defaultCooldown = time.Minute

// RetryBudget counts the 429 retries left in one run.
type RetryBudget struct{ left int }

func NewRetryBudget() *RetryBudget { return &RetryBudget{left: MaxRetriesPerRun} }

// FetchWithCooldown GETs pageURL through a proxy that is not cooling down for
// platform. A 429 cools that proxy for the store's Retry-After (shared by
// every task on the proxy list) and retries through another proxy while the
// budget lasts; then it returns the StatusError with RetryAfter cleared, since
// the proxy, not the store, needs the rest. If every proxy is cooling it
// returns a CoolingError without sending anything. elapsed is the time spent
// on requests.
func FetchWithCooldown(ctx context.Context, client *httpclient.Client, platform Platform, pageURL, storeURL string, page int, budget *RetryBudget) (resp *http.Response, fetchedAt time.Time, elapsed time.Duration, err error) {
	for {
		wait, err := client.RotateProxyFor(string(platform))
		if err != nil {
			return nil, time.Time{}, elapsed, fmt.Errorf("failed to rotate proxy: %w", err)
		}
		if wait > 0 {
			return nil, time.Time{}, elapsed, &CoolingError{Wait: wait}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
		if err != nil {
			return nil, time.Time{}, elapsed, err
		}
		start := time.Now()
		resp, err := client.Plain().Do(req)
		fetchedAt = time.Now()
		elapsed += fetchedAt.Sub(start)
		if err != nil {
			return nil, time.Time{}, elapsed, err
		}
		if resp.StatusCode != http.StatusTooManyRequests {
			return resp, fetchedAt, elapsed, nil
		}

		proxyIP, _, _ := strings.Cut(client.CurrentProxyRaw(), ":")
		limited := NewStatusError(resp, storeURL, page, proxyIP)
		resp.Body.Close()
		cool := limited.RetryAfter
		if cool <= 0 {
			cool = defaultCooldown
		}
		client.CoolCurrent(string(platform), cool)
		if budget.left <= 0 {
			limited.RetryAfter = 0
			return nil, time.Time{}, elapsed, limited
		}
		budget.left--
	}
}
