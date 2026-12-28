package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testGeneratedPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	img.Set(0, 0, color.RGBA{R: 255, G: 128, B: 32, A: 255})
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, img); err != nil {
		t.Fatalf("encode PNG: %v", err)
	}
	return buffer.Bytes()
}

func TestImageGenerationToolSavesReturnedImage(t *testing.T) {
	pngBytes := testGeneratedPNG(t, 3, 2)
	var gotRequest struct {
		Model  string `json:"model"`
		Prompt string `json:"prompt"`
		N      int    `json:"n"`
	}
	var authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/images/generations" {
			http.NotFound(w, r)
			return
		}
		authorization = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotRequest); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(pngBytes) + `"}]}`))
	}))
	defer server.Close()

	var saved GeneratedImage
	var savedCallID string
	tool := ImageGenerationTool{
		Endpoint: server.URL + "/v1/images/generations",
		APIKey:   "secret-key",
		Model:    "image-model",
		SaveImage: func(ctx context.Context, image GeneratedImage) error {
			saved = image
			savedCallID = ToolCallID(ctx)
			return nil
		},
	}
	ctx := WithToolCallID(context.Background(), "call-image-1")
	got, err := tool.Execute(ctx, json.RawMessage(`{"prompt":"  a tiny orange square  "}`))
	if err != nil {
		t.Fatalf("Execute() error: %v", err)
	}
	if !strings.Contains(got, "Image generated successfully") || strings.Contains(got, base64.StdEncoding.EncodeToString(pngBytes)) {
		t.Errorf("tool result = %q", got)
	}
	if gotRequest.Model != "image-model" || gotRequest.Prompt != "a tiny orange square" || gotRequest.N != 1 {
		t.Errorf("provider request = %#v", gotRequest)
	}
	if authorization != "Bearer secret-key" {
		t.Errorf("Authorization = %q", authorization)
	}
	if savedCallID != "call-image-1" || saved.MediaType != "image/png" || saved.Width != 3 || saved.Height != 2 || !bytes.Equal(saved.Data, pngBytes) {
		t.Errorf("saved image = %#v callID=%q", saved, savedCallID)
	}
}

func TestImageGenerationToolFetchesReturnedImageURL(t *testing.T) {
	pngBytes := testGeneratedPNG(t, 2, 2)
	var imageServer *httptest.Server
	imageServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/image.png" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(pngBytes)
	}))
	defer imageServer.Close()
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"url":"` + imageServer.URL + `/image.png"}]}`))
	}))
	defer apiServer.Close()
	saved := false
	tool := ImageGenerationTool{
		Endpoint: apiServer.URL,
		Model:    "image-model",
		SaveImage: func(_ context.Context, image GeneratedImage) error {
			saved = image.MediaType == "image/png" && len(image.Data) == len(pngBytes)
			return nil
		},
	}
	if _, err := tool.Execute(WithToolCallID(context.Background(), "call-url"), json.RawMessage(`{"prompt":"x"}`)); err != nil {
		t.Fatalf("Execute() error: %v", err)
	}
	if !saved {
		t.Fatal("downloaded image was not saved")
	}
}

func TestImageGenerationToolRejectsInvalidArgumentsAndResponses(t *testing.T) {
	okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer okServer.Close()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "provider down", http.StatusBadGateway)
	}))
	defer failing.Close()
	saveCalls := 0
	save := func(context.Context, GeneratedImage) error {
		saveCalls++
		return nil
	}
	tests := []struct {
		name      string
		endpoint  string
		arguments string
		wantError string
	}{
		{name: "missing prompt", endpoint: okServer.URL, arguments: `{}`, wantError: "prompt must be a string"},
		{name: "empty prompt", endpoint: okServer.URL, arguments: `{"prompt":"  "}`, wantError: "prompt must not be empty"},
		{name: "unknown argument", endpoint: okServer.URL, arguments: `{"prompt":"x","size":"1024x1024"}`, wantError: "unknown argument"},
		{name: "provider error", endpoint: failing.URL, arguments: `{"prompt":"x"}`, wantError: "HTTP 502"},
		{name: "empty image list", endpoint: okServer.URL, arguments: `{"prompt":"x"}`, wantError: "returned no image"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := (ImageGenerationTool{Endpoint: test.endpoint, Model: "image-model", SaveImage: save}).Execute(context.Background(), json.RawMessage(test.arguments))
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("Execute() error = %v, want %q", err, test.wantError)
			}
		})
	}
	if saveCalls != 0 {
		t.Fatalf("SaveImage called %d times on errors", saveCalls)
	}
}
