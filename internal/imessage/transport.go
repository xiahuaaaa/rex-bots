package imessage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const (
	// DefaultSendTimeout caps osascript execution so a locked screen or paused
	// Messages.app session never stalls the daemon.
	DefaultSendTimeout = 10 * time.Second
)

// Transport abstracts outbound iMessage delivery so tests and dry-runs can swap
// in a FakeTransport without touching Messages.app.
type Transport interface {
	SendText(ctx context.Context, handle, text string) error
	CheckAvailable(ctx context.Context) error
}

// AppleScriptTransport delivers messages via macOS `osascript` using stdin +
// `on run argv` so untrusted text is never interpolated into AppleScript source.
// It intentionally avoids `activate` to remain background/lock-screen friendly.
type AppleScriptTransport struct {
	OSAScriptBin string
	Timeout      time.Duration
}

const sendAppleScript = `on run argv
	set targetHandle to item 1 of argv
	set msgText to item 2 of argv
	tell application "Messages"
		try
			set targetAccount to 1st account whose service type = iMessage and enabled = true
		on error
			set targetAccount to 1st account whose service type = iMessage
		end try
		set targetParticipant to participant targetHandle of targetAccount
		send msgText to targetParticipant
	end tell
end run
`

// NewAppleScriptTransport constructs a safe default AppleScript transport.
func NewAppleScriptTransport() *AppleScriptTransport {
	return &AppleScriptTransport{
		OSAScriptBin: "osascript",
		Timeout:      DefaultSendTimeout,
	}
}

func (t *AppleScriptTransport) bin() string {
	if strings.TrimSpace(t.OSAScriptBin) != "" {
		return strings.TrimSpace(t.OSAScriptBin)
	}
	return "osascript"
}

func (t *AppleScriptTransport) timeout() time.Duration {
	if t.Timeout > 0 {
		return t.Timeout
	}
	return DefaultSendTimeout
}

// SendText invokes `osascript - <handle> <text>` with the static AppleScript on stdin.
func (t *AppleScriptTransport) SendText(ctx context.Context, handle, text string) error {
	handle = strings.TrimSpace(handle)
	if handle == "" {
		return errors.New("imessage: recipient handle must not be empty")
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("imessage: message text must not be empty")
	}

	runCtx, cancel := context.WithTimeout(ctx, t.timeout())
	defer cancel()

	// Note: passing "--" before user arguments ensures handles starting with '-'
	// cannot be parsed as osascript options, and stdin script keeps source 100% static.
	cmd := exec.CommandContext(runCtx, t.bin(), "-", handle, text)
	cmd.Stdin = strings.NewReader(sendAppleScript)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("imessage: osascript send failed: %w (%s)", err, msg)
		}
		return fmt.Errorf("imessage: osascript send failed: %w", err)
	}
	return nil
}

// CheckAvailable verifies `osascript` exists on PATH without launching Messages.app.
func (t *AppleScriptTransport) CheckAvailable(_ context.Context) error {
	_, err := exec.LookPath(t.bin())
	if err != nil {
		return fmt.Errorf("imessage: osascript binary %q not found: %w", t.bin(), err)
	}
	return nil
}
