package app

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/templ"
	"seesharpsi/kritui/tools"
)

func imageGenerationEndpoints(providerEndpoint string) (generation, edit string, err error) {
	parsed, err := url.Parse(strings.TrimSpace(providerEndpoint))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", "", fmt.Errorf("image generation endpoint must be an absolute HTTP or HTTPS URL")
	}
	if parsed.Fragment != "" {
		return "", "", fmt.Errorf("image generation endpoint must not contain a fragment")
	}
	path := strings.TrimRight(parsed.Path, "/")
	for _, suffix := range []string{"/chat/completions", "/chat/messages", "/responses", "/messages"} {
		if strings.HasSuffix(path, suffix) {
			path = strings.TrimSuffix(path, suffix)
			break
		}
	}
	base := strings.TrimRight(path, "/")
	parsed.Path = base + "/images/generations"
	parsed.RawPath = ""
	generation = parsed.String()
	parsed.Path = base + "/images/edits"
	edit = parsed.String()
	return generation, edit, nil
}

var (
	imagegenAttachmentReference = regexp.MustCompile(`^/chats/([1-9][0-9]*)/messages/([1-9][0-9]*)/attachments/([0-9]+)$`)
	imagegenGeneratedReference  = regexp.MustCompile(`^/chats/([1-9][0-9]*)/generated-images/([1-9][0-9]*)$`)
)

func loadImagegenInput(ctx context.Context, database *sql.DB, chatID int64, reference string) (tools.GeneratedImage, error) {
	reference = strings.TrimSpace(reference)
	if matches := imagegenAttachmentReference.FindStringSubmatch(reference); matches != nil {
		referenceChatID, _ := strconv.ParseInt(matches[1], 10, 64)
		if referenceChatID != chatID {
			return tools.GeneratedImage{}, fmt.Errorf("attachment is not in this chat")
		}
		messageID, _ := strconv.ParseInt(matches[2], 10, 64)
		position, _ := strconv.Atoi(matches[3])
		attachment, err := kritui_db.GetMessageAttachment(ctx, database, chatID, messageID, position)
		if err != nil {
			return tools.GeneratedImage{}, err
		}
		if !strings.HasPrefix(attachment.MediaType, "image/") {
			return tools.GeneratedImage{}, fmt.Errorf("attachment %q is not an image", attachment.Filename)
		}
		return tools.GeneratedImage{Data: attachment.Data, MediaType: attachment.MediaType, Width: attachment.Width, Height: attachment.Height}, nil
	}
	if matches := imagegenGeneratedReference.FindStringSubmatch(reference); matches != nil {
		referenceChatID, _ := strconv.ParseInt(matches[1], 10, 64)
		if referenceChatID != chatID {
			return tools.GeneratedImage{}, fmt.Errorf("generated image is not in this chat")
		}
		imageID, _ := strconv.ParseInt(matches[2], 10, 64)
		image, err := kritui_db.GetGeneratedImage(ctx, database, chatID, imageID)
		if err != nil {
			return tools.GeneratedImage{}, err
		}
		return tools.GeneratedImage{Data: image.Data, MediaType: image.MediaType, Width: image.Width, Height: image.Height}, nil
	}
	return tools.GeneratedImage{}, fmt.Errorf("unsupported attachment URL")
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
	endpoint, editEndpoint, err := imageGenerationEndpoints(provider.Endpoint)
	if err != nil {
		return nil, err
	}
	return &tools.ImageGenerationTool{
		Endpoint:     endpoint,
		EditEndpoint: editEndpoint,
		APIKey:       provider.APIKey,
		Model:        model,
		LoadImage: func(loadContext context.Context, reference string) (tools.GeneratedImage, error) {
			return loadImagegenInput(loadContext, database, chatID, reference)
		},
		SaveImage: func(saveContext context.Context, image tools.GeneratedImage) (string, error) {
			if chatID <= 0 {
				return "", fmt.Errorf("image generation requires a chat")
			}
			id, err := kritui_db.SaveGeneratedImage(saveContext, database, chatID, tools.ToolCallID(saveContext), image.MediaType, image.Width, image.Height, image.Data)
			if err != nil {
				return "", err
			}
			return templates.GeneratedImageURL(strconv.FormatInt(chatID, 10), id), nil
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
