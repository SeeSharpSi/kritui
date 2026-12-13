package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
)

func rememberContextWindow(provider providerEntry, model string, window int) {
	catalogs.Lock()
	defer catalogs.Unlock()
	catalogs.items[catalogKey(context.Background(), provider)] = &providerCatalog{infos: map[string]llm.ModelInfo{model: {ID: model, ContextWindow: window}}, refresh: time.Now().Add(time.Hour), expires: time.Now().Add(time.Hour)}
}

func TestCatalogCoalescingAndIsolation(t *testing.T) {
	var hits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"data":[{"id":"test","context_window":4096}]}`)
	}))
	defer s.Close()
	p := providerEntry{ID: 1, Endpoint: s.URL + "/v1/chat/completions", APIKey: "first"}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if m, _ := listProviderModels(t.Context(), p, ""); len(m) != 1 || m[0] != "test" {
				t.Errorf("models %v", m)
			}
		})
	}
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("upstream calls %d", hits.Load())
	}
	listProviderModels(kritui_db.WithUser(t.Context(), 2), p, "")
	p.APIKey = "second"
	listProviderModels(t.Context(), p, "")
	if hits.Load() != 3 {
		t.Fatalf("shared across account or credential change: %d", hits.Load())
	}
}

func TestCatalogStaleRefreshFailure(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			fmt.Fprint(w, `{"data":[{"id":"live","context_window":4096}]}`)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer s.Close()
	p := providerEntry{ID: 1, Endpoint: s.URL + "/v1/chat/completions", APIKey: "test"}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	providerModels(ctx, p, "")
	catalogs.Lock()
	e := catalogs.items[catalogKey(ctx, p)]
	e.refresh = time.Now().Add(-time.Second)
	catalogs.Unlock()
	m, infos := providerModels(ctx, p, "")
	catalogs.Lock()
	done := e.loading
	catalogs.Unlock()
	close(release)
	if ctx.Err() != nil || len(m) != 1 || infos["live"].ContextWindow != 4096 || done == nil {
		t.Fatal("stale discovery blocked")
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("refresh did not finish")
	}
	m, _ = providerModels(ctx, p, "")
	if len(m) != 1 || m[0] != "live" || hits.Load() != 2 {
		t.Fatal("refresh failure lost catalog or immediately retried")
	}
}
