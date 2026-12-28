package tools

import "context"

type toolCallIDContextKey struct{}

// WithToolCallID attaches the provider tool-call ID for tools that need to
// associate side effects with the call that produced them.
func WithToolCallID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, toolCallIDContextKey{}, id)
}

// ToolCallID returns the provider tool-call ID attached to ctx, if any.
func ToolCallID(ctx context.Context) string {
	id, _ := ctx.Value(toolCallIDContextKey{}).(string)
	return id
}
