package monitor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestItemJSONHidesWhereItWasRead(t *testing.T) {
	b, err := json.Marshal(ItemEvent{Type: EventRestock, Item: Item{
		URL: "https://x.com/products/tee", Title: "Tee", ProxyIP: "161.77.1.2",
		Page: 3, Cache: "HIT", FetchedAt: time.Now(), UpdatedAt: time.Now(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	out := string(b)
	for _, leak := range []string{"161.77.1.2", "ProxyIP", "FetchedAt", "Cache"} {
		if strings.Contains(out, leak) {
			t.Errorf("event JSON leaks %q: %s", leak, out)
		}
	}
	if !strings.Contains(out, "Tee") {
		t.Errorf("event JSON lost the item: %s", out)
	}
}
