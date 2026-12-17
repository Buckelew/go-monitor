package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	Page    int
	ProxyIP string
	// When the response was received, the store's newest updated_at for the
	// product or its variants, and the page's cache header. Used to tell a
	// stale copy of the feed from a real change in the store.
	FetchedAt time.Time
	UpdatedAt time.Time
	Cache     string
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
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("unexpected status %d from %s", e.Code, e.URL)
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
