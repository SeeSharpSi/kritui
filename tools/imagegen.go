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
	"mime/multipart"
	"net/http"
	"net/textproto"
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

	imageGenerationDescription = `Generate or edit an image from a text prompt using the configured image generation model.
Provide an optional input image as an HTTP(S) URL, data URL, or chat attachment URL from the Image attachments section of the system context.
Use this tool when the user asks for an image, image edit, illustration, icon, diagram, or other visual asset.`
	imageGenerationParameters = `{
  "type": "object",
  "properties": {
    "prompt": {
      "type": "string",
      "description": "Detailed description of the image to generate or the edit to apply"
    },
    "image": {
      "type": "string",
      "description": "Optional input image to edit or use as a reference: an HTTP(S) URL, data:image/... URL, or /chats/... attachment or generated-image URL from the conversation"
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
// passes validated image bytes to SaveImage.
type ImageGenerationTool struct {
	Endpoint     string
	EditEndpoint string
	APIKey       string
	Model        string
	HTTPClient   *http.Client
	LoadImage    func(context.Context, string) (GeneratedImage, error)
	SaveImage    func(context.Context, GeneratedImage) (string, error)
}

// Definition describes imagegen to an LLM.
func (ImageGenerationTool) Definition() Definition {
	return Definition{
		Name:        ImageGenerationToolName,
		Description: imageGenerationDescription,
		Parameters:  json.RawMessage(imageGenerationParameters),
	}
}

// Execute validates arguments, generates or edits one image, and persists it
// through SaveImage. It never returns image bytes to the model.
func (t ImageGenerationTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	params, err := parseImageGenerationArguments(arguments)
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

	var input *GeneratedImage
	if params.image != "" {
		loaded, err := t.loadInputImage(requestContext, client, params.image)
		if err != nil {
			return "", err
		}
		input = &loaded
	}
	request, err := t.buildRequest(requestContext, params.prompt, input)
	if err != nil {
		return "", err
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
	imageResult, err := decodeImageGenerationResponse(requestContext, client, body)
	if err != nil {
		return "", err
	}
	imageURL, err := t.SaveImage(ctx, imageResult)
	if err != nil {
		return "", fmt.Errorf("imagegen: save image: %w", err)
	}
	action := "generated"
	if input != nil {
		action = "edited"
	}
	if strings.TrimSpace(imageURL) != "" {
		return fmt.Sprintf("Image %s successfully with %s and displayed in the chat. Image URL: %s. Pass this URL as the image argument to edit or reference it later. Briefly describe the image for the user without repeating the prompt verbatim.", action, t.Model, imageURL), nil
	}
	return fmt.Sprintf("Image %s successfully with %s and displayed in the chat. Briefly describe the image for the user without repeating the prompt verbatim.", action, t.Model), nil
}

func (t ImageGenerationTool) loadInputImage(ctx context.Context, client *http.Client, reference string) (GeneratedImage, error) {
	reference = strings.TrimSpace(reference)
	if strings.HasPrefix(strings.ToLower(reference), "data:") {
		return decodeImageDataURL(reference)
	}
	parsed, err := url.Parse(reference)
	if err != nil {
		return GeneratedImage{}, errors.New("imagegen: invalid input image reference")
	}
	if parsed.Scheme == "http" || parsed.Scheme == "https" {
		data, err := fetchImageBytes(ctx, client, reference)
		if err != nil {
			return GeneratedImage{}, err
		}
		return inspectGeneratedImage(data)
	}
	if parsed.Scheme == "" && strings.HasPrefix(parsed.Path, "/") && t.LoadImage != nil {
		image, err := t.LoadImage(ctx, reference)
		if err != nil {
			return GeneratedImage{}, fmt.Errorf("imagegen: load input image: %w", err)
		}
		return inspectGeneratedImage(image.Data)
	}
	return GeneratedImage{}, errors.New("imagegen: input image must be an HTTP(S) URL, data URL, or conversation attachment URL")
}

func (t ImageGenerationTool) buildRequest(ctx context.Context, prompt string, input *GeneratedImage) (*http.Request, error) {
	if input == nil {
		payload, err := json.Marshal(struct {
			Model  string `json:"model"`
			Prompt string `json:"prompt"`
			N      int    `json:"n"`
		}{Model: t.Model, Prompt: prompt, N: 1})
		if err != nil {
			return nil, fmt.Errorf("imagegen: encode request: %w", err)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, t.Endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, fmt.Errorf("imagegen: create request: %w", err)
		}
		request.Header.Set("Content-Type", "application/json")
		return t.applyHeaders(request), nil
	}

	editEndpoint := strings.TrimSpace(t.EditEndpoint)
	if editEndpoint == "" {
		var err error
		editEndpoint, err = deriveImageEditEndpoint(t.Endpoint)
		if err != nil {
			return nil, err
		}
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for name, value := range map[string]string{"model": t.Model, "prompt": prompt, "n": "1"} {
		if err := writer.WriteField(name, value); err != nil {
			return nil, fmt.Errorf("imagegen: encode edit request: %w", err)
		}
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image"; filename="input%s"`, imageExtension(input.MediaType)))
	header.Set("Content-Type", input.MediaType)
	part, err := writer.CreatePart(header)
	if err != nil {
		return nil, fmt.Errorf("imagegen: encode edit image: %w", err)
	}
	if _, err := part.Write(input.Data); err != nil {
		return nil, fmt.Errorf("imagegen: encode edit image: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("imagegen: encode edit request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, editEndpoint, &body)
	if err != nil {
		return nil, fmt.Errorf("imagegen: create edit request: %w", err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	return t.applyHeaders(request), nil
}

func (t ImageGenerationTool) applyHeaders(request *http.Request) *http.Request {
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "kritui/1.0")
	if strings.TrimSpace(t.APIKey) != "" {
		request.Header.Set("Authorization", "Bearer "+t.APIKey)
	}
	return request
}

func deriveImageEditEndpoint(endpoint string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", errors.New("imagegen: invalid image edit endpoint")
	}
	path := strings.TrimRight(parsed.Path, "/")
	if strings.HasSuffix(path, "/images/generations") {
		path = strings.TrimSuffix(path, "/images/generations") + "/images/edits"
	} else {
		path += "/images/edits"
	}
	parsed.Path = path
	parsed.RawPath = ""
	return parsed.String(), nil
}

func imageExtension(mediaType string) string {
	switch mediaType {
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	default:
		return ".png"
	}
}

func decodeImageDataURL(value string) (GeneratedImage, error) {
	metadata, encoded, ok := strings.Cut(strings.TrimSpace(value)[len("data:"):], ",")
	if !ok || !strings.HasSuffix(strings.ToLower(metadata), ";base64") {
		return GeneratedImage{}, errors.New("imagegen: input data URL must be base64 encoded")
	}
	if len(encoded) > (imageGenerationMaxImageBytes*4/3)+1024 {
		return GeneratedImage{}, errors.New("imagegen: input image too large (exceeds 20MB limit)")
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return GeneratedImage{}, fmt.Errorf("imagegen: decode input data URL: %w", err)
	}
	return inspectGeneratedImage(data)
}

func decodeImageGenerationResponse(ctx context.Context, client *http.Client, body []byte) (GeneratedImage, error) {
	var result struct {
		Data []struct {
			B64JSON string `json:"b64_json"`
			URL     string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return GeneratedImage{}, fmt.Errorf("imagegen: decode response: %w", err)
	}
	if len(result.Data) == 0 {
		return GeneratedImage{}, errors.New("imagegen: provider returned no image")
	}
	var data []byte
	switch {
	case strings.TrimSpace(result.Data[0].B64JSON) != "":
		var err error
		data, err = base64.StdEncoding.DecodeString(strings.TrimSpace(result.Data[0].B64JSON))
		if err != nil {
			return GeneratedImage{}, fmt.Errorf("imagegen: decode image: %w", err)
		}
	case strings.TrimSpace(result.Data[0].URL) != "":
		var err error
		data, err = fetchImageBytes(ctx, client, result.Data[0].URL)
		if err != nil {
			return GeneratedImage{}, err
		}
	default:
		return GeneratedImage{}, errors.New("imagegen: provider returned no image")
	}
	return inspectGeneratedImage(data)
}

type imageGenerationArguments struct {
	prompt string
	image  string
}

func parseImageGenerationArguments(arguments json.RawMessage) (imageGenerationArguments, error) {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(arguments, &values); err != nil || values == nil {
		return imageGenerationArguments{}, errors.New("imagegen: arguments must be a JSON object")
	}
	for name := range values {
		if name != "prompt" && name != "image" {
			return imageGenerationArguments{}, fmt.Errorf("imagegen: unknown argument %q", name)
		}
	}
	var params imageGenerationArguments
	rawPrompt, exists := values["prompt"]
	if !exists || json.Unmarshal(rawPrompt, &params.prompt) != nil {
		return imageGenerationArguments{}, errors.New("imagegen: prompt must be a string")
	}
	params.prompt = strings.TrimSpace(params.prompt)
	if params.prompt == "" {
		return imageGenerationArguments{}, errors.New("imagegen: prompt must not be empty")
	}
	if len([]byte(params.prompt)) > imageGenerationMaxPrompt {
		return imageGenerationArguments{}, fmt.Errorf("imagegen: prompt must not exceed %d bytes", imageGenerationMaxPrompt)
	}
	if rawImage, exists := values["image"]; exists {
		if json.Unmarshal(rawImage, &params.image) != nil {
			return imageGenerationArguments{}, errors.New("imagegen: image must be a string")
		}
		params.image = strings.TrimSpace(params.image)
	}
	return params, nil
}

func fetchImageBytes(ctx context.Context, client *http.Client, address string) ([]byte, error) {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("imagegen: invalid image URL")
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
