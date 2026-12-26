package harness

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// ClassifyError wraps err into a structured *HarnessError using sentinel error
// inspection and diagnostic stderr/error text classification. If err already
// wraps a *HarnessError, that *HarnessError is returned directly.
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

	combined := strings.ToLower(err.Error() + " " + stderr)

	switch {
	case containsAny(combined,
		"429",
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

	case containsAny(combined,
		"401",
		"403",
		"unauthorized",
		"unauthenticated",
		"invalid api key",
		"invalid_api_key",
		"authentication failed",
		"authentication error",
		"auth failed",
		"login required",
		"credentials expired",
	):
		return NewHarnessError(AuthError, "authentication or authorization failed", err)

	case containsAny(combined,
		"500",
		"502",
		"503",
		"504",
		"bad gateway",
		"service unavailable",
		"internal server error",
		"overloaded",
		"upstream error",
		"upstream_error",
		"gateway timeout",
	):
		return NewHarnessError(UpstreamError, "upstream service error", err)

	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || containsAny(combined,
		"broken pipe",
		"signal: killed",
		"signal: terminated",
		"exit status",
		"process already finished",
		"eof",
	):
		return NewHarnessError(ProcessExit, "subprocess exited unexpectedly", err)

	default:
		return NewHarnessError(Unknown, "harness error", err)
	}
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}
