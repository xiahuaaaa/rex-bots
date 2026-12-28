package harness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
)

type testCodedError struct {
	code int
	msg  string
}

func (e *testCodedError) Error() string  { return e.msg }
func (e *testCodedError) ErrorCode() int { return e.code }

func TestClassifyError_NoBareDigitFalsePositivesOrEOFMasking(t *testing.T) {
	noisyStderr := "INFO startup took 500ms\nDEBUG listening on port 50051\nINFO worker pid=14290\nDEBUG read 4032 bytes from cache\nINFO line 401 parsed\n"

	// 1. Innocent numeric substrings in historical stderr must NOT trigger
	// RateLimited, AuthError, or UpstreamError for an unknown error.
	he := ClassifyError(errors.New("unexpected protocol state"), noisyStderr)
	if he.Kind != Unknown {
		t.Fatalf("noisy stderr misclassified unknown error: got %q (%v), want %q", he.Kind, he, Unknown)
	}

	// 2. Innocent numeric substrings in historical stderr must NOT mask io.EOF.
	heEOF := ClassifyError(fmt.Errorf("agyacp: session/prompt: %w", io.EOF), noisyStderr)
	if heEOF.Kind != ProcessExit {
		t.Fatalf("noisy stderr masked io.EOF: got %q (%v), want %q", heEOF.Kind, heEOF, ProcessExit)
	}
	if !errors.Is(heEOF, io.EOF) {
		t.Fatalf("expected Unwrap() to preserve io.EOF, got %v", heEOF)
	}

	// 3. Even stale explicit HTTP 429 / 503 messages in historical stderr must
	// NOT override a subsequent io.EOF / ProcessExit crash.
	staleErrStderr := "WARN previous call failed: http 429 too many requests\nWARN error 503 service unavailable\n"
	heStaleEOF := ClassifyError(io.EOF, staleErrStderr)
	if heStaleEOF.Kind != ProcessExit {
		t.Fatalf("stale stderr masked io.EOF: got %q (%v), want %q", heStaleEOF.Kind, heStaleEOF, ProcessExit)
	}
	heStaleUnexp := ClassifyError(io.ErrUnexpectedEOF, staleErrStderr)
	if heStaleUnexp.Kind != ProcessExit {
		t.Fatalf("stale stderr masked io.ErrUnexpectedEOF: got %q (%v), want %q", heStaleUnexp.Kind, heStaleUnexp, ProcessExit)
	}

	// 4. Bare digits inside err.Error() itself (e.g. "latency 500ms", "pid=14290", "4032 bytes")
	// must NOT misclassify.
	bareErrCases := []string{
		"request took 500ms without reply",
		"connected to port 50051",
		"worker pid=14290 failed",
		"truncated at 4032 bytes",
	}
	for _, msg := range bareErrCases {
		got := ClassifyError(errors.New(msg), "")
		if got.Kind != Unknown {
			t.Fatalf("ClassifyError(%q) = %q, want %q", msg, got.Kind, Unknown)
		}
	}
}

func TestClassifyError_StructuredCodesAndContextualStatus(t *testing.T) {
	// Structured RPC/HTTP error codes take priority over stderr text.
	codedCases := []struct {
		code int
		want HarnessErrorKind
	}{
		{429, RateLimited},
		{401, AuthError},
		{403, AuthError},
		{500, UpstreamError},
		{502, UpstreamError},
		{503, UpstreamError},
		{504, UpstreamError},
	}
	for _, tc := range codedCases {
		err := fmt.Errorf("wrapped: %w", &testCodedError{code: tc.code, msg: "generic failure"})
		got := ClassifyError(err, "http 500 internal server error")
		if got.Kind != tc.want {
			t.Fatalf("codedError(%d) = %q, want %q", tc.code, got.Kind, tc.want)
		}
	}

	// Contextual HTTP/status/error patterns in err.Error() and non-EOF stderr.
	textCases := []struct {
		errText string
		stderr  string
		want    HarnessErrorKind
	}{
		{"http 429 from upstream", "", RateLimited},
		{"status 429", "", RateLimited},
		{"status_code=429", "", RateLimited},
		{"too many requests", "", RateLimited},
		{"rate limit exceeded", "", RateLimited},
		{"http/1.1 401 unauthorized", "", AuthError},
		{"status_code=403", "", AuthError},
		{"403 forbidden", "", AuthError},
		{"error 503", "", UpstreamError},
		{"status: 502", "", UpstreamError},
		{"http 504 gateway timeout", "", UpstreamError},
		// err.Error() takes precedence over stderr when both match differently.
		{"status 401", "http 429 too many requests", AuthError},
		// Non-EOF unknown err falls back to contextual stderr.
		{"rpc call failed", "upstream returned status_code=429", RateLimited},
		{"rpc call failed", "upstream returned error 503", UpstreamError},
		// Context sentinel errors still classify first.
		{"", "http 429", Unknown},
	}
	for _, tc := range textCases {
		if tc.errText == "" {
			got := ClassifyError(context.Canceled, tc.stderr)
			if got.Kind != Cancelled {
				t.Fatalf("context.Canceled = %q, want %q", got.Kind, Cancelled)
			}
			continue
		}
		got := ClassifyError(errors.New(tc.errText), tc.stderr)
		if got.Kind != tc.want {
			t.Fatalf("ClassifyError(%q, %q) = %q, want %q", tc.errText, tc.stderr, got.Kind, tc.want)
		}
	}
}
