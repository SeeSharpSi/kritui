package llm

import (
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Retry only the provider POST, never a conversation boundary or tool.
// Empty assistant responses are retried by completeEndpoint after validation.
// All attempts share the original completion deadline.
func retryDelay(err error, attempt int) (time.Duration, bool) {
	if err == nil || attempt >= 2 {
		return 0, false
	}
	delay := 250 * time.Millisecond << attempt
	var api *APIError
	if errors.As(err, &api) {
		switch api.StatusCode {
		case 408, 429, 502, 503, 504:
		default:
			return 0, false
		}
		value := strings.TrimSpace(api.RetryAfter)
		if seconds, parseErr := strconv.ParseUint(value, 10, 64); parseErr == nil {
			if seconds > 30 {
				return 0, false
			}
			delay = max(delay, time.Duration(seconds)*time.Second)
		} else if until, parseErr := http.ParseTime(value); parseErr == nil {
			delay = max(delay, time.Until(until))
		}
		return delay, delay <= 30*time.Second
	}
	var network net.Error
	if errors.Is(err, ErrEmptyResponse) {
		return delay, true
	}
	return delay, errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) || errors.As(err, &network) && network.Timeout()
}
