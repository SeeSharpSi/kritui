package llm

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// The stream is provisional. Only a provider terminal event can produce a
// response for the ordinary validation and checkpoint path.
func (c *Client) decodeStream(body io.Reader, protocol EndpointType, target any) error {
	reader := &io.LimitedReader{R: body, N: c.maxResponseBodySize + 1}
	scan := bufio.NewScanner(reader)
	scan.Buffer(make([]byte, 8192), int(c.maxResponseBodySize)+1)
	var state streamState
	var data bytes.Buffer
	var last time.Time
	for scan.Scan() {
		if reader.N <= 0 {
			return fmt.Errorf("%w: stream exceeds response limit", ErrIncompleteResponse)
		}
		line := scan.Bytes()
		if bytes.HasPrefix(line, []byte("data:")) {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.Write(bytes.TrimPrefix(line[5:], []byte(" ")))
			continue
		}
		if len(line) != 0 || data.Len() == 0 {
			continue
		}
		final, err := state.event(protocol, data.Bytes())
		data.Reset()
		if err != nil {
			return fmt.Errorf("%w: invalid provider stream: %v", ErrIncompleteResponse, err)
		}
		if final != nil {
			if err := json.Unmarshal(final, target); err != nil {
				return fmt.Errorf("%w: invalid terminal event", ErrIncompleteResponse)
			}
			return nil
		}
		if state.text.Len() > state.published && time.Since(last) >= 80*time.Millisecond {
			c.streamText(state.text.String())
			state.published = state.text.Len()
			last = time.Now()
		}
	}
	// Never retry a partially consumed stream as a transient HTTP failure.
	return fmt.Errorf("%w: stream ended before completion", ErrIncompleteResponse)
}

type streamState struct {
	text                 strings.Builder
	published            int
	model, finish        string
	usage                map[string]json.RawMessage
	calls                []ToolCall
	blocks               []messagesContentBlock
	blockText, arguments strings.Builder
	open, started        bool
}

func (s *streamState) event(protocol EndpointType, data []byte) ([]byte, error) {
	if protocol == EndpointChatCompletions {
		return s.chat(data)
	}
	var event struct {
		Type     string
		Index    int
		Response json.RawMessage
		Delta    json.RawMessage
		Message  struct {
			Model string
			Usage map[string]json.RawMessage
		}
		Block messagesContentBlock `json:"content_block"`
		Usage map[string]json.RawMessage
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return nil, err
	}
	if event.Type == "error" {
		return nil, ErrIncompleteResponse
	}
	if protocol == EndpointResponses {
		switch event.Type {
		case "response.output_text.delta":
			var text string
			if err := json.Unmarshal(event.Delta, &text); err != nil {
				return nil, err
			}
			s.text.WriteString(text)
		case "response.completed", "response.incomplete":
			var terminal struct{ Status string }
			if json.Unmarshal(event.Response, &terminal) != nil || "response."+terminal.Status != event.Type {
				return nil, ErrIncompleteResponse
			}
			return event.Response, nil
		case "response.failed":
			return nil, ErrIncompleteResponse
		}
		return nil, nil
	}
	switch event.Type {
	case "message_start":
		if s.started {
			return nil, ErrIncompleteResponse
		}
		s.started = true
		s.model = event.Message.Model
		s.usage = event.Message.Usage
		if s.usage == nil {
			s.usage = make(map[string]json.RawMessage)
		}
	case "content_block_start":
		if !s.started || s.open || event.Index != len(s.blocks) {
			return nil, ErrIncompleteResponse
		}
		s.blocks = append(s.blocks, event.Block)
		s.open = true
		s.blockText.Reset()
		s.arguments.Reset()
	case "content_block_delta":
		if !s.open || event.Index != len(s.blocks)-1 {
			return nil, ErrIncompleteResponse
		}
		var d struct {
			Type, Text string
			JSON       string `json:"partial_json"`
		}
		if err := json.Unmarshal(event.Delta, &d); err != nil {
			return nil, err
		}
		switch d.Type {
		case "text_delta":
			if s.blocks[event.Index].Type != "text" {
				return nil, ErrIncompleteResponse
			}
			s.text.WriteString(d.Text)
			s.blockText.WriteString(d.Text)
		case "input_json_delta":
			s.arguments.WriteString(d.JSON)
		}
	case "content_block_stop":
		if !s.open || event.Index != len(s.blocks)-1 {
			return nil, ErrIncompleteResponse
		}
		s.open = false
		block := &s.blocks[event.Index]
		block.Text += s.blockText.String()
		if s.arguments.Len() > 0 {
			block.Input = json.RawMessage(s.arguments.String())
		}
	case "message_delta":
		if !s.started || s.open {
			return nil, ErrIncompleteResponse
		}
		var d struct {
			Finish string `json:"stop_reason"`
		}
		if err := json.Unmarshal(event.Delta, &d); err != nil {
			return nil, err
		}
		s.finish = d.Finish
		for k, v := range event.Usage {
			s.usage[k] = v
		}
	case "message_stop":
		if s.finish == "" || s.open {
			return nil, ErrIncompleteResponse
		}
		return json.Marshal(map[string]any{"model": s.model, "role": "assistant", "stop_reason": s.finish, "content": s.blocks, "usage": s.usage})
	}
	return nil, nil
}

func (s *streamState) chat(data []byte) ([]byte, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		if s.finish == "" {
			return nil, ErrIncompleteResponse
		}
		message := Message{Role: "assistant", Content: s.text.String(), ToolCalls: s.calls}
		return json.Marshal(map[string]any{"model": s.model, "usage": s.usage, "choices": []any{map[string]any{"message": message, "finish_reason": s.finish}}})
	}
	var chunk struct {
		Model   string
		Error   json.RawMessage
		Usage   map[string]json.RawMessage
		Choices []struct {
			Index  int
			Finish string `json:"finish_reason"`
			Delta  struct {
				Content string
				Calls   []struct {
					Index int
					ToolCall
				} `json:"tool_calls"`
			}
		}
	}
	if err := json.Unmarshal(data, &chunk); err != nil {
		return nil, err
	}
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		return nil, ErrIncompleteResponse
	}
	if chunk.Model != "" {
		s.model = chunk.Model
	}
	if chunk.Usage != nil {
		s.usage = chunk.Usage
	}
	for _, choice := range chunk.Choices {
		if choice.Index != 0 {
			continue
		}
		if s.finish != "" {
			return nil, ErrIncompleteResponse
		}
		s.text.WriteString(choice.Delta.Content)
		s.finish = choice.Finish
		for _, part := range choice.Delta.Calls {
			if part.Index < 0 || part.Index > len(s.calls) {
				return nil, ErrIncompleteResponse
			}
			if part.Index == len(s.calls) {
				s.calls = append(s.calls, ToolCall{Type: "function"})
			}
			call := &s.calls[part.Index]
			if part.ID != "" {
				call.ID = part.ID
			}
			if part.Type != "" {
				call.Type = part.Type
			}
			call.Function.Name += part.Function.Name
			call.Function.Arguments += part.Function.Arguments
		}
	}
	return nil, nil
}
