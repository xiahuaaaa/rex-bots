package rexbridge

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// OSC 7501 Program Status Protocol constants (Rex specification rev 0.4).
const (
	OSC7501Prefix = "\x1b]7501;"
	OSC7501ST     = "\x1b\\"
	OSC7501BEL    = "\x07"

	MaxOSC7501SequenceBytes     = 4096
	MaxOSC7501KeyBytes          = 16
	MaxOSC7501TitleDecodedBytes = 192
	MaxOSC7501TitleEncodedBytes = 256
	MaxOSC7501MsgDecodedBytes   = 2048
	MaxOSC7501MsgEncodedBytes   = 2732
	MaxOSC7501AppBytes          = 32
	MaxOSC7501IDBytes           = 128
	MaxOSC7501IDSegmentBytes    = 32
	MaxOSC7501IDDepth           = 8

	DefaultOSC7501App = "rex-bots"

	RecordIDWorkers  = "workers"
	RecordIDNeedsYou = "needs-you"
)

// OSCState enumerates legal OSC 7501 state values.
type OSCState string

const (
	OSCStateIdle    OSCState = "idle"
	OSCStateWorking OSCState = "working"
	OSCStateDone    OSCState = "done"
	OSCStateBlocked OSCState = "blocked"
	OSCStateError   OSCState = "error"
	OSCStateClear   OSCState = "clear"
)

// Valid reports whether s is a valid OSC 7501 state.
func (s OSCState) Valid() bool {
	switch s {
	case OSCStateIdle, OSCStateWorking, OSCStateDone, OSCStateBlocked, OSCStateError, OSCStateClear:
		return true
	default:
		return false
	}
}

// OSCKind enumerates legal OSC 7501 blocked kinds.
type OSCKind string

const (
	OSCKindPermission OSCKind = "permission"
	OSCKindQuestion   OSCKind = "question"
	OSCKindAuth       OSCKind = "auth"
)

// Valid reports whether k is a valid OSC 7501 blocked kind.
func (k OSCKind) Valid() bool {
	switch k {
	case OSCKindPermission, OSCKindQuestion, OSCKindAuth:
		return true
	default:
		return false
	}
}

// OSC7501Record describes a single OSC 7501 status report.
type OSC7501Record struct {
	State    OSCState
	ID       string
	Kind     OSCKind
	Progress *int
	App      string
	Title    string
	Msg      string
}

var (
	ErrInvalidOSC7501 = errors.New("rexbridge: invalid OSC 7501 record")
)

// FormatOSC7501 encodes rec into a spec-compliant OSC 7501 escape sequence.
// Free-text title/msg fields are stripped of control characters, truncated on
// UTF-8 rune boundaries to stay within the 256B/2732B encoded limits, and
// base64-encoded. The whole sequence is guaranteed to be <= 4096 bytes.
func FormatOSC7501(rec OSC7501Record) (string, error) {
	if !rec.State.Valid() {
		return "", fmt.Errorf("%w: unsupported state %q", ErrInvalidOSC7501, rec.State)
	}
	if rec.ID != "" {
		if err := ValidateOSC7501ID(rec.ID); err != nil {
			return "", err
		}
	}
	if rec.App != "" {
		if !isValidOSC7501Segment(rec.App) {
			return "", fmt.Errorf("%w: invalid app %q", ErrInvalidOSC7501, rec.App)
		}
	}

	if rec.State == OSCStateClear {
		pairs := []string{"state=clear"}
		if rec.ID != "" {
			pairs = append(pairs, "id="+rec.ID)
		}
		return OSC7501Prefix + strings.Join(pairs, ":") + OSC7501ST, nil
	}

	pairs := []string{"state=" + string(rec.State)}
	if rec.State == OSCStateBlocked && rec.Kind != "" {
		if !rec.Kind.Valid() {
			return "", fmt.Errorf("%w: invalid blocked kind %q", ErrInvalidOSC7501, rec.Kind)
		}
		pairs = append(pairs, "kind="+string(rec.Kind))
	}
	if rec.App != "" {
		pairs = append(pairs, "app="+rec.App)
	}
	if rec.ID != "" {
		pairs = append(pairs, "id="+rec.ID)
	}
	if (rec.State == OSCStateWorking || rec.State == OSCStateBlocked) && rec.Progress != nil {
		p := *rec.Progress
		if p < 0 || p > 100 {
			return "", fmt.Errorf("%w: progress %d out of range [0,100]", ErrInvalidOSC7501, p)
		}
		pairs = append(pairs, "progress="+strconv.Itoa(p))
	}

	cleanTitle := SanitizeOSC7501Text(rec.Title, MaxOSC7501TitleDecodedBytes)
	if cleanTitle != "" {
		encTitle := base64.StdEncoding.EncodeToString([]byte(cleanTitle))
		if len(encTitle) > MaxOSC7501TitleEncodedBytes {
			return "", fmt.Errorf("%w: encoded title %d exceeds %d bytes", ErrInvalidOSC7501, len(encTitle), MaxOSC7501TitleEncodedBytes)
		}
		pairs = append(pairs, "title="+encTitle)
	}

	cleanMsg := SanitizeOSC7501Text(rec.Msg, MaxOSC7501MsgDecodedBytes)
	if cleanMsg != "" {
		// Ensure the complete sequence stays within MaxOSC7501SequenceBytes.
		prefixLen := len(OSC7501Prefix) + len(strings.Join(pairs, ":")) + len(":msg=") + len(OSC7501ST)
		maxEncMsg := MaxOSC7501MsgEncodedBytes
		if avail := MaxOSC7501SequenceBytes - prefixLen; avail < maxEncMsg {
			maxEncMsg = avail
		}
		if maxEncMsg < 4 {
			cleanMsg = ""
		} else {
			maxDec := (maxEncMsg / 4) * 3
			if maxDec < len(cleanMsg) {
				cleanMsg = truncateUTF8Bytes(cleanMsg, maxDec)
			}
			encMsg := base64.StdEncoding.EncodeToString([]byte(cleanMsg))
			if len(encMsg) > MaxOSC7501MsgEncodedBytes {
				return "", fmt.Errorf("%w: encoded msg %d exceeds %d bytes", ErrInvalidOSC7501, len(encMsg), MaxOSC7501MsgEncodedBytes)
			}
			pairs = append(pairs, "msg="+encMsg)
		}
	}

	seq := OSC7501Prefix + strings.Join(pairs, ":") + OSC7501ST
	if len(seq) > MaxOSC7501SequenceBytes {
		return "", fmt.Errorf("%w: sequence length %d exceeds %d bytes", ErrInvalidOSC7501, len(seq), MaxOSC7501SequenceBytes)
	}
	return seq, nil
}

// ParseOSC7501 decodes and validates an OSC 7501 sequence.
func ParseOSC7501(seq string) (OSC7501Record, error) {
	if len(seq) > MaxOSC7501SequenceBytes {
		return OSC7501Record{}, fmt.Errorf("%w: sequence length %d exceeds %d", ErrInvalidOSC7501, len(seq), MaxOSC7501SequenceBytes)
	}
	if !strings.HasPrefix(seq, OSC7501Prefix) {
		return OSC7501Record{}, fmt.Errorf("%w: missing OSC 7501 prefix", ErrInvalidOSC7501)
	}
	rest := seq[len(OSC7501Prefix):]
	switch {
	case strings.HasSuffix(rest, OSC7501ST):
		rest = rest[:len(rest)-len(OSC7501ST)]
	case strings.HasSuffix(rest, OSC7501BEL):
		rest = rest[:len(rest)-len(OSC7501BEL)]
	default:
		return OSC7501Record{}, fmt.Errorf("%w: missing ST/BEL terminator", ErrInvalidOSC7501)
	}
	if rest == "" {
		return OSC7501Record{}, fmt.Errorf("%w: empty body", ErrInvalidOSC7501)
	}

	var rec OSC7501Record
	for _, rawPair := range strings.Split(rest, ":") {
		eq := strings.IndexByte(rawPair, '=')
		if eq <= 0 {
			continue
		}
		k := strings.TrimSpace(rawPair[:eq])
		v := strings.TrimSpace(rawPair[eq+1:])
		if len(k) > MaxOSC7501KeyBytes || !isLowerASCII(k) {
			continue
		}
		if !isValidOSCValueChars(v) {
			if k == "msg" || k == "title" {
				return OSC7501Record{}, fmt.Errorf("%w: %s contains invalid base64 character", ErrInvalidOSC7501, k)
			}
			continue
		}
		switch k {
		case "state":
			rec.State = OSCState(v)
		case "id":
			if err := ValidateOSC7501ID(v); err != nil {
				return OSC7501Record{}, err
			}
			rec.ID = v
		case "kind":
			if OSCKind(v).Valid() {
				rec.Kind = OSCKind(v)
			} else {
				rec.Kind = ""
			}
		case "app":
			if isValidOSC7501Segment(v) {
				rec.App = v
			} else {
				rec.App = ""
			}
		case "progress":
			n, err := strconv.Atoi(v)
			if err == nil && n >= 0 && n <= 100 {
				p := n
				rec.Progress = &p
			} else {
				rec.Progress = nil
			}
		case "title":
			if len(v) > MaxOSC7501TitleEncodedBytes {
				return OSC7501Record{}, fmt.Errorf("%w: encoded title exceeds %d bytes", ErrInvalidOSC7501, MaxOSC7501TitleEncodedBytes)
			}
			dec, err := decodeOSCBase64(v, MaxOSC7501TitleDecodedBytes)
			if err != nil {
				return OSC7501Record{}, fmt.Errorf("%w: title: %v", ErrInvalidOSC7501, err)
			}
			rec.Title = dec
		case "msg":
			if len(v) > MaxOSC7501MsgEncodedBytes {
				return OSC7501Record{}, fmt.Errorf("%w: encoded msg exceeds %d bytes", ErrInvalidOSC7501, MaxOSC7501MsgEncodedBytes)
			}
			dec, err := decodeOSCBase64(v, MaxOSC7501MsgDecodedBytes)
			if err != nil {
				return OSC7501Record{}, fmt.Errorf("%w: msg: %v", ErrInvalidOSC7501, err)
			}
			rec.Msg = dec
		}
	}

	if !rec.State.Valid() {
		return OSC7501Record{}, fmt.Errorf("%w: missing or invalid state %q", ErrInvalidOSC7501, rec.State)
	}
	if rec.State != OSCStateBlocked {
		rec.Kind = ""
	}
	if rec.State != OSCStateWorking && rec.State != OSCStateBlocked {
		rec.Progress = nil
	}
	return rec, nil
}

// ValidateOSC7501ID verifies the id path grammar: up to 8 slash-separated
// segments of [A-Za-z0-9_.+-]{1,32}, total length <= 128 bytes.
func ValidateOSC7501ID(id string) error {
	if id == "" || len(id) > MaxOSC7501IDBytes {
		return fmt.Errorf("%w: id length %d out of range [1,%d]", ErrInvalidOSC7501, len(id), MaxOSC7501IDBytes)
	}
	segs := strings.Split(id, "/")
	if len(segs) > MaxOSC7501IDDepth {
		return fmt.Errorf("%w: id depth %d exceeds %d", ErrInvalidOSC7501, len(segs), MaxOSC7501IDDepth)
	}
	for _, seg := range segs {
		if !isValidOSC7501Segment(seg) {
			return fmt.Errorf("%w: invalid id segment %q in %q", ErrInvalidOSC7501, seg, id)
		}
	}
	return nil
}

// SanitizeOSC7501Text strips all control characters (C0, DEL, C1) and bidi
// override characters, collapses newlines/tabs into single spaces, and truncates
// cleanly on a UTF-8 rune boundary to at most maxDecodedBytes bytes.
func SanitizeOSC7501Text(s string, maxDecodedBytes int) string {
	if s == "" || maxDecodedBytes <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(s), maxDecodedBytes))
	prevSpace := true
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if isForbiddenOSCRune(r) {
			continue
		}
		if r == ' ' {
			if prevSpace {
				continue
			}
			prevSpace = true
			b.WriteByte(' ')
			continue
		}
		prevSpace = false
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if len(out) > maxDecodedBytes {
		out = truncateUTF8Bytes(out, maxDecodedBytes)
	}
	return out
}

func isForbiddenOSCRune(r rune) bool {
	if r <= 0x1F || r == 0x7F || (r >= 0x80 && r <= 0x9F) {
		return true
	}
	// Disarm invisible bidi direction overrides per OSC 7501 security section.
	if (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F || r == 0x061C {
		return true
	}
	return false
}

func containsControlRune(s string) bool {
	for _, r := range s {
		if r <= 0x1F || r == 0x7F || (r >= 0x80 && r <= 0x9F) {
			return true
		}
	}
	return false
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	// If the rune starting at n fits within maxBytes, include it.
	if n < len(s) {
		_, size := utf8.DecodeRuneInString(s[n:])
		if n+size <= maxBytes {
			n += size
		}
	}
	return strings.TrimRight(s[:n], " ")
}

func decodeOSCBase64(encoded string, maxDecoded int) (string, error) {
	// Spec allows optional padding.
	dec, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		dec, err = base64.RawStdEncoding.DecodeString(encoded)
		if err != nil {
			return "", fmt.Errorf("invalid base64: %w", err)
		}
	}
	if len(dec) > maxDecoded {
		return "", fmt.Errorf("decoded length %d exceeds %d bytes", len(dec), maxDecoded)
	}
	if !utf8.Valid(dec) {
		return "", errors.New("decoded bytes are not valid UTF-8")
	}
	text := string(dec)
	if containsControlRune(text) {
		return "", errors.New("decoded text contains control character")
	}
	return text, nil
}

func isValidOSC7501Segment(s string) bool {
	if len(s) == 0 || len(s) > MaxOSC7501IDSegmentBytes {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '+' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func isLowerASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

func isValidOSCValueChars(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == ',' || c == '+' || c == '/' || c == '=' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// BoardStatusSummary holds aggregate state projected by rex-bots UI into Rex's
// native sidebar and tab indicators via OSC 7501 sub-records.
type BoardStatusSummary struct {
	RunningWorkers     int
	NeedsYouCount      int
	FirstNeedsYouKind  OSCKind
	FirstNeedsYouTitle string
}

// BoardStatusRecords returns the ordered OSC 7501 records representing summary.
// The root record (id="") is updated alongside child records (id=workers,
// id=needs-you) so transitioning from idle -> active/blocked never leaves a
// stale root `state=idle` record behind (note: `state=clear` with no id would
// wipe all child records per OSC 7501 spec, so the root record reflects the
// aggregate state directly).
func BoardStatusRecords(summary BoardStatusSummary) []OSC7501Record {
	if summary.NeedsYouCount <= 0 && summary.RunningWorkers <= 0 {
		return []OSC7501Record{
			{State: OSCStateClear, ID: RecordIDNeedsYou},
			{State: OSCStateClear, ID: RecordIDWorkers},
			{State: OSCStateIdle, App: DefaultOSC7501App},
		}
	}

	root := OSC7501Record{
		State: OSCStateWorking,
		App:   DefaultOSC7501App,
		Msg:   fmt.Sprintf("%d running", summary.RunningWorkers),
	}
	if summary.NeedsYouCount > 0 {
		kind := summary.FirstNeedsYouKind
		if !kind.Valid() {
			kind = OSCKindQuestion
		}
		root = OSC7501Record{
			State: OSCStateBlocked,
			Kind:  kind,
			App:   DefaultOSC7501App,
			Msg:   fmt.Sprintf("%d needs you", summary.NeedsYouCount),
		}
	}

	recs := []OSC7501Record{root}
	if summary.RunningWorkers > 0 {
		recs = append(recs, OSC7501Record{
			State: OSCStateWorking,
			App:   DefaultOSC7501App,
			ID:    RecordIDWorkers,
			Title: "Workers",
			Msg:   fmt.Sprintf("%d running", summary.RunningWorkers),
		})
	} else {
		recs = append(recs, OSC7501Record{
			State: OSCStateClear,
			ID:    RecordIDWorkers,
		})
	}

	if summary.NeedsYouCount > 0 {
		kind := summary.FirstNeedsYouKind
		if !kind.Valid() {
			kind = OSCKindQuestion
		}
		first := SanitizeOSC7501Text(summary.FirstNeedsYouTitle, 160)
		if first == "" {
			first = "Action required"
		}
		msg := first
		if summary.NeedsYouCount > 1 {
			msg = fmt.Sprintf("%s (+%d more)", first, summary.NeedsYouCount-1)
		}
		recs = append(recs, OSC7501Record{
			State: OSCStateBlocked,
			Kind:  kind,
			App:   DefaultOSC7501App,
			ID:    RecordIDNeedsYou,
			Title: fmt.Sprintf("Needs You (%d)", summary.NeedsYouCount),
			Msg:   msg,
		})
	} else {
		recs = append(recs, OSC7501Record{
			State: OSCStateClear,
			ID:    RecordIDNeedsYou,
		})
	}

	return recs
}

// FormatBoardStatusSequences renders BoardStatusRecords into OSC 7501 sequences.
func FormatBoardStatusSequences(summary BoardStatusSummary) ([]string, error) {
	recs := BoardStatusRecords(summary)
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		seq, err := FormatOSC7501(r)
		if err != nil {
			return nil, err
		}
		out = append(out, seq)
	}
	return out, nil
}

// StatusEmitter writes OSC 7501 sequences to a terminal io.Writer while
// deduplicating unchanged per-record sequences to prevent redundant writes.
type StatusEmitter struct {
	mu   sync.Mutex
	w    io.Writer
	last map[string]string
}

// NewStatusEmitter creates an OSC 7501 emitter bound to w. If w is nil,
// Emit calls are no-ops.
func NewStatusEmitter(w io.Writer) *StatusEmitter {
	return &StatusEmitter{
		w:    w,
		last: make(map[string]string),
	}
}

// EmitBoardStatus emits only changed OSC 7501 records for summary.
func (e *StatusEmitter) EmitBoardStatus(summary BoardStatusSummary) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.w == nil {
		return nil
	}
	recs := BoardStatusRecords(summary)
	var buf strings.Builder
	pending := make(map[string]string, len(recs))
	for _, rec := range recs {
		seq, err := FormatOSC7501(rec)
		if err != nil {
			return err
		}
		key := rec.ID
		if e.last[key] == seq {
			continue
		}
		buf.WriteString(seq)
		pending[key] = seq
	}
	if buf.Len() == 0 {
		return nil
	}
	if _, err := io.WriteString(e.w, buf.String()); err != nil {
		return err
	}
	for k, v := range pending {
		e.last[k] = v
	}
	return nil
}

// Clear clears all emitted rex-bots OSC 7501 records and resets deduplication.
func (e *StatusEmitter) Clear() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.w == nil {
		return nil
	}
	seq, err := FormatOSC7501(OSC7501Record{State: OSCStateClear})
	if err != nil {
		return err
	}
	if _, err := io.WriteString(e.w, seq); err != nil {
		return err
	}
	clear(e.last)
	return nil
}
