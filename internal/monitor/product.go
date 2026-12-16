package monitor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/buckelew/go-monitor/internal/database"
)

// ProductPage is a product page URL reduced to the store that lists it and
// the product's slug (Shopify handle, BigCartel permalink). A restock alert
// for it rides on the store's search task: no request is made per product.
type ProductPage struct {
	Platform Platform
	StoreURL string // scheme://host, the URL a new store task gets
	Slug     string
}

// ParseProductPage reads a Shopify (/products/<handle>, also under
// /collections/...) or BigCartel (/product/<permalink>) product URL.
func ParseProductPage(platform Platform, rawURL string) (ProductPage, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ProductPage{}, fmt.Errorf("invalid product URL %q", rawURL)
	}

	marker := ""
	switch platform {
	case Shopify:
		marker = "products"
	case Bigcartel:
		marker = "product"
	default:
		return ProductPage{}, fmt.Errorf("restock alerts work for Shopify and BigCartel product pages, not %s", platform)
	}

	// Scan from the end: the slug follows the last marker (a collection can
	// itself be named "products"). Handles and permalinks are lowercase.
	segments := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := len(segments) - 2; i >= 0; i-- {
		if segments[i] == marker && segments[i+1] != "" {
			return ProductPage{
				Platform: platform,
				StoreURL: u.Scheme + "://" + strings.ToLower(u.Host),
				Slug:     strings.ToLower(segments[i+1]),
			}, nil
		}
	}
	return ProductPage{}, fmt.Errorf("not a product page: %q (expected /%s/<name> in the URL)", rawURL, marker)
}

// ItemURL is the URL a store's search task records for a product. Scrapers
// and restock subscriptions both build it here, so they always match.
func ItemURL(platform Platform, storeTaskURL, slug string) string {
	switch platform {
	case Bigcartel:
		return fmt.Sprintf("%s/product/%s", strings.TrimRight(storeTaskURL, "/"), SanitizeSlug(slug))
	default:
		return fmt.Sprintf("%s/products/%s", storeTaskURL, SanitizeSlug(slug))
	}
}

// SameStore reports whether taskURL is a store-level task for the store at
// storeURL: same host (ignoring "www.") and no path beyond "/".
func SameStore(taskURL, storeURL string) bool {
	a, err1 := url.Parse(taskURL)
	b, err2 := url.Parse(storeURL)
	if err1 != nil || err2 != nil {
		return false
	}
	host := func(u *url.URL) string { return strings.TrimPrefix(strings.ToLower(u.Host), "www.") }
	return host(a) == host(b) && strings.Trim(a.Path, "/") == ""
}

// GetOrCreateProductItem returns the item row a restock subscription points
// at, without changing it if the store task already tracks the product. A
// product the task has not seen yet gets a placeholder marked delisted, so
// its first appearance counts as a restock (when in stock) and the next
// check does not report it as removed.
func GetOrCreateProductItem(ctx context.Context, q *database.Queries, task database.Task, page ProductPage) (database.Item, error) {
	itemURL := ItemURL(page.Platform, task.Url, page.Slug)
	item, err := q.GetItemByTaskAndURL(ctx, database.GetItemByTaskAndURLParams{TaskID: task.ID, Url: itemURL})
	if err == nil {
		return item, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return database.Item{}, err
	}
	item, err = q.CreatePlaceholderItem(ctx, database.CreatePlaceholderItemParams{
		TaskID:   task.ID,
		Url:      itemURL,
		Platform: string(page.Platform),
	})
	if errors.Is(err, sql.ErrNoRows) {
		// Another request created it first.
		return q.GetItemByTaskAndURL(ctx, database.GetItemByTaskAndURLParams{TaskID: task.ID, Url: itemURL})
	}
	return item, err
}
