package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"
)

type Platform string

const (
	Bigcartel   Platform = "bigcartel"
	Lego        Platform = "lego"
	Reddit      Platform = "reddit"
	Shopify     Platform = "shopify"
	Squarespace Platform = "squarespace"
	Target      Platform = "target"
)

// AllPlatforms is the canonical list of supported platforms.
var AllPlatforms = []Platform{Bigcartel, Lego, Reddit, Shopify, Squarespace, Target}

type TaskType string

const (
	ATC     TaskType = "atc"
	Restock TaskType = "restock"
	Search  TaskType = "search"
)

// Opts allows overriding scraper behavior (e.g. base URL for tests).
type Opts struct {
	BaseURL string // override base URL for HTTP requests
}

type Item struct {
	URL      string
	Title    string
	InStock  bool
	ImageURL string
	Data     json.RawMessage

	// Where this copy of the item came from, recorded on stock-change events
	// so a restock alert can be checked later. Page is 0 when not paginated;
	// ProxyIP is the proxy's host only, never its login.
	Page    int    `json:"-"`
	ProxyIP string `json:"-"`
	// When the response was received, the store's newest updated_at for the
	// product or its variants, and the page's cache header. Used to tell a
	// stale copy of the feed from a real change in the store.
	FetchedAt time.Time `json:"-"`
	UpdatedAt time.Time `json:"-"`
	Cache     string    `json:"-"`
}

type EventType string

const (
	EventNewProduct   EventType = "new_product"
	EventRestock      EventType = "restock"
	EventDelisted     EventType = "delisted"
	EventPasswordUp   EventType = "password_up"
	EventPasswordDown EventType = "password_down"
)

// ErrPasswordPage is returned by scrapers when the store has a password page
// (Shopify 401, BigCartel 403). The scheduler treats this as a non-error.
var ErrPasswordPage = errors.New("password page")

// StatusError is returned by scrapers for an unexpected HTTP status, so the
// scheduler can tell a dead page (404) from a block (403, 429).
type StatusError struct {
	Code int
	URL  string

	// What the response looked like, saved in the error message for later
	// analysis of rate limits: which page, through which proxy, the store's
	// Retry-After (zero if none) and the start of the body.
	Page       int
	ProxyIP    string
	RetryAfter time.Duration
	Body       string
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("unexpected status %d from %s", e.Code, e.URL)
	var details []string
	if e.Page > 0 {
		details = append(details, fmt.Sprintf("page %d", e.Page))
	}
	if e.ProxyIP != "" {
		details = append(details, "via "+e.ProxyIP)
	}
	if e.RetryAfter > 0 {
		details = append(details, "retry-after "+e.RetryAfter.String())
	}
	if e.Body != "" {
		details = append(details, "body: "+e.Body)
	}
	if len(details) > 0 {
		msg += " (" + strings.Join(details, ", ") + ")"
	}
	return msg
}

// CoolingError means every proxy is cooling down after 429s for this
// platform. The task should simply wait Wait before its next run.
type CoolingError struct {
	Wait time.Duration
}

func (e *CoolingError) Error() string {
	return fmt.Sprintf("all proxies cooling down, next free in %v", e.Wait.Round(time.Second))
}

// NewStatusError describes a non-200 response. It reads the Retry-After
// header (seconds or an HTTP date) and up to 120 bytes of the body.
func NewStatusError(resp *http.Response, storeURL string, page int, proxyIP string) *StatusError {
	e := &StatusError{Code: resp.StatusCode, URL: storeURL, Page: page, ProxyIP: proxyIP}
	if v := strings.TrimSpace(resp.Header.Get("Retry-After")); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
			e.RetryAfter = time.Duration(secs) * time.Second
		} else if at, err := http.ParseTime(v); err == nil {
			if d := time.Until(at); d > 0 {
				e.RetryAfter = d.Round(time.Second)
			}
		}
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 120))
	e.Body = strings.Join(strings.Fields(string(b)), " ")
	return e
}

type ItemEvent struct {
	Type   EventType
	Item   Item
	ItemID int32 // DB item ID, needed for product-level subscription matching
}

type FetchMeta struct {
	StatusCode  int
	CacheStatus string
	Duration    time.Duration
	BodySize    int
	Proxy       string
}

type FetchResult struct {
	Items []Item
	Meta  FetchMeta
}

type TaskResult struct {
	Success bool
	Events  []ItemEvent
	Meta    *FetchMeta
}

type Notifier interface {
	Notify(channelID string, event ItemEvent) error
}

type Task interface {
	ID() int32
	Platform() Platform
	Type() TaskType
	Run(ctx context.Context) (*TaskResult, error)
	IsEnabled() bool
}

// CountingReader wraps an io.Reader and counts bytes read.
type CountingReader struct {
	R io.Reader
	N int
}

func (cr *CountingReader) Read(p []byte) (int, error) {
	n, err := cr.R.Read(p)
	cr.N += n
	return n, err
}

// NormalizeURL applies NFC Unicode normalization to a URL built from
// external data (e.g. Reddit permalink, Squarespace URL). Ensures
// consistent encoding for URLs that legitimately contain non-ASCII.
func NormalizeURL(u string) string {
	return norm.NFC.String(u)
}

// SanitizeSlug strips non-ASCII bytes from a URL slug/handle.
// Shopify and BigCartel handles are supposed to be ASCII URL slugs,
// but some stores include ® or ™ which Shopify sometimes serves with
// inconsistent encoding (valid UTF-8 one request, mojibake the next).
// Stripping non-ASCII produces a stable key regardless of encoding.
func SanitizeSlug(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] > 127 {
			b := make([]byte, i, len(s))
			copy(b, s[:i])
			for ; i < len(s); i++ {
				if s[i] <= 127 {
					b = append(b, s[i])
				}
			}
			return string(b)
		}
	}
	return s
}
