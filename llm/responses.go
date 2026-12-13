package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"seesharpsi/kritui/tools"
)

type responseInput struct {
	Type      string `json:"type,omitempty"`
	Role      string `json:"role,omitempty"`
	Content   any    `json:"content,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Output    string `json:"output,omitempty"`
}

type responseTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

func (c *Client) completeResponse(ctx context.Context, endpoint endpointCandidate, messages []Message, definitions []tools.Definition) (Message, error) {
	input := make([]any, 0, len(messages))
	for _, message := range messages {
		if len(message.Attachments) > 0 && message.Role != "user" {
			return Message{}, errors.New("llm: attachments are only allowed on user messages")
		}
		if responseOutput := message.ProviderMetadata.ResponsesOutput(); len(responseOutput) > 0 {
			for _, item := range responseOutput {
				input = append(input, item)
			}
			continue
		}
		switch message.Role {
		case "tool":
			input = append(input, responseInput{
				Type:   "function_call_output",
				CallID: message.ToolCallID,
				Output: message.Content,
			})
		default:
			if len(message.Attachments) > 0 {
				parts := make([]any, 0, len(message.Attachments)+1)
				for _, attachment := range message.Attachments {
					if err := validateAttachment(attachment); err != nil {
						return Message{}, err
					}
					encoded := base64.StdEncoding.EncodeToString(attachment.Data)
					if isPDFAttachment(attachment) {
						parts = append(parts, map[string]any{
							"type":      "input_file",
							"filename":  attachment.Filename,
							"file_data": "data:" + attachment.MediaType + ";base64," + encoded,
						})
						continue
					}
					parts = append(parts, map[string]any{"type": "input_image", "image_url": "data:" + attachment.MediaType + ";base64," + encoded, "detail": "auto"})
				}
				if message.Content != "" {
					parts = append(parts, map[string]any{"type": "input_text", "text": message.Content})
				}
				input = append(input, responseInput{Role: message.Role, Content: parts})
				continue
			}
			if message.Content != "" || len(message.ToolCalls) == 0 {
				input = append(input, responseInput{Role: message.Role, Content: message.Content})
			}
			for _, call := range message.ToolCalls {
				input = append(input, responseInput{
					Type:      "function_call",
					CallID:    call.ID,
					Name:      call.Function.Name,
					Arguments: call.Function.Arguments,
				})
			}
		}
	}

	requestTools := make([]responseTool, len(definitions))
	for index, definition := range definitions {
		requestTools[index] = responseTool{
			Type:        "function",
			Name:        definition.Name,
			Description: definition.Description,
			Parameters:  definition.Parameters,
		}
	}

	payload := struct {
		Stream    bool                   `json:"stream,omitempty"`
		CacheKey  string                 `json:"prompt_cache_key,omitempty"`
		Model     string                 `json:"model"`
		Input     []any                  `json:"input"`
		Tools     []responseTool         `json:"tools,omitempty"`
		Reasoning *reasoningEffortConfig `json:"reasoning,omitempty"`
	}{
		Model:     c.model,
		Stream:    c.streamText != nil,
		CacheKey:  c.cacheKey,
		Input:     input,
		Tools:     requestTools,
		Reasoning: c.reasoningConfig(),
	}
	var response struct {
		Status            string `json:"status"`
		IncompleteDetails struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Model  string            `json:"model"`
		Output []json.RawMessage `json:"output"`
		Usage  struct {
			InputTokens        int `json:"input_tokens"`
			OutputTokens       int `json:"output_tokens"`
			TotalTokens        int `json:"total_tokens"`
			InputTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"input_tokens_details"`
			OutputTokensDetails struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
			Cost     *float64              `json:"cost,omitempty"`
			OpenCode OpenCodeUsageMetadata `json:"opencode,omitempty"`
		} `json:"usage"`
	}
	if err := c.postJSON(ctx, endpoint, payload, &response); err != nil {
		return Message{}, err
	}

	switch response.Status {
	case "completed", "":
	case "incomplete":
		if response.IncompleteDetails.Reason == "content_filter" {
			return Message{}, ErrFilteredResponse
		}
		return Message{}, ErrIncompleteResponse
	case "queued", "in_progress", "cancelled":
		return Message{}, ErrIncompleteResponse
	default:
		return Message{}, invalidResponse{fmt.Errorf("llm: response status %q", response.Status)}
	}
	usage := Usage{
		InputTokens:       response.Usage.InputTokens,
		OutputTokens:      response.Usage.OutputTokens,
		CachedInputTokens: response.Usage.InputTokensDetails.CachedTokens,
		ReasoningTokens:   response.Usage.OutputTokensDetails.ReasoningTokens,
		TotalTokens:       response.Usage.TotalTokens,
		Cost:              response.Usage.Cost,
		OpenCode:          response.Usage.OpenCode,
	}
	model := c.completionModel(response.Model)
	providerMetadata, err := NewResponsesProviderMetadata(response.Output)
	if err != nil {
		return Message{}, invalidResponse{err}
	}
	message := Message{
		Role:             "assistant",
		Model:            model,
		ProviderMetadata: providerMetadata,
	}
	c.applyUsage(&message, usage)
	for _, rawOutput := range response.Output {
		var output struct {
			Status    string `json:"status"`
			Type      string `json:"type"`
			Role      string `json:"role"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Refusal string `json:"refusal"`
			} `json:"content"`
		}
		if err := json.Unmarshal(rawOutput, &output); err != nil {
			return Message{}, fmt.Errorf("llm: decode response output: %w", err)
		}
		if (output.Type == "message" || output.Type == "function_call") && output.Status != "" && output.Status != "completed" {
			return Message{}, ErrIncompleteResponse
		}
		switch output.Type {
		case "message":
			if output.Role != "" {
				message.Role = output.Role
			}
			for _, content := range output.Content {
				switch content.Type {
				case "output_text":
					message.Content += content.Text
				case "refusal":
					message.Content += content.Refusal
				}
			}
		case "function_call":
			message.ToolCalls = append(message.ToolCalls, ToolCall{
				ID:   output.CallID,
				Type: "function",
				Function: FunctionCall{
					Name:      output.Name,
					Arguments: output.Arguments,
				},
			})
		}
	}
	if message.Content == "" && len(message.ToolCalls) == 0 {
		return Message{}, fmt.Errorf("llm: response contained no assistant output: %w", ErrEmptyResponse)
	}
	if err := validateAssistantMessage(message); err != nil {
		return Message{}, invalidResponse{err}
	}
	return message, nil
}
