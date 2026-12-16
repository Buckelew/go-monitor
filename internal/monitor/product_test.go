package monitor

import "testing"

func TestParseProductPage(t *testing.T) {
	tests := []struct {
		name     string
		platform Platform
		url      string
		store    string
		slug     string
		wantErr  bool
	}{
		{"shopify product", Shopify, "https://shop.example.com/products/blue-tee", "https://shop.example.com", "blue-tee", false},
		{"shopify under a collection", Shopify, "https://emekstudios.com/collections/studio-release/products/angine-de-poitrine-hieroglyphs?variant=1", "https://emekstudios.com", "angine-de-poitrine-hieroglyphs", false},
		{"host is lowercased", Shopify, "https://Shop.Example.com/products/x/", "https://shop.example.com", "x", false},
		{"slug follows the last marker", Shopify, "https://x.com/collections/products/products/tee", "https://x.com", "tee", false},
		{"uppercase handle lowercased", Shopify, "https://x.com/products/Blue-Tee", "https://x.com", "blue-tee", false},
		{"bigcartel product", Bigcartel, "https://maxloeffler.bigcartel.com/product/foil-print", "https://maxloeffler.bigcartel.com", "foil-print", false},
		{"store page is not a product", Shopify, "https://shop.example.com/collections/all", "", "", true},
		{"products with no handle", Shopify, "https://shop.example.com/products/", "", "", true},
		{"squarespace unsupported", Squarespace, "https://x.com/store/p/thing", "", "", true},
		{"not a URL", Shopify, "blue-tee", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseProductPage(tt.platform, tt.url)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("want error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.StoreURL != tt.store || got.Slug != tt.slug || got.Platform != tt.platform {
				t.Fatalf("got %+v, want store %q slug %q", got, tt.store, tt.slug)
			}
		})
	}
}

func TestItemURLMatchesScrapers(t *testing.T) {
	// Must stay byte-for-byte what the scrapers record, or a subscription
	// points at an item the store task never updates.
	if got := ItemURL(Shopify, "https://x.com", "tee"); got != "https://x.com/products/tee" {
		t.Errorf("shopify: %q", got)
	}
	if got := ItemURL(Shopify, "https://x.com/", "tee"); got != "https://x.com//products/tee" {
		t.Errorf("shopify keeps the task URL as is: %q", got)
	}
	if got := ItemURL(Bigcartel, "https://a.bigcartel.com/", "print"); got != "https://a.bigcartel.com/product/print" {
		t.Errorf("bigcartel: %q", got)
	}
	if got := ItemURL(Shopify, "https://x.com", "tee™"); got != "https://x.com/products/tee" {
		t.Errorf("non-ASCII stripped like scrapers do: %q", got)
	}
}

func TestSameStore(t *testing.T) {
	tests := []struct {
		task, store string
		want        bool
	}{
		{"https://emekstudios.com", "https://emekstudios.com", true},
		{"https://emekstudios.com/", "https://emekstudios.com", true},
		{"https://www.thirdmanrecords.com", "https://thirdmanrecords.com", true},
		{"https://thirdmanrecords.com", "https://shop.thirdmanrecords.com", false},
		{"https://emekstudios.com/collections/x/products/y", "https://emekstudios.com", false},
		{"https://www.milestsang.com/shop", "https://www.milestsang.com", false},
	}
	for _, tt := range tests {
		if got := SameStore(tt.task, tt.store); got != tt.want {
			t.Errorf("SameStore(%q, %q) = %v, want %v", tt.task, tt.store, got, tt.want)
		}
	}
}
