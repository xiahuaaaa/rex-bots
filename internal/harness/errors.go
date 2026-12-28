package harness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// HarnessErrorKind classifies harness and transport failures into structured,
// machine-readable categories so upper layers do not rely on brittle string matching.
type HarnessErrorKind string

const (
	RateLimited   HarnessErrorKind = "rate_limited"
	AuthError     HarnessErrorKind = "auth_error"
	UpstreamError HarnessErrorKind = "upstream_error"
	StreamTimeout HarnessErrorKind = "stream_timeout"
	Cancelled     HarnessErrorKind = "cancelled"
	ProcessExit   HarnessErrorKind = "process_exit"
	Unknown       HarnessErrorKind = "unknown"
)

// HarnessError is a structured error returned by harness adapters.
// It implements Unwrap() so callers using errors.Is / errors.As against
// sentinel errors (e.g. context.Canceled, ErrSessionClosed, io.EOF) remain
// fully backward-compatible.
type HarnessError struct {
	Kind      HarnessErrorKind
	Message   string
	Phase     string // Optional diagnostic phase (e.g. "first_event", "idle", "sleep_resume", "prompt").
	Retryable bool
	Err       error
}

func (e *HarnessError) Error() string {
	if e == nil {
		return ""
	}
	var prefix string
	if e.Phase != "" {
		prefix = fmt.Sprintf("harness[%s/%s]", e.Kind, e.Phase)
	} else {
		prefix = fmt.Sprintf("harness[%s]", e.Kind)
	}
	switch {
	case e.Message != "" && e.Err != nil:
		return fmt.Sprintf("%s: %s: %v", prefix, e.Message, e.Err)
	case e.Message != "":
		return fmt.Sprintf("%s: %s", prefix, e.Message)
	case e.Err != nil:
		return fmt.Sprintf("%s: %v", prefix, e.Err)
	default:
		return prefix
	}
}

func (e *HarnessError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// NewHarnessError constructs a typed *HarnessError with default retryability
// derived from kind.
func NewHarnessError(kind HarnessErrorKind, msg string, err error) *HarnessError {
	return &HarnessError{
		Kind:      kind,
		Message:   msg,
		Retryable: isRetryableKind(kind),
		Err:       err,
	}
}

func isRetryableKind(kind HarnessErrorKind) bool {
	switch kind {
	case RateLimited, UpstreamError, StreamTimeout:
		return true
	default:
		return false
	}
}

// ErrorKindOf extracts the structured HarnessErrorKind from err.
// If err is not a *HarnessError, it falls back to classifying well-known
// context errors or returns Unknown.
func ErrorKindOf(err error) HarnessErrorKind {
	if err == nil {
		return Unknown
	}
	var he *HarnessError
	if errors.As(err, &he) && he != nil && he.Kind != "" {
		return he.Kind
	}
	if errors.Is(err, context.Canceled) {
		return Cancelled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return StreamTimeout
	}
	return Unknown
}

// codedError is an optional interface implemented by transport/RPC errors
// (such as JSON-RPC errors) that expose a numeric status/error code.
type codedError interface {
	ErrorCode() int
}

var (
	// Contextual HTTP/status/error code patterns (never match bare digits like
	// "500ms", "port 50051", "pid=14290", or "4032 bytes").
	reStatusRateLimit = regexp.MustCompile(`(?i)\b(?:http(?:/[0-9.]+)?|status(?:[_\s-]?code)?|err(?:or)?|code)\s*[:=\s]\s*429\b`)
	reStatusAuth      = regexp.MustCompile(`(?i)\b(?:http(?:/[0-9.]+)?|status(?:[_\s-]?code)?|err(?:or)?|code)\s*[:=\s]\s*(?:401|403)\b`)
	reStatusUpstream  = regexp.MustCompile(`(?i)\b(?:http(?:/[0-9.]+)?|status(?:[_\s-]?code)?|err(?:or)?|code)\s*[:=\s]\s*(?:500|502|503|504)\b`)
)

// ClassifyError wraps err into a structured *HarnessError using sentinel error
// inspection, structured error codes, and contextual error/stderr text
// classification. If err already wraps a *HarnessError, that *HarnessError is
// returned directly.
func ClassifyError(err error, stderr string) *HarnessError {
	if err == nil {
		return nil
	}
	var existing *HarnessError
	if errors.As(err, &existing) && existing != nil {
		return existing
	}

	if errors.Is(err, context.Canceled) {
		return &HarnessError{
			Kind:      Cancelled,
			Message:   "operation cancelled",
			Retryable: false,
			Err:       err,
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &HarnessError{
			Kind:      StreamTimeout,
			Message:   "deadline exceeded",
			Retryable: true,
			Err:       err,
		}
	}

	// 1. Prefer structured RPC/HTTP error codes exposed by the error value.
	var ce codedError
	if errors.As(err, &ce) && ce != nil {
		switch ce.ErrorCode() {
		case 429:
			return NewHarnessError(RateLimited, "rate limited by upstream provider", err)
		case 401, 403:
			return NewHarnessError(AuthError, "authentication or authorization failed", err)
		case 500, 502, 503, 504:
			return NewHarnessError(UpstreamError, "upstream service error", err)
		}
	}

	// 2. Classify err.Error() directly before consulting historical stderr.
	errLower := strings.ToLower(err.Error())
	if he := classifyContextualText(errLower, err); he != nil {
		return he
	}

	// 3. Do not let stale historical stderr mask io.EOF or subprocess exit errors.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || isProcessExitText(errLower, true) {
		return NewHarnessError(ProcessExit, "subprocess exited unexpectedly", err)
	}

	// 4. Fallback to contextual classification against stderr (never bare digits).
	if stderrLower := strings.ToLower(strings.TrimSpace(stderr)); stderrLower != "" {
		if he := classifyContextualText(stderrLower, err); he != nil {
			return he
		}
		if isProcessExitText(stderrLower, false) {
			return NewHarnessError(ProcessExit, "subprocess exited unexpectedly", err)
		}
	}

	return NewHarnessError(Unknown, "harness error", err)
}

func classifyContextualText(lower string, err error) *HarnessError {
	switch {
	case reStatusRateLimit.MatchString(lower) || containsAny(lower,
		"rate limit",
		"rate_limit",
		"ratelimit",
		"too many requests",
		"resource_exhausted",
		"resource exhausted",
		"quota exceeded",
		"quota_exceeded",
	):
		return NewHarnessError(RateLimited, "rate limited by upstream provider", err)

	case reStatusAuth.MatchString(lower) || containsAny(lower,
		"unauthorized",
		"unauthenticated",
		"403 forbidden",
		"invalid api key",
		"invalid_api_key",
		"authentication failed",
		"authentication error",
		"auth failed",
		"login required",
		"credentials expired",
	):
		return NewHarnessError(AuthError, "authentication or authorization failed", err)

	case reStatusUpstream.MatchString(lower) || containsAny(lower,
		"bad gateway",
		"service unavailable",
		"internal server error",
		"overloaded",
		"upstream error",
		"upstream_error",
		"gateway timeout",
	):
		return NewHarnessError(UpstreamError, "upstream service error", err)

	default:
		return nil
	}
}

func isProcessExitText(lower string, includeEOF bool) bool {
	if containsAny(lower,
		"broken pipe",
		"signal: killed",
		"signal: terminated",
		"exit status",
		"process already finished",
	) {
		return true
	}
	if includeEOF && strings.Contains(lower, "eof") {
		return true
	}
	return false
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}
