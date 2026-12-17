package api

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/lib/pq"

	"github.com/buckelew/go-monitor/internal/database"
)

func TestEventVisibleOnlyForOwnServers(t *testing.T) {
	dsn := os.Getenv("POSTGRES_TEST_URL")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_URL not set")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	s := &Server{queries: database.New(tx)}

	var memberID, mineTask, otherTask int32
	tx.QueryRow(`INSERT INTO discord_users (discord_user_id, username, role) VALUES ('ws-member','member','user') RETURNING id`).Scan(&memberID)
	tx.Exec(`INSERT INTO user_servers (discord_user_id, guild_id, guild_name) VALUES ($1,'ws-mine','mine')`, memberID)
	tx.QueryRow(`INSERT INTO tasks (platform, task_type, url, delay, enabled) VALUES ('shopify','search','https://wsmine.myshopify.com',0,true) RETURNING id`).Scan(&mineTask)
	tx.QueryRow(`INSERT INTO tasks (platform, task_type, url, delay, enabled) VALUES ('shopify','search','https://wsother.myshopify.com',0,true) RETURNING id`).Scan(&otherTask)
	tx.Exec(`INSERT INTO task_subscriptions (task_id, channel_id, mode, guild_id) VALUES ($1,'c1','new','ws-mine')`, mineTask)
	tx.Exec(`INSERT INTO task_subscriptions (task_id, channel_id, mode, guild_id) VALUES ($1,'c2','new','ws-other')`, otherTask)

	member := context.WithValue(context.Background(), userContextKey, database.DiscordUser{ID: memberID, Role: "user"})
	admin := context.WithValue(context.Background(), userContextKey, database.DiscordUser{ID: 999, Role: "admin"})

	if !s.eventVisible(member, mineTask) {
		t.Error("member must see events from their own server's tasks")
	}
	if s.eventVisible(member, otherTask) {
		t.Error("member must not see events from another server's tasks")
	}
	if !s.eventVisible(admin, otherTask) {
		t.Error("admin must see every event")
	}
}
