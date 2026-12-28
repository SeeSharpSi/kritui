package app

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/tools"
)

func imageGenerationEndpoint(providerEndpoint string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(providerEndpoint))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("image generation endpoint must be an absolute HTTP or HTTPS URL")
	}
	if parsed.Fragment != "" {
		return "", fmt.Errorf("image generation endpoint must not contain a fragment")
	}
	path := strings.TrimRight(parsed.Path, "/")
	for _, suffix := range []string{"/chat/completions", "/chat/messages", "/responses", "/messages"} {
		if strings.HasSuffix(path, suffix) {
			path = strings.TrimSuffix(path, suffix)
			break
		}
	}
	parsed.Path = strings.TrimRight(path, "/") + "/images/generations"
	parsed.RawPath = ""
	return parsed.String(), nil
}

func newImageGenerationTool(ctx context.Context, database *sql.DB, settings kritui_db.ImageGenerationSettings, chatID int64) (*tools.ImageGenerationTool, error) {
	model := strings.TrimSpace(settings.Model)
	if model == "" {
		return nil, nil
	}
	provider, err := resolveProviderConfig(ctx, database, settings.ProviderID)
	if err != nil {
		return nil, fmt.Errorf("resolve image generation provider: %w", err)
	}
	endpoint, err := imageGenerationEndpoint(provider.Endpoint)
	if err != nil {
		return nil, err
	}
	return &tools.ImageGenerationTool{
		Endpoint: endpoint,
		APIKey:   provider.APIKey,
		Model:    model,
		SaveImage: func(saveContext context.Context, image tools.GeneratedImage) error {
			if chatID <= 0 {
				return fmt.Errorf("image generation requires a chat")
			}
			_, err := kritui_db.SaveGeneratedImage(saveContext, database, chatID, tools.ToolCallID(saveContext), image.MediaType, image.Width, image.Height, image.Data)
			return err
		},
	}, nil
}

func registryWithImageGeneration(ctx context.Context, database *sql.DB, base *tools.Registry, settings kritui_db.ImageGenerationSettings, chatID int64) (*tools.Registry, error) {
	if base == nil || base.HasCapability(tools.ImageGenerationToolName) || strings.TrimSpace(settings.Model) == "" {
		return base, nil
	}
	tool, err := newImageGenerationTool(ctx, database, settings, chatID)
	if err != nil {
		return base, err
	}
	if tool == nil {
		return base, nil
	}
	return base.With(tool)
}

func accountToolRegistry(ctx context.Context, database *sql.DB, base *tools.Registry, chatID int64) (*tools.Registry, error) {
	if base == nil || base.HasCapability(tools.ImageGenerationToolName) {
		return base, nil
	}
	settings, err := kritui_db.GetImageGenerationSettings(ctx, database)
	if err != nil {
		return base, err
	}
	registry, err := registryWithImageGeneration(ctx, database, base, settings, chatID)
	if err != nil {
		log.Printf("configure image generation tool: %v", err)
		return base, nil
	}
	return registry, nil
}

func imageGenerationSettingsFromRequest(r *http.Request, entries []providerEntry, defaultProvider int64) (kritui_db.ImageGenerationSettingsUpdate, bool) {
	if r.FormValue("image_generation_form") != "1" {
		if _, ok := r.Form["image_generation_model"]; !ok {
			return kritui_db.ImageGenerationSettingsUpdate{}, false
		}
	}
	value := strings.TrimSpace(r.FormValue("image_generation_model"))
	providerID, model := parseModelSelection(value)
	if value != "" && providerID == 0 {
		if submitted := strings.TrimSpace(r.FormValue("image_generation_provider")); submitted != "" {
			if id, err := strconv.ParseInt(submitted, 10, 64); err == nil {
				providerID = id
			}
		}
	}
	if model == "" {
		providerID = 0
	} else {
		providerID = selectionProviderID(entries, providerID, defaultProvider)
		if providerID < 0 {
			providerID = 0
		}
	}
	return kritui_db.ImageGenerationSettingsUpdate{Model: model, ProviderID: providerID}, true
}
