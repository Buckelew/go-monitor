package web

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	_ "github.com/lib/pq"

	"github.com/buckelew/go-monitor/internal/database"
)

// newTxServer returns a Server whose queries run in a transaction that is
// rolled back after the test, so it never clashes with other packages'
// tests on the shared test database.
func newTxServer(t *testing.T) (*Server, *sql.Tx) {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_URL")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_URL not set")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tx.Rollback()
		db.Close()
	})
	return &Server{queries: database.New(tx)}, tx
}

var testAdmin = database.DiscordUser{ID: 1, Username: "admin", Role: "admin"}

func postSubscription(t *testing.T, s *Server, productURL, channel string) *httptest.ResponseRecorder {
	return postSubscriptionAs(t, s, testAdmin, "guild", productURL, channel)
}

func postSubscriptionAs(t *testing.T, s *Server, user database.DiscordUser, guild, productURL, channel string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"url": {productURL}, "channel_id": {channel}, "guild_id": {guild}, "mode": {"restock"}}
	req := httptest.NewRequest(http.MethodPost, "/dashboard/subscriptions", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, user))
	rec := httptest.NewRecorder()
	s.handleCreateSubscription(rec, req)
	return rec
}

// newMember inserts a non-admin user who manages only guild.
func newMember(t *testing.T, tx *sql.Tx, guild string) database.DiscordUser {
	t.Helper()
	var id int32
	if err := tx.QueryRow(`INSERT INTO discord_users (discord_user_id, username, role)
		VALUES ('member-' || $1, 'member', 'user') RETURNING id`, guild).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO user_servers (discord_user_id, guild_id, guild_name) VALUES ($1, $2, 'theirs')`, id, guild); err != nil {
		t.Fatal(err)
	}
	return database.DiscordUser{ID: id, Username: "member", Role: "user"}
}

func TestMemberCanAddOnlyToTheirOwnServer(t *testing.T) {
	s, tx := newTxServer(t)
	member := newMember(t, tx, "their-guild")

	rec := postSubscriptionAs(t, s, member, "someone-elses-guild", "https://ownertest.myshopify.com/products/tee", "web-other")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403 for a server the user does not manage", rec.Code)
	}
	rec = postSubscriptionAs(t, s, member, "their-guild", "https://ownertest.myshopify.com/products/tee", "web-own")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d: %s; a member must be able to add to their own server", rec.Code, rec.Body.String())
	}
}

func TestMemberCannotDeleteOthersSubscriptions(t *testing.T) {
	s, tx := newTxServer(t)
	member := newMember(t, tx, "their-guild")
	var taskID, otherSub, ownSub int32
	if err := tx.QueryRow(`INSERT INTO tasks (platform, task_type, url, delay, enabled) VALUES ('shopify','search','https://deltest.myshopify.com',0,true) RETURNING id`).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	tx.QueryRow(`INSERT INTO task_subscriptions (task_id, channel_id, mode, guild_id) VALUES ($1,'web-del-a','new','someone-elses-guild') RETURNING id`, taskID).Scan(&otherSub)
	tx.QueryRow(`INSERT INTO task_subscriptions (task_id, channel_id, mode, guild_id) VALUES ($1,'web-del-b','new','their-guild') RETURNING id`, taskID).Scan(&ownSub)

	del := func(id int32) int {
		req := httptest.NewRequest(http.MethodDelete, "/dashboard/subscriptions/x", nil)
		req.SetPathValue("id", fmt.Sprint(id))
		req = req.WithContext(context.WithValue(req.Context(), userContextKey, member))
		rec := httptest.NewRecorder()
		s.handleDeleteSubscription(rec, req)
		return rec.Code
	}
	if code := del(otherSub); code != http.StatusForbidden {
		t.Fatalf("deleting another server's subscription: status %d, want 403", code)
	}
	if code := del(ownSub); code != http.StatusOK {
		t.Fatalf("deleting own subscription: status %d, want 200", code)
	}
}

type itemRow struct {
	id                int32
	url               string
	inStock, delisted bool
}

func subscribedItem(t *testing.T, tx *sql.Tx, channel string) (taskID int32, it itemRow) {
	t.Helper()
	err := tx.QueryRow(`SELECT s.task_id, i.id, i.url, i.in_stock, i.delisted
		FROM task_subscriptions s JOIN items i ON i.id = s.item_id
		WHERE s.channel_id = $1 AND s.mode = 'restock'`, channel).
		Scan(&taskID, &it.id, &it.url, &it.inStock, &it.delisted)
	if err != nil {
		t.Fatalf("no restock subscription for %s: %v", channel, err)
	}
	return taskID, it
}

func TestRestockSubscriptionUsesStoreTask(t *testing.T) {
	s, tx := newTxServer(t)
	const store = "https://www.restocktest.myshopify.com"

	var storeTaskID, trackedID int32
	if err := tx.QueryRow(`INSERT INTO tasks (platform, task_type, url, delay, enabled)
		VALUES ('shopify', 'search', $1, 0, true) RETURNING id`, store).Scan(&storeTaskID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(`INSERT INTO items (task_id, url, platform, data, in_stock)
		VALUES ($1, $2, 'shopify', '{"title":"Tee"}', true) RETURNING id`,
		storeTaskID, store+"/products/tee").Scan(&trackedID); err != nil {
		t.Fatal(err)
	}
	var tasksBefore int
	tx.QueryRow(`SELECT count(*) FROM tasks`).Scan(&tasksBefore)

	// A product the store task already tracks, pasted from a collection page
	// without the "www.".
	rec := postSubscription(t, s, "https://restocktest.myshopify.com/collections/all/products/tee?variant=1", "web-tee")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	taskID, it := subscribedItem(t, tx, "web-tee")
	if taskID != storeTaskID || it.id != trackedID {
		t.Fatalf("subscription points at task %d item %d, want store task %d item %d", taskID, it.id, storeTaskID, trackedID)
	}
	if !it.inStock {
		t.Fatal("subscribing reset the tracked item's stock: the next check would send a false restock")
	}
	var data string
	tx.QueryRow(`SELECT data::text FROM items WHERE id = $1`, trackedID).Scan(&data)
	if !strings.Contains(data, "Tee") {
		t.Fatalf("subscribing overwrote the item's data: %s", data)
	}

	// A product the store has not listed yet.
	rec = postSubscription(t, s, "https://restocktest.myshopify.com/products/upcoming-drop", "web-drop")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	taskID, it = subscribedItem(t, tx, "web-drop")
	if taskID != storeTaskID || it.url != store+"/products/upcoming-drop" || !it.delisted {
		t.Fatalf("placeholder = task %d %+v, want store task, matching URL, delisted", taskID, it)
	}

	var tasksAfter int
	tx.QueryRow(`SELECT count(*) FROM tasks`).Scan(&tasksAfter)
	if tasksAfter != tasksBefore {
		t.Fatalf("created %d extra task(s); restock should reuse the store task", tasksAfter-tasksBefore)
	}
}

func TestRestockSubscriptionCreatesStoreTask(t *testing.T) {
	s, tx := newTxServer(t)
	rec := postSubscription(t, s, "https://newstoretest.myshopify.com/products/print", "web-print")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	taskID, it := subscribedItem(t, tx, "web-print")
	var taskURL, taskType string
	tx.QueryRow(`SELECT url, task_type FROM tasks WHERE id = $1`, taskID).Scan(&taskURL, &taskType)
	if taskURL != "https://newstoretest.myshopify.com" || taskType != "search" {
		t.Fatalf("new task = %q %q, want the store URL as a search task", taskURL, taskType)
	}
	if it.url != "https://newstoretest.myshopify.com/products/print" {
		t.Fatalf("item URL %q does not match what the scraper records", it.url)
	}
}

func TestRestockSubscriptionTwiceIsFine(t *testing.T) {
	s, tx := newTxServer(t)
	for i := 0; i < 2; i++ {
		if rec := postSubscription(t, s, "https://twicetest.myshopify.com/products/tee", "web-twice"); rec.Code != http.StatusSeeOther {
			t.Fatalf("attempt %d: status %d: %s", i+1, rec.Code, rec.Body.String())
		}
	}
	var n int
	tx.QueryRow(`SELECT count(*) FROM task_subscriptions WHERE channel_id = 'web-twice'`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d subscriptions, want 1", n)
	}
}

func TestRestockSubscriptionRejectsDisabledStoreTask(t *testing.T) {
	s, tx := newTxServer(t)
	if _, err := tx.Exec(`INSERT INTO tasks (platform, task_type, url, delay, enabled)
		VALUES ('shopify', 'search', 'https://offtest.myshopify.com', 0, false)`); err != nil {
		t.Fatal(err)
	}
	rec := postSubscription(t, s, "https://offtest.myshopify.com/products/tee", "web-off")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "disabled") {
		t.Fatalf("status %d %q, want 400 saying the monitor is disabled", rec.Code, rec.Body.String())
	}
}

// LEGO product pages keep their own per-product task.
func TestRestockSubscriptionLegoKeepsProductTask(t *testing.T) {
	s, tx := newTxServer(t)
	const product = "https://www.lego.com/en-us/product/test-set-99999"
	rec := postSubscription(t, s, product, "web-lego")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	taskID, it := subscribedItem(t, tx, "web-lego")
	var taskURL string
	tx.QueryRow(`SELECT url FROM tasks WHERE id = $1`, taskID).Scan(&taskURL)
	if taskURL != product || it.url != product {
		t.Fatalf("task %q item %q, want both at the LEGO product URL", taskURL, it.url)
	}
}

func TestRestockSubscriptionRejectsStorePage(t *testing.T) {
	s, _ := newTxServer(t)
	rec := postSubscription(t, s, "https://restocktest.myshopify.com/collections/all", "web-x")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 for a non-product URL", rec.Code)
	}
}
