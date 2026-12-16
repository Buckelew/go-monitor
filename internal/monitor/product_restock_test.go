package monitor_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/buckelew/go-monitor/internal/database"
	"github.com/buckelew/go-monitor/internal/httpclient"
	"github.com/buckelew/go-monitor/internal/monitor"
	"github.com/buckelew/go-monitor/internal/monitor/platforms/shopify"
)

// runAndRoute runs the task once and routes its events through ShouldNotify,
// as the scheduler does for every run after a task's first.
func runAndRoute(t *testing.T, task *monitor.SearchTask, q *database.Queries, taskID int32) []string {
	t.Helper()
	result, err := task.Run(context.Background())
	require.NoError(t, err)
	subs, err := q.GetSubscriptionsByTask(context.Background(), taskID)
	require.NoError(t, err)
	var got []string
	for _, ev := range result.Events {
		for _, sub := range subs {
			if monitor.ShouldNotify(sub, ev) {
				got = append(got, fmt.Sprintf("%s %s", sub.ChannelID, ev.Type))
			}
		}
	}
	sort.Strings(got)
	return got
}

func subscribeToProduct(t *testing.T, q *database.Queries, storeTask database.Task, productURL, channel string) database.Item {
	t.Helper()
	page, err := monitor.ParseProductPage(monitor.Shopify, productURL)
	require.NoError(t, err)
	require.True(t, monitor.SameStore(storeTask.Url, page.StoreURL), "product should resolve to the store task")
	item, err := monitor.GetOrCreateProductItem(context.Background(), q, storeTask, page)
	require.NoError(t, err)
	_, err = q.CreateProductSubscription(context.Background(), database.CreateProductSubscriptionParams{
		TaskID:    storeTask.ID,
		ItemID:    sql.NullInt32{Int32: item.ID, Valid: true},
		ChannelID: channel,
		GuildID:   sql.NullString{String: "guild", Valid: true},
	})
	require.NoError(t, err)
	return item
}

func TestProductRestockSubscription(t *testing.T) {
	truncateTables(t)
	ctx := context.Background()

	store := &fakeStore{}
	server := httptest.NewServer(store)
	defer server.Close()

	storeTask := createTestTask(t, "shopify", server.URL)
	q := database.New(testDB)
	client, err := httpclient.New(nil)
	require.NoError(t, err)
	task := monitor.NewSearchTask(*q, shopify.NewSearchShopify(server.URL, client), storeTask, nil)

	in := func(h string) shopifyFixture { return shopifyFixture{Handle: h, Title: h, Available: true} }
	out := func(h string) shopifyFixture { return shopifyFixture{Handle: h, Title: h, Available: false} }
	set := func(p ...shopifyFixture) { store.SetResponse(makeShopifyResponse(p...)) }

	// The store task has been running: p1 in stock, p2 sold out.
	set(in("p1"), out("p2"))
	runAndRoute(t, task, q, storeTask.ID)

	// Subscribe through product page URLs, the way a user pastes them.
	p2 := subscribeToProduct(t, q, storeTask, server.URL+"/collections/studio-release/products/p2?variant=9", "c-p2")
	p1 := subscribeToProduct(t, q, storeTask, server.URL+"/products/p1", "c-p1")
	p3 := subscribeToProduct(t, q, storeTask, server.URL+"/products/p3", "c-p3") // not listed yet

	// Existing items are reused as they are, not reset.
	items := getItems(t, storeTask.ID)
	byURL := map[string]database.Item{}
	for _, it := range items {
		byURL[it.Url] = it
	}
	assert.Equal(t, byURL[server.URL+"/products/p2"].ID, p2.ID, "p2 subscription must point at the item the task tracks")
	assert.Equal(t, byURL[server.URL+"/products/p1"].ID, p1.ID)
	assert.True(t, byURL[server.URL+"/products/p1"].InStock, "subscribing must not reset an in-stock item")
	assert.True(t, p3.Delisted, "an unlisted product starts as a delisted placeholder")

	// Subscribing again returns the same rows and does not duplicate items.
	again, err := monitor.GetOrCreateProductItem(ctx, q, storeTask, monitor.ProductPage{Platform: monitor.Shopify, StoreURL: server.URL, Slug: "p3"})
	require.NoError(t, err)
	assert.Equal(t, p3.ID, again.ID)

	// Nothing changed: no false restock for in-stock p1, no "removed" for p3.
	assert.Empty(t, runAndRoute(t, task, q, storeTask.ID))

	// p2 restocks: exactly one alert, to its channel only.
	set(in("p1"), in("p2"))
	assert.Equal(t, []string{"c-p2 restock"}, runAndRoute(t, task, q, storeTask.ID))
	assert.Empty(t, runAndRoute(t, task, q, storeTask.ID), "still in stock: no repeat")

	// Sells out, then restocks again: alerts again.
	set(in("p1"), out("p2"))
	assert.Empty(t, runAndRoute(t, task, q, storeTask.ID))
	set(in("p1"), in("p2"))
	assert.Equal(t, []string{"c-p2 restock"}, runAndRoute(t, task, q, storeTask.ID))

	// p3 is listed sold out: not a restock yet.
	set(in("p1"), in("p2"), out("p3"))
	assert.Empty(t, runAndRoute(t, task, q, storeTask.ID))
	// p3 goes in stock: alert.
	set(in("p1"), in("p2"), in("p3"))
	assert.Equal(t, []string{"c-p3 restock"}, runAndRoute(t, task, q, storeTask.ID))

	// p1 is taken down: its subscriber hears it was removed.
	set(in("p2"), in("p3"))
	assert.Equal(t, []string{"c-p1 delisted"}, runAndRoute(t, task, q, storeTask.ID))
	// It comes back in stock: restock.
	set(in("p1"), in("p2"), in("p3"))
	assert.Equal(t, []string{"c-p1 restock"}, runAndRoute(t, task, q, storeTask.ID))
}

func TestProductRestockListedInStockAtOnce(t *testing.T) {
	truncateTables(t)
	store := &fakeStore{}
	server := httptest.NewServer(store)
	defer server.Close()

	storeTask := createTestTask(t, "shopify", server.URL)
	q := database.New(testDB)
	client, err := httpclient.New(nil)
	require.NoError(t, err)
	task := monitor.NewSearchTask(*q, shopify.NewSearchShopify(server.URL, client), storeTask, nil)

	store.SetResponse(makeShopifyResponse(shopifyFixture{Handle: "old", Title: "old", Available: true}))
	runAndRoute(t, task, q, storeTask.ID)

	// Watching for a drop that is not listed yet; it goes live in stock.
	subscribeToProduct(t, q, storeTask, server.URL+"/products/drop", "c-drop")
	store.SetResponse(makeShopifyResponse(
		shopifyFixture{Handle: "old", Title: "old", Available: true},
		shopifyFixture{Handle: "drop", Title: "drop", Available: true},
	))
	assert.Equal(t, []string{"c-drop restock"}, runAndRoute(t, task, q, storeTask.ID))
}
