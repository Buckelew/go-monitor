package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	gojson "github.com/goccy/go-json"

	"github.com/buckelew/go-monitor/internal/database"
	"github.com/buckelew/go-monitor/internal/httpclient"
)

type Scraper interface {
	FetchProducts(ctx context.Context) (*FetchResult, error)
	Platform() Platform
}

// ScraperWithClient is implemented by scrapers that expose their HTTP client
// for proxy hot-swapping.
type ScraperWithClient interface {
	Scraper
	Client() *httpclient.Client
}

type SearchTask struct {
	id            int32
	url           string
	platform      Platform
	scraper       Scraper
	isEnabled     bool
	queries       *database.Queries
	proxyListID   sql.NullInt32
	registry      *httpclient.ProxyRegistry
	proxyVersion  int64
	configVersion int64 // last-seen registry config version
	passwordPage  bool
	seenSuccess   bool // true after first successful (non-password) fetch
}

func (s *SearchTask) ID() int32          { return s.id }
func (s *SearchTask) Platform() Platform { return s.scraper.Platform() }
func (s *SearchTask) Type() TaskType     { return Search }
func (s *SearchTask) IsEnabled() bool    { return s.isEnabled }

func (s *SearchTask) Run(ctx context.Context) (*TaskResult, error) {
	s.maybeRefreshProxies(ctx)

	fetched, err := s.scraper.FetchProducts(ctx)
	if errors.Is(err, ErrPasswordPage) {
		var events []ItemEvent
		if !s.passwordPage {
			s.passwordPage = true
			log.Printf("[task %d] password page up: %s", s.id, s.url)
			if s.seenSuccess {
				events = append(events, ItemEvent{
					Type: EventPasswordUp,
					Item: Item{URL: s.url, Title: "Password page up"},
				})
			}
		}
		return &TaskResult{Success: true, Events: events}, nil
	}
	if err != nil {
		return nil, err
	}

	s.seenSuccess = true
	meta := fetched.Meta
	var events []ItemEvent

	// Password came down
	if s.passwordPage {
		s.passwordPage = false
		log.Printf("[task %d] password page down: %s", s.id, s.url)
		events = append(events, ItemEvent{
			Type: EventPasswordDown,
			Item: Item{URL: s.url, Title: "Password page down"},
		})
	}
	// Pre-fetch all known items for this task in one query (no Data column).
	// This replaces N per-item GetItemByTaskAndURL calls with 1 bulk query,
	// eliminating ~1000 DB round trips per cycle for large stores.
	summaries, err := s.queries.GetItemSummariesByTask(ctx, s.id)
	if err != nil {
		return nil, fmt.Errorf("failed to pre-fetch item summaries: %w", err)
	}
	knownItems := make(map[string]database.GetItemSummariesByTaskRow, len(summaries))
	for _, row := range summaries {
		knownItems[row.Url] = row
	}

	scrapedURLs := make(map[string]bool, len(fetched.Items))
	for i, item := range fetched.Items {
		scrapedURLs[item.URL] = true

		existing, found := knownItems[item.URL]

		if !found {
			// New product — insert it
			created, err := s.queries.UpsertItem(ctx, database.UpsertItemParams{
				TaskID:   s.id,
				Url:      item.URL,
				Platform: string(s.Platform()),
				Data:     item.Data,
				InStock:  item.InStock,
			})
			if err != nil {
				log.Printf("[task %d] failed to insert item %s: %v", s.id, item.URL, err)
				fetched.Items[i].Data = nil
				continue
			}

			events = append(events, ItemEvent{Type: EventNewProduct, Item: item, ItemID: created.ID})
			s.insertEvent(ctx, created.ID, json.RawMessage("{}"), item.Data)
			fetched.Items[i].Data = nil
			continue
		}

		// Track whether we need to persist the new data for this item.
		// Only update when something meaningful changed (event or stock change),
		// avoiding expensive per-item JSONB writes on every cycle.
		needsDataUpdate := false

		// Un-delist if it was previously delisted (product reappeared). A
		// restock subscription's placeholder (no data yet) appearing for the
		// first time is a new product. Otherwise it is a restock only if it
		// came back in stock; one that reappears sold out alerts later, when
		// it goes in stock.
		if existing.Delisted {
			if err := s.queries.UndelistItem(ctx, existing.ID); err != nil {
				log.Printf("[task %d] failed to un-delist item %s: %v", s.id, item.URL, err)
			}
			prevData := s.getItemData(ctx, existing.ID)
			switch {
			case isPlaceholderData(prevData):
				events = append(events, ItemEvent{Type: EventNewProduct, Item: item, ItemID: existing.ID})
				s.insertEvent(ctx, existing.ID, prevData, item.Data)
			case item.InStock:
				events = append(events, ItemEvent{Type: EventRestock, Item: item, ItemID: existing.ID})
				s.insertEvent(ctx, existing.ID, prevData, item.Data)
			}
			needsDataUpdate = true
		}

		// Check for restock (OOS → IS)
		if !existing.Delisted && !existing.InStock && item.InStock {
			prevData := s.getItemData(ctx, existing.ID)
			events = append(events, ItemEvent{Type: EventRestock, Item: item, ItemID: existing.ID})
			s.insertEvent(ctx, existing.ID, prevData, withSource(item))
			needsDataUpdate = true
		}

		// Record a sellout too (no alert), so a later restock alert can be
		// checked: when it read sold out, on which page, through which proxy.
		if !existing.Delisted && existing.InStock && !item.InStock {
			s.insertEvent(ctx, existing.ID, s.getItemData(ctx, existing.ID), withSource(item))
		}

		// Update in_stock if changed
		if existing.InStock != item.InStock {
			if err := s.queries.UpdateItemInStock(ctx, database.UpdateItemInStockParams{
				ID:      existing.ID,
				InStock: item.InStock,
			}); err != nil {
				log.Printf("[task %d] failed to update in_stock for %s: %v", s.id, item.URL, err)
			}
			needsDataUpdate = true
		}

		// Only write data to DB when something changed — eliminates thousands
		// of expensive JSONB writes per cycle for unchanged items.
		if needsDataUpdate {
			s.queries.UpdateItemData(ctx, database.UpdateItemDataParams{
				ID:   existing.ID,
				Data: item.Data,
			})
		}

		fetched.Items[i].Data = nil
	}

	// Delisting detection: any known active item not in the scraped set
	for url, row := range knownItems {
		if row.Delisted || scrapedURLs[url] {
			continue
		}
		if err := s.queries.MarkItemDelisted(ctx, row.ID); err != nil {
			log.Printf("[task %d] failed to mark item %s delisted: %v", s.id, url, err)
			continue
		}
		prevData := s.getItemData(ctx, row.ID)
		title, imageURL := extractItemInfo(prevData)
		events = append(events, ItemEvent{
			Type:   EventDelisted,
			Item:   Item{URL: url, Title: title, ImageURL: imageURL, Data: prevData},
			ItemID: row.ID,
		})
		s.insertEvent(ctx, row.ID, prevData, json.RawMessage(`{"delisted": true}`))
	}

	return &TaskResult{Success: true, Events: events, Meta: &meta}, nil
}

// withSource returns the item's data with a "_seen" field saying when and
// where this copy was read, for the event history.
func withSource(item Item) json.RawMessage {
	var data map[string]any
	if err := json.Unmarshal(item.Data, &data); err != nil || data == nil {
		data = map[string]any{}
	}
	seen := map[string]any{
		"at":       time.Now().UTC().Format(time.RFC3339Nano),
		"page":     item.Page,
		"proxy_ip": item.ProxyIP,
	}
	if !item.FetchedAt.IsZero() {
		seen["fetched_at"] = item.FetchedAt.UTC().Format(time.RFC3339Nano)
	}
	if !item.UpdatedAt.IsZero() {
		seen["updated_at"] = item.UpdatedAt.UTC().Format(time.RFC3339)
	}
	if item.Cache != "" {
		seen["cache"] = item.Cache
	}
	data["_seen"] = seen
	out, err := json.Marshal(data)
	if err != nil {
		return item.Data
	}
	return out
}

// isPlaceholderData reports whether item data is the empty object a restock
// subscription's placeholder starts with (see GetOrCreateProductItem).
func isPlaceholderData(data json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(data))
	return trimmed == "" || trimmed == "{}"
}

func (s *SearchTask) getItemData(ctx context.Context, itemID int32) json.RawMessage {
	data, err := s.queries.GetItemDataByID(ctx, itemID)
	if err != nil {
		log.Printf("[task %d] failed to fetch item data for %d: %v", s.id, itemID, err)
		return json.RawMessage("{}")
	}
	return data
}

func (s *SearchTask) insertEvent(ctx context.Context, itemID int32, prevState, newState json.RawMessage) {
	_, err := s.queries.InsertItemEvent(ctx, database.InsertItemEventParams{
		ItemID:        itemID,
		PreviousState: prevState,
		NewState:      newState,
	})
	if err != nil {
		log.Printf("[task %d] failed to insert item event: %v", s.id, err)
	}
}

func (s *SearchTask) maybeRefreshProxies(ctx context.Context) {
	if s.registry == nil {
		return
	}

	// Check if platform→proxy-list mapping changed (proxy page edit).
	if cv := s.registry.ConfigVersion(); cv != s.configVersion {
		s.configVersion = cv
		s.reassignProxyList(ctx)
	}

	if !s.proxyListID.Valid {
		return
	}

	currentVersion := s.registry.Version(s.proxyListID.Int32)
	if currentVersion == s.proxyVersion {
		return
	}

	swc, ok := s.scraper.(ScraperWithClient)
	if !ok {
		return
	}

	dbProxies, err := s.queries.GetProxiesByListID(ctx, s.proxyListID.Int32)
	if err != nil {
		log.Printf("[task %d] failed to reload proxies: %v", s.id, err)
		return
	}

	var proxyURLs []string
	for _, p := range dbProxies {
		if p.Username.Valid && p.Username.String != "" {
			proxyURLs = append(proxyURLs, fmt.Sprintf("http://%s:%s@%s:%s", p.Username.String, p.Password.String, p.Host, p.Port))
		} else {
			proxyURLs = append(proxyURLs, fmt.Sprintf("http://%s:%s", p.Host, p.Port))
		}
	}

	if len(proxyURLs) > 0 {
		rotator := httpclient.NewProxyRotator(proxyURLs)
		rotator = s.registry.GetOrSetRotator(s.proxyListID.Int32, rotator)
		swc.Client().SetRotator(rotator)
	}

	s.proxyVersion = currentVersion
	log.Printf("[task %d] proxies refreshed (version %d)", s.id, currentVersion)
}

// reassignProxyList re-resolves this task's proxy list from the
// platform→proxy-list mapping. Called when the global config version changes.
func (s *SearchTask) reassignProxyList(ctx context.Context) {
	proxyList, err := s.queries.GetProxyListByPlatform(ctx, string(s.platform))
	if err != nil {
		// No proxy list for this platform — go direct.
		if s.proxyListID.Valid {
			log.Printf("[task %d] proxy list removed for %s, switching to direct", s.id, s.platform)
			s.proxyListID = sql.NullInt32{}
			s.proxyVersion = 0
			if swc, ok := s.scraper.(ScraperWithClient); ok {
				swc.Client().SetRotator(nil)
			}
		}
		return
	}

	newID := sql.NullInt32{Int32: proxyList.ID, Valid: true}
	if s.proxyListID == newID {
		return
	}

	log.Printf("[task %d] proxy list changed: %v → %d", s.id, s.proxyListID, proxyList.ID)
	s.proxyListID = newID
	s.proxyVersion = 0 // force proxy refresh on next check
}

// extractItemInfo extracts title and image URL from stored item data JSON.
// Handles all platform formats: Shopify (title, images[].src), BigCartel
// (name, images[].secure_url), Squarespace (title, assetUrl), Reddit (title, thumbnail).
func extractItemInfo(data json.RawMessage) (title, imageURL string) {
	if len(data) == 0 {
		return "", ""
	}
	var d struct {
		Title     string `json:"title"`
		Name      string `json:"name"`
		AssetURL  string `json:"assetUrl"`
		Thumbnail string `json:"thumbnail"`
		Images    []struct {
			Src       string `json:"src"`
			SecureURL string `json:"secure_url"`
		} `json:"images"`
	}
	if gojson.Unmarshal(data, &d) != nil {
		return "", ""
	}

	title = d.Title
	if title == "" {
		title = d.Name
	}

	if len(d.Images) > 0 {
		if d.Images[0].Src != "" {
			imageURL = d.Images[0].Src
		} else if d.Images[0].SecureURL != "" {
			imageURL = d.Images[0].SecureURL
		}
	}
	if imageURL == "" && d.AssetURL != "" {
		imageURL = d.AssetURL
	}
	if imageURL == "" && d.Thumbnail != "" &&
		d.Thumbnail != "self" && d.Thumbnail != "default" && d.Thumbnail != "nsfw" {
		imageURL = d.Thumbnail
	}

	return title, imageURL
}

func NewSearchTask(queries database.Queries, scraper Scraper, task database.Task, registry *httpclient.ProxyRegistry) *SearchTask {
	return &SearchTask{
		id:          task.ID,
		url:         task.Url,
		platform:    Platform(task.Platform),
		scraper:     scraper,
		isEnabled:   task.Enabled,
		queries:     &queries,
		proxyListID: task.ProxyListID,
		registry:    registry,
	}
}
