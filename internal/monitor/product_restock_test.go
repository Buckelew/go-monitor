package monitor_test

import (
	"context"
	"database/sql"
	"encoding/json"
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

	// The sellout is in the event history with where it was read.
	var newState []byte
	require.NoError(t, testDB.QueryRow(`SELECT new_state FROM item_events WHERE item_id = $1 ORDER BY id DESC LIMIT 1`, p2.ID).Scan(&newState))
	var soldOut struct {
		Variants []struct{ Available bool } `json:"variants"`
		Seen     struct {
			At        string `json:"at"`
			FetchedAt string `json:"fetched_at"`
			Page      int    `json:"page"`
		} `json:"_seen"`
	}
	require.NoError(t, json.Unmarshal(newState, &soldOut))
	require.Len(t, soldOut.Variants, 1)
	assert.False(t, soldOut.Variants[0].Available, "latest event is the sellout")
	assert.Equal(t, 1, soldOut.Seen.Page)
	assert.NotEmpty(t, soldOut.Seen.At)
	assert.NotEmpty(t, soldOut.Seen.FetchedAt)
	set(in("p1"), in("p2"))
	assert.Equal(t, []string{"c-p2 restock"}, runAndRoute(t, task, q, storeTask.ID))

	// p3 is listed sold out: not a restock yet.
	set(in("p1"), in("p2"), out("p3"))
	assert.Empty(t, runAndRoute(t, task, q, storeTask.ID))
	// p3 goes in stock: alert.
	set(in("p1"), in("p2"), in("p3"))
	assert.Equal(t, []string{"c-p3 restock"}, runAndRoute(t, task, q, storeTask.ID))
	assert.Empty(t, runAndRoute(t, task, q, storeTask.ID), "still in stock: no repeat")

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
	assert.Equal(t, []string{"c-drop new_product"}, runAndRoute(t, task, q, storeTask.ID))
	assert.Empty(t, runAndRoute(t, task, q, storeTask.ID), "no repeat")
}

// A store's "new" and "all" subscribers must still hear about a product that
// someone subscribed to before it was listed.
func TestPlaceholderStillAnnouncesNewProduct(t *testing.T) {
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

	store.SetResponse(makeShopifyResponse(shopifyFixture{Handle: "old", Title: "old", Available: true}))
	runAndRoute(t, task, q, storeTask.ID)

	for _, sub := range []struct{ channel, mode string }{{"c-new", "new"}, {"c-all", "all"}} {
		_, err := q.CreateStoreSubscription(ctx, database.CreateStoreSubscriptionParams{
			TaskID: storeTask.ID, ChannelID: sub.channel, Mode: sub.mode,
			GuildID: sql.NullString{String: "guild", Valid: true},
		})
		require.NoError(t, err)
	}
	subscribeToProduct(t, q, storeTask, server.URL+"/products/drop", "c-drop")
	assert.Empty(t, runAndRoute(t, task, q, storeTask.ID), "placeholder is not reported as removed")

	// Listed sold out: the store's subscribers see a new product; the product
	// subscriber waits for stock.
	store.SetResponse(makeShopifyResponse(
		shopifyFixture{Handle: "old", Title: "old", Available: true},
		shopifyFixture{Handle: "drop", Title: "drop", Available: false},
	))
	assert.Equal(t, []string{"c-all new_product", "c-new new_product"}, runAndRoute(t, task, q, storeTask.ID))

	// Goes in stock: a restock for the product subscriber and "all".
	store.SetResponse(makeShopifyResponse(
		shopifyFixture{Handle: "old", Title: "old", Available: true},
		shopifyFixture{Handle: "drop", Title: "drop", Available: true},
	))
	assert.Equal(t, []string{"c-all restock", "c-drop restock"}, runAndRoute(t, task, q, storeTask.ID))
}

// A store's "all" subscribers do not get a restock for a product that comes
// back sold out after being removed.
func TestReappearingSoldOutIsNotARestock(t *testing.T) {
	truncateTables(t)
	store := &fakeStore{}
	server := httptest.NewServer(store)
	defer server.Close()

	storeTask := createTestTask(t, "shopify", server.URL)
	q := database.New(testDB)
	client, err := httpclient.New(nil)
	require.NoError(t, err)
	task := monitor.NewSearchTask(*q, shopify.NewSearchShopify(server.URL, client), storeTask, nil)
	_, err = q.CreateStoreSubscription(context.Background(), database.CreateStoreSubscriptionParams{
		TaskID: storeTask.ID, ChannelID: "c-all", Mode: "all", GuildID: sql.NullString{String: "guild", Valid: true},
	})
	require.NoError(t, err)

	both := makeShopifyResponse(shopifyFixture{Handle: "a", Title: "a", Available: true}, shopifyFixture{Handle: "b", Title: "b", Available: true})
	store.SetResponse(both)
	runAndRoute(t, task, q, storeTask.ID)
	store.SetResponse(makeShopifyResponse(shopifyFixture{Handle: "a", Title: "a", Available: true}))
	assert.Equal(t, []string{"c-all delisted"}, runAndRoute(t, task, q, storeTask.ID))
	store.SetResponse(makeShopifyResponse(shopifyFixture{Handle: "a", Title: "a", Available: true}, shopifyFixture{Handle: "b", Title: "b", Available: false}))
	assert.Empty(t, runAndRoute(t, task, q, storeTask.ID))
	store.SetResponse(both)
	assert.Equal(t, []string{"c-all restock"}, runAndRoute(t, task, q, storeTask.ID))
}
