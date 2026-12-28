package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	_ "golang.org/x/image/webp"
)

const (
	// ImageGenerationToolName is the capability and definition name used by the
	// optional image generation tool.
	ImageGenerationToolName = "imagegen"

	imageGenerationTimeout       = 2 * time.Minute
	imageGenerationMaxPrompt     = 32_000
	imageGenerationMaxImageBytes = 20 << 20
	imageGenerationMaxResponse   = 30 << 20

	imageGenerationDescription = `Generate an image from a text prompt using the configured image generation model.
Use this tool when the user asks for an image, illustration, icon, diagram, or other visual asset.`
	imageGenerationParameters = `{
  "type": "object",
  "properties": {
    "prompt": {
      "type": "string",
      "description": "Detailed description of the image to generate"
    }
  },
  "required": ["prompt"],
  "additionalProperties": false
}`
)

// GeneratedImage is a validated image returned by an image generation
// provider and ready for storage.
type GeneratedImage struct {
	Data      []byte
	MediaType string
	Width     int
	Height    int
}

// ImageGenerationTool calls an OpenAI-compatible image generation endpoint and
// passes the validated image bytes to SaveImage.
type ImageGenerationTool struct {
	Endpoint   string
	APIKey     string
	Model      string
	HTTPClient *http.Client
	SaveImage  func(context.Context, GeneratedImage) error
}

// Definition describes imagegen to an LLM.
func (ImageGenerationTool) Definition() Definition {
	return Definition{
		Name:        ImageGenerationToolName,
		Description: imageGenerationDescription,
		Parameters:  json.RawMessage(imageGenerationParameters),
	}
}

// Execute validates arguments, generates one image, and persists it through
// SaveImage. It never returns image bytes to the model.
func (t ImageGenerationTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	prompt, err := parseImageGenerationArguments(arguments)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(t.Endpoint) == "" || strings.TrimSpace(t.Model) == "" {
		return "", errors.New("imagegen: image generation model is not configured")
	}
	if t.SaveImage == nil {
		return "", errors.New("imagegen: image storage is not configured")
	}

	requestContext, cancel := context.WithTimeout(ctx, imageGenerationTimeout)
	defer cancel()
	client := t.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}

	payload, err := json.Marshal(struct {
		Model  string `json:"model"`
		Prompt string `json:"prompt"`
		N      int    `json:"n"`
	}{Model: t.Model, Prompt: prompt, N: 1})
	if err != nil {
		return "", fmt.Errorf("imagegen: encode request: %w", err)
	}
	request, err := http.NewRequestWithContext(requestContext, http.MethodPost, t.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("imagegen: create request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "kritui/1.0")
	if strings.TrimSpace(t.APIKey) != "" {
		request.Header.Set("Authorization", "Bearer "+t.APIKey)
	}
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(requestContext.Err(), context.DeadlineExceeded) {
			return "", errors.New("imagegen: request timed out")
		}
		return "", fmt.Errorf("imagegen: send request: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		message := strings.TrimSpace(string(body))
		if message == "" {
			message = response.Status
		}
		return "", fmt.Errorf("imagegen: provider returned HTTP %s: %s", response.Status, message)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, imageGenerationMaxResponse+1))
	if err != nil {
		return "", fmt.Errorf("imagegen: read response: %w", err)
	}
	if len(body) > imageGenerationMaxResponse {
		return "", errors.New("imagegen: response too large")
	}
	var result struct {
		Data []struct {
			B64JSON string `json:"b64_json"`
			URL     string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("imagegen: decode response: %w", err)
	}
	if len(result.Data) == 0 {
		return "", errors.New("imagegen: provider returned no image")
	}
	var data []byte
	switch {
	case strings.TrimSpace(result.Data[0].B64JSON) != "":
		data, err = base64.StdEncoding.DecodeString(strings.TrimSpace(result.Data[0].B64JSON))
		if err != nil {
			return "", fmt.Errorf("imagegen: decode image: %w", err)
		}
	case strings.TrimSpace(result.Data[0].URL) != "":
		data, err = fetchGeneratedImage(requestContext, client, result.Data[0].URL)
		if err != nil {
			return "", err
		}
	default:
		return "", errors.New("imagegen: provider returned no image")
	}
	imageResult, err := inspectGeneratedImage(data)
	if err != nil {
		return "", err
	}
	if err := t.SaveImage(ctx, imageResult); err != nil {
		return "", fmt.Errorf("imagegen: save image: %w", err)
	}
	return fmt.Sprintf("Image generated successfully with %s and displayed in the chat. Briefly describe the image for the user without repeating the prompt verbatim.", t.Model), nil
}

func parseImageGenerationArguments(arguments json.RawMessage) (string, error) {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(arguments, &values); err != nil || values == nil {
		return "", errors.New("imagegen: arguments must be a JSON object")
	}
	for name := range values {
		if name != "prompt" {
			return "", fmt.Errorf("imagegen: unknown argument %q", name)
		}
	}
	rawPrompt, exists := values["prompt"]
	var prompt string
	if !exists || json.Unmarshal(rawPrompt, &prompt) != nil {
		return "", errors.New("imagegen: prompt must be a string")
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "", errors.New("imagegen: prompt must not be empty")
	}
	if len([]byte(prompt)) > imageGenerationMaxPrompt {
		return "", fmt.Errorf("imagegen: prompt must not exceed %d bytes", imageGenerationMaxPrompt)
	}
	return prompt, nil
}

func fetchGeneratedImage(ctx context.Context, client *http.Client, address string) ([]byte, error) {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("imagegen: provider returned an invalid image URL")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("imagegen: create image request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("imagegen: fetch image: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("imagegen: image download returned HTTP %s", response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, imageGenerationMaxImageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("imagegen: read image: %w", err)
	}
	if len(data) > imageGenerationMaxImageBytes {
		return nil, errors.New("imagegen: image too large (exceeds 20MB limit)")
	}
	return data, nil
}

func inspectGeneratedImage(data []byte) (GeneratedImage, error) {
	if len(data) == 0 {
		return GeneratedImage{}, errors.New("imagegen: provider returned no image")
	}
	if len(data) > imageGenerationMaxImageBytes {
		return GeneratedImage{}, errors.New("imagegen: image too large (exceeds 20MB limit)")
	}
	mediaType := http.DetectContentType(data)
	mediaType, _, _ = mime.ParseMediaType(mediaType)
	switch mediaType {
	case "image/png", "image/jpeg", "image/webp":
	default:
		return GeneratedImage{}, fmt.Errorf("imagegen: unsupported image type %q", mediaType)
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return GeneratedImage{}, fmt.Errorf("imagegen: decode image: %w", err)
	}
	if config.Width <= 0 || config.Height <= 0 {
		return GeneratedImage{}, errors.New("imagegen: image has invalid dimensions")
	}
	return GeneratedImage{
		Data:      append([]byte(nil), data...),
		MediaType: mediaType,
		Width:     config.Width,
		Height:    config.Height,
	}, nil
}
