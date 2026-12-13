package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"time"

	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
)

type providerCatalog struct {
	models           []string
	infos            map[string]llm.ModelInfo
	refresh, expires time.Time
	loading          chan struct{}
}

var catalogs = struct {
	sync.Mutex
	items map[[32]byte]*providerCatalog
}{items: make(map[[32]byte]*providerCatalog)}

func catalogKey(ctx context.Context, p providerEntry) [32]byte {
	return sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%q:%q:%q", kritui_db.UserID(ctx), p.ID, p.Name, p.Endpoint, p.APIKey)))
}

// Published slices and maps are immutable. A canceled waiter cannot cancel
// discovery for other tabs. Each fetch has its own bounded deadline.
func providerModels(ctx context.Context, p providerEntry, session string) ([]string, map[string]llm.ModelInfo) {
	key := catalogKey(ctx, p)
	for {
		catalogs.Lock()
		now := time.Now()
		e := catalogs.items[key]
		if e == nil {
			for k, v := range catalogs.items {
				if v.loading == nil && (!now.Before(v.expires) || len(catalogs.items) >= 256) {
					delete(catalogs.items, k)
				}
			}
			e = &providerCatalog{}
			catalogs.items[key] = e
		}
		if e.loading == nil && !now.Before(e.refresh) {
			e.loading = make(chan struct{})
			go refreshProviderModels(context.WithoutCancel(ctx), p, session, e)
		}
		done := e.loading
		if now.Before(e.expires) || done == nil {
			models, infos := e.models, e.infos
			catalogs.Unlock()
			return models, infos
		}
		catalogs.Unlock()
		select {
		case <-ctx.Done():
			return nil, nil
		case <-done:
		}
	}
}

func refreshProviderModels(ctx context.Context, p providerEntry, session string, e *providerCatalog) {
	ctx, cancel := context.WithTimeout(ctx, providerListTimeout)
	defer cancel()
	var infos []llm.ModelInfo
	client, err := llm.New(p.APIKey, "models", p.Endpoint, llm.ClientOptions{SessionID: session, ModelsTimeout: providerListTimeout})
	if err == nil {
		infos, err = client.ModelInfos(ctx)
	}
	models := make([]string, 0, len(infos))
	metadata := make(map[string]llm.ModelInfo)
	for _, info := range infos {
		models = append(models, info.ID)
		metadata[info.ID] = info
	}
	catalogs.Lock()
	defer catalogs.Unlock()
	now := time.Now()
	if err == nil && len(models) > 0 {
		e.models, e.infos = models, metadata
		e.refresh, e.expires = now.Add(5*time.Minute), now.Add(time.Hour)
	} else {
		e.refresh = now.Add(30 * time.Second)
		if !now.Before(e.expires) {
			e.models, e.infos = nil, nil
			e.expires = e.refresh
		} else if e.refresh.After(e.expires) {
			e.refresh = e.expires
		}
	}
	close(e.loading)
	e.loading = nil
}
