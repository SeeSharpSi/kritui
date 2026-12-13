package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"seesharpsi/kritui/tools"
)

const messagesMaxTokens = 8192

type messagesContentBlock struct {
	CacheControl *cacheControl             `json:"cache_control,omitempty"`
	Type         string                    `json:"type"`
	Text         string                    `json:"text,omitempty"`
	Title        string                    `json:"title,omitempty"`
	ID           string                    `json:"id,omitempty"`
	Name         string                    `json:"name,omitempty"`
	Input        json.RawMessage           `json:"input,omitempty"`
	ToolUseID    string                    `json:"tool_use_id,omitempty"`
	Content      string                    `json:"content,omitempty"`
	Source       *messagesAttachmentSource `json:"source,omitempty"`
}
type messagesAttachmentSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type messagesMessage struct {
	Role    string                 `json:"role"`
	Content []messagesContentBlock `json:"content"`
}

type messagesTool struct {
	CacheControl *cacheControl   `json:"cache_control,omitempty"`
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema"`
}

type cacheControl struct {
	Type string `json:"type"`
}

func (c *Client) completeMessages(ctx context.Context, endpoint endpointCandidate, messages []Message, definitions []tools.Definition) (Message, error) {
	system, requestMessages, err := makeMessagesInput(messages)
	if err != nil {
		return Message{}, err
	}
	requestTools := make([]messagesTool, len(definitions))
	for index, definition := range definitions {
		requestTools[index] = messagesTool{
			Name:        definition.Name,
			Description: definition.Description,
			InputSchema: definition.Parameters,
		}
	}

	var systemBlocks any
	if system != "" {
		systemBlocks = system
	}
	if c.cacheMessages {
		marker := &cacheControl{Type: "ephemeral"}
		if len(requestTools) > 0 {
			requestTools[len(requestTools)-1].CacheControl = marker
		}
		if system != "" {
			systemBlocks = []messagesContentBlock{{Type: "text", Text: system, CacheControl: marker}}
		}
		// Two rolling boundaries leave room for tools and instructions.
		for i, n := len(requestMessages)-1, 0; i >= 0 && n < 2; i-- {
			blocks := requestMessages[i].Content
			if len(blocks) > 0 && requestMessages[i].Role == "user" {
				blocks[len(blocks)-1].CacheControl = marker
				n++
			}
		}
	}
	payload := struct {
		Stream       bool                   `json:"stream,omitempty"`
		OutputConfig *reasoningEffortConfig `json:"output_config,omitempty"`
		Model        string                 `json:"model"`
		MaxTokens    int                    `json:"max_tokens"`
		System       any                    `json:"system,omitempty"`
		Messages     []messagesMessage      `json:"messages"`
		Tools        []messagesTool         `json:"tools,omitempty"`
	}{
		Model:        c.model,
		Stream:       c.streamText != nil,
		OutputConfig: c.reasoningConfig(),
		MaxTokens:    messagesMaxTokens,
		System:       systemBlocks,
		Messages:     requestMessages,
		Tools:        requestTools,
	}
	var response struct {
		Role       string                 `json:"role"`
		Model      string                 `json:"model"`
		Content    []messagesContentBlock `json:"content"`
		StopReason string                 `json:"stop_reason"`
		Usage      struct {
			InputTokens              int                   `json:"input_tokens"`
			OutputTokens             int                   `json:"output_tokens"`
			CacheReadInputTokens     int                   `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int                   `json:"cache_creation_input_tokens"`
			TotalTokens              int                   `json:"total_tokens"`
			Cost                     *float64              `json:"cost,omitempty"`
			OpenCode                 OpenCodeUsageMetadata `json:"opencode,omitempty"`
		} `json:"usage"`
	}
	if err := c.postJSON(ctx, endpoint, payload, &response); err != nil {
		return Message{}, err
	}

	switch response.StopReason {
	case "max_tokens", "model_context_window_exceeded", "pause_turn":
		return Message{}, fmt.Errorf("%w: %s", ErrIncompleteResponse, response.StopReason)
	}
	message := Message{Role: response.Role, Model: c.completionModel(response.Model)}
	if message.Role == "" {
		message.Role = "assistant"
	}
	for index, block := range response.Content {
		switch block.Type {
		case "text":
			message.Content += block.Text
		case "tool_use":
			arguments := bytes.TrimSpace(block.Input)
			if len(arguments) == 0 || arguments[0] != '{' || !json.Valid(arguments) {
				return Message{}, invalidResponse{fmt.Errorf("llm: Messages tool use %d input must be a JSON object", index)}
			}
			message.ToolCalls = append(message.ToolCalls, ToolCall{
				ID:   block.ID,
				Type: "function",
				Function: FunctionCall{
					Name:      block.Name,
					Arguments: string(arguments),
				},
			})
		}
	}
	if err := validateMessagesCompletion(message, response.StopReason); err != nil {
		return Message{}, invalidResponse{err}
	}
	inputTokens := response.Usage.InputTokens + response.Usage.CacheReadInputTokens + response.Usage.CacheCreationInputTokens
	totalTokens := response.Usage.TotalTokens
	if totalTokens == 0 {
		totalTokens = inputTokens + response.Usage.OutputTokens
	}
	c.applyUsage(&message, Usage{
		InputTokens:       inputTokens,
		OutputTokens:      response.Usage.OutputTokens,
		CachedInputTokens: response.Usage.CacheReadInputTokens,
		CacheWriteTokens:  response.Usage.CacheCreationInputTokens,
		TotalTokens:       totalTokens,
		Cost:              response.Usage.Cost,
		OpenCode:          response.Usage.OpenCode,
	})
	return message, nil
}

func makeMessagesInput(messages []Message) (string, []messagesMessage, error) {
	var systemParts []string
	requestMessages := make([]messagesMessage, 0, len(messages))
	for _, message := range messages {
		if len(message.Attachments) > 0 && message.Role != "user" {
			return "", nil, fmt.Errorf("llm: attachments are only allowed on user messages")
		}
		var role string
		var content []messagesContentBlock
		switch message.Role {
		case "system", "developer":
			if strings.TrimSpace(message.Content) != "" {
				systemParts = append(systemParts, message.Content)
			}
			continue
		case "user":
			role = "user"
			for _, attachment := range message.Attachments {
				if err := validateAttachment(attachment); err != nil {
					return "", nil, err
				}
				source := &messagesAttachmentSource{Type: "base64", MediaType: attachment.MediaType, Data: base64.StdEncoding.EncodeToString(attachment.Data)}
				block := messagesContentBlock{Type: "image", Source: source}
				if isPDFAttachment(attachment) {
					block.Type = "document"
					block.Title = attachment.Filename
				}
				content = append(content, block)
			}
			if message.Content != "" {
				content = append(content, messagesContentBlock{Type: "text", Text: message.Content})
			}
		case "assistant":
			role = "assistant"
			if message.Content != "" {
				content = append(content, messagesContentBlock{Type: "text", Text: message.Content})
			}
			for _, call := range message.ToolCalls {
				arguments := bytes.TrimSpace([]byte(call.Function.Arguments))
				if len(arguments) == 0 || arguments[0] != '{' || !json.Valid(arguments) {
					return "", nil, fmt.Errorf("llm: Messages tool call %q arguments must be a JSON object", call.ID)
				}
				content = append(content, messagesContentBlock{
					Type:  "tool_use",
					ID:    call.ID,
					Name:  call.Function.Name,
					Input: append(json.RawMessage(nil), arguments...),
				})
			}
		case "tool":
			role = "user"
			content = append(content, messagesContentBlock{
				Type:      "tool_result",
				ToolUseID: message.ToolCallID,
				Content:   message.Content,
			})
		default:
			return "", nil, fmt.Errorf("llm: Messages API does not support role %q", message.Role)
		}

		if len(requestMessages) > 0 && requestMessages[len(requestMessages)-1].Role == role {
			requestMessages[len(requestMessages)-1].Content = append(requestMessages[len(requestMessages)-1].Content, content...)
		} else {
			requestMessages = append(requestMessages, messagesMessage{Role: role, Content: content})
		}
	}
	if len(requestMessages) == 0 {
		return "", nil, errors.New("llm: Messages request contained no user or assistant messages")
	}
	return strings.Join(systemParts, "\n\n"), requestMessages, nil
}

func validateMessagesCompletion(message Message, stopReason string) error {
	switch stopReason {
	case "tool_use":
		if len(message.ToolCalls) == 0 {
			return errors.New("llm: Messages response stopped for tool_use but contained no tool uses")
		}
	case "":
		// Some compatible providers omit stop_reason. Assistant validation below
		// still requires useful content or a valid tool call.
	case "end_turn", "stop_sequence", "refusal", "stop":
		if len(message.ToolCalls) > 0 {
			return fmt.Errorf("llm: Messages stop reason %q cannot contain tool uses", stopReason)
		}
	default:
		return fmt.Errorf("llm: unsupported Messages stop reason %q", stopReason)
	}
	return validateAssistantMessage(message)
}
