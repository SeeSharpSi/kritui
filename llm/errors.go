package llm

import "errors"

var (
	ErrEmptyResponse       = errors.New("llm: assistant message must contain content or tool calls")
	ErrInvalidResponse     = errors.New("llm: invalid provider response")
	ErrIncompleteResponse  = errors.New("llm: incomplete provider response")
	ErrFilteredResponse    = errors.New("llm: provider filtered the response")
	ErrRepeatedToolFailure = errors.New("llm: three identical failed tool rounds")
	ErrOverflowUnchanged   = errors.New("llm: context recovery did not reduce the request")
)

// Keep protocol details in the log while exposing a stable classification.
type invalidResponse struct{ error }

func (e invalidResponse) Unwrap() error        { return e.error }
func (e invalidResponse) Is(target error) bool { return target == ErrInvalidResponse }
