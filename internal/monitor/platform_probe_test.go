package monitor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProbeSquarespaceLargeHomePage(t *testing.T) {
	// The key Squarespace is recognised by comes after a big "mainContent"
	// string, past the 8 KB the old probe read.
	big := strings.Repeat("x", 50_000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && r.URL.Query().Get("format") != "" {
			fmt.Fprintf(w, `{"mainContent":"%s","website":{"id":"1"}}`, big)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	got, err := probeURL(context.Background(), srv.URL)
	if err != nil || got != Squarespace {
		t.Fatalf("probeURL = %q, %v; want squarespace", got, err)
	}
}

func TestProbeSquarespaceStoreUnderPath(t *testing.T) {
	// The home page is not Squarespace JSON, but the store page is.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/shop" && r.URL.Query().Get("format") != "":
			fmt.Fprint(w, `{"collection":{"id":"1"},"items":[]}`)
		case r.URL.Path == "/":
			fmt.Fprint(w, `<html>home</html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	got, err := probeURL(context.Background(), srv.URL+"/shop")
	if err != nil || got != Squarespace {
		t.Fatalf("probeURL = %q, %v; want squarespace", got, err)
	}
}

func TestProbeRejectsOtherJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			fmt.Fprint(w, `{"hello":"world"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	if got, err := probeURL(context.Background(), srv.URL); err == nil {
		t.Fatalf("probeURL = %q, want an error for a non-store site", got)
	}
}
