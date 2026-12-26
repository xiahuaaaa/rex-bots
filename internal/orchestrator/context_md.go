package orchestrator

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"time"

	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

const (
	// ContextSoftLimitBytes triggers automatic tidy/archiving of mutable sections
	// into context-archive.md while preserving locked sections byte-for-byte.
	ContextSoftLimitBytes = 12 * 1024

	// ContextHardLimitBytes is the strict maximum size for context.md even after
	// tidying mutable sections.
	ContextHardLimitBytes = 32 * 1024

	// minRetainedMutableEntries keeps at least this many recent entries per
	// mutable section during tidy so current context remains useful.
	minRetainedMutableEntries = 3
)

// MarkdownSection represents a top-level `## ` section in context.md.
type MarkdownSection struct {
	HeadingLine string // exact heading line, e.g. "## 3. Decided (Locked)"
	Heading     string // heading text without leading "## ", e.g. "3. Decided (Locked)"
	Body        string // exact raw body after heading line up to next "## " or EOF
	Raw         string // exact raw slice (HeadingLine + "\n" + Body)
}

// MarkdownDoc represents a parsed context.md split into preamble + `## ` sections.
type MarkdownDoc struct {
	Preamble string
	Sections []MarkdownSection
}

// ParseMarkdownSections parses Markdown into preamble and top-level `## `
// sections while properly tracking fenced code blocks (``` or ~~~) so `## `
// lines inside code fences never split sections.
func ParseMarkdownSections(content string) MarkdownDoc {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	var (
		doc            MarkdownDoc
		preambleLines  []string
		curHeadingLine string
		curHeading     string
		curBodyLines   []string
		inSection      bool

		inFence   bool
		fenceChar byte
		fenceLen  int
	)

	flushSection := func() {
		if !inSection {
			return
		}
		body := strings.Join(curBodyLines, "\n")
		raw := curHeadingLine + "\n" + body
		doc.Sections = append(doc.Sections, MarkdownSection{
			HeadingLine: curHeadingLine,
			Heading:     curHeading,
			Body:        body,
			Raw:         raw,
		})
	}

	for _, line := range lines {
		// Track fenced code blocks (CommonMark: optional up to 3 leading spaces,
		// 3+ backticks or tildes).
		if fc, fl, ok := parseFenceLine(line); ok {
			if !inFence {
				inFence = true
				fenceChar = fc
				fenceLen = fl
			} else if fc == fenceChar && fl >= fenceLen && strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), string(fc))) == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
		} else if !inFence && strings.HasPrefix(line, "## ") {
			if !inSection {
				doc.Preamble = strings.Join(preambleLines, "\n")
			} else {
				flushSection()
			}
			inSection = true
			curHeadingLine = line
			curHeading = strings.TrimSpace(strings.TrimPrefix(line, "## "))
			curBodyLines = nil
			continue
		}

		if !inSection {
			preambleLines = append(preambleLines, line)
		} else {
			curBodyLines = append(curBodyLines, line)
		}
	}

	if !inSection {
		doc.Preamble = strings.Join(preambleLines, "\n")
	} else {
		flushSection()
	}
	return doc
}

func parseFenceLine(line string) (byte, int, bool) {
	// Allow up to 3 leading spaces.
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) {
		return 0, 0, false
	}
	ch := line[i]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	count := j - i
	if count < 3 {
		return 0, 0, false
	}
	// Backtick info strings cannot contain backticks.
	if ch == '`' && strings.ContainsRune(line[j:], '`') {
		return 0, 0, false
	}
	return ch, count, true
}

func normalizeHeadingKey(h string) string {
	s := strings.TrimSpace(h)
	s = strings.TrimLeft(s, "#")
	return strings.ToLower(strings.TrimSpace(s))
}

// Render reconstructs the Markdown document from preamble and sections,
// preserving untouched sections byte-for-byte.
func (d MarkdownDoc) Render() string {
	var b strings.Builder
	if d.Preamble != "" {
		b.WriteString(d.Preamble)
		if len(d.Sections) > 0 {
			b.WriteByte('\n')
		}
	}
	for i, sec := range d.Sections {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(sec.Raw)
	}
	return b.String()
}

// ToSectionPatches converts parsed sections into IPC SectionPatch items for
// rich 409 conflict payloads.
func (d MarkdownDoc) ToSectionPatches() []ipc.SectionPatch {
	out := make([]ipc.SectionPatch, 0, len(d.Sections))
	for _, sec := range d.Sections {
		out = append(out, ipc.SectionPatch{
			Heading: sec.Heading,
			Content: strings.TrimRight(sec.Body, "\n"),
		})
	}
	return out
}

// MergeMarkdownSections applies surgical section patches onto existing
// context.md content, preserving all untouched sections byte-for-byte.
func MergeMarkdownSections(existing string, patches []ipc.SectionPatch) string {
	doc := ParseMarkdownSections(existing)
	for _, patch := range patches {
		key := normalizeHeadingKey(patch.Heading)
		if key == "" {
			continue
		}
		cleanBody := strings.ReplaceAll(patch.Content, "\r\n", "\n")
		cleanBody = strings.TrimRight(cleanBody, "\n") + "\n"

		matched := false
		for i := range doc.Sections {
			if normalizeHeadingKey(doc.Sections[i].Heading) == key {
				// Preserve trailing blank line separation between sections.
				body := cleanBody
				if i < len(doc.Sections)-1 && !strings.HasSuffix(body, "\n\n") {
					body += "\n"
				}
				doc.Sections[i].Body = body
				doc.Sections[i].Raw = doc.Sections[i].HeadingLine + "\n" + body
				matched = true
				break
			}
		}
		if !matched {
			headingText := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(patch.Heading), "#"))
			headingLine := "## " + headingText
			// Ensure previous section ends with a blank line before appending.
			if n := len(doc.Sections); n > 0 && !strings.HasSuffix(doc.Sections[n-1].Raw, "\n\n") {
				if strings.HasSuffix(doc.Sections[n-1].Raw, "\n") {
					doc.Sections[n-1].Body += "\n"
					doc.Sections[n-1].Raw += "\n"
				} else {
					doc.Sections[n-1].Body += "\n\n"
					doc.Sections[n-1].Raw += "\n\n"
				}
			}
			doc.Sections = append(doc.Sections, MarkdownSection{
				HeadingLine: headingLine,
				Heading:     headingText,
				Body:        cleanBody,
				Raw:         headingLine + "\n" + cleanBody,
			})
		}
	}
	return doc.Render()
}

// IsLockedContextSection reports whether a section heading is locked and must
// remain byte-for-byte invariant across automatic tidy/archiving.
func IsLockedContextSection(heading string) bool {
	lower := strings.ToLower(strings.TrimSpace(heading))
	return strings.Contains(lower, "(locked)") ||
		strings.Contains(lower, "decided") ||
		strings.Contains(lower, "open questions")
}

// TidySpaceContext enforces softLimit (12 KiB) and hardLimit (32 KiB) on
// context.md. When content exceeds softLimit, older lines from non-locked
// sections are moved to archivedChunk (for context-archive.md), and
// byte-for-byte invariance of every locked section is asserted before returning.
func TidySpaceContext(content string, softLimit, hardLimit int, now time.Time) (tidied string, archivedChunk string, didTidy bool, err error) {
	if softLimit <= 0 {
		softLimit = ContextSoftLimitBytes
	}
	if hardLimit <= 0 {
		hardLimit = ContextHardLimitBytes
	}
	if len(content) <= softLimit {
		return content, "", false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	doc := ParseMarkdownSections(content)

	// Snapshot exact raw bytes of every locked section BEFORE tidy.
	lockedBefore := make(map[string][]byte)
	for _, sec := range doc.Sections {
		if IsLockedContextSection(sec.Heading) {
			lockedBefore[normalizeHeadingKey(sec.Heading)] = []byte(sec.Raw)
		}
	}

	var archivedBuf strings.Builder
	archivedAny := false

	// Archive older lines from non-locked mutable sections until size <= softLimit.
	for i := range doc.Sections {
		if len(doc.Render()) <= softLimit {
			break
		}
		sec := &doc.Sections[i]
		if IsLockedContextSection(sec.Heading) {
			continue
		}

		bodyLines := strings.Split(strings.TrimRight(sec.Body, "\n"), "\n")
		if len(bodyLines) <= minRetainedMutableEntries {
			continue
		}

		// Keep the most recent lines; move older lines to archive.
		keepCount := minRetainedMutableEntries
		cutIdx := len(bodyLines) - keepCount
		if cutIdx <= 0 {
			continue
		}

		// Avoid splitting inside a fenced code block by walking cutIdx out of any open fence.
		cutIdx = adjustCutOutsideFence(bodyLines, cutIdx)
		if cutIdx <= 0 {
			continue
		}

		archivedLines := bodyLines[:cutIdx]
		keptLines := bodyLines[cutIdx:]

		if !archivedAny {
			archivedBuf.WriteString(fmt.Sprintf("\n## Archived %s\n", now.UTC().Format(time.RFC3339)))
			archivedAny = true
		}
		archivedBuf.WriteString(fmt.Sprintf("\n### %s\n", sec.Heading))
		archivedBuf.WriteString(strings.Join(archivedLines, "\n"))
		archivedBuf.WriteByte('\n')

		notice := fmt.Sprintf("- _(Archived %d older line(s) to context-archive.md on %s.)_\n", len(archivedLines), now.UTC().Format("2006-01-02"))
		newBody := notice + strings.Join(keptLines, "\n") + "\n"
		if i < len(doc.Sections)-1 {
			newBody += "\n"
		}
		sec.Body = newBody
		sec.Raw = sec.HeadingLine + "\n" + newBody
	}

	tidied = doc.Render()

	// Assert byte-for-byte invariance of all locked sections after tidy.
	afterDoc := ParseMarkdownSections(tidied)
	lockedAfter := make(map[string][]byte)
	for _, sec := range afterDoc.Sections {
		if IsLockedContextSection(sec.Heading) {
			lockedAfter[normalizeHeadingKey(sec.Heading)] = []byte(sec.Raw)
		}
	}
	if len(lockedAfter) != len(lockedBefore) {
		return "", "", false, errors.New("orchestrator: locked-section count changed during context.md tidy")
	}
	for k, beforeBytes := range lockedBefore {
		afterBytes, ok := lockedAfter[k]
		if !ok || !bytes.Equal(beforeBytes, afterBytes) {
			return "", "", false, fmt.Errorf("orchestrator: locked-section byte invariance violated for %q during tidy", k)
		}
	}

	if len(tidied) > hardLimit {
		return "", "", false, fmt.Errorf("%w: context.md exceeds hard limit (%d > %d bytes) even after tidying mutable sections", store.ErrInvalidInput, len(tidied), hardLimit)
	}

	return tidied, archivedBuf.String(), archivedAny, nil
}

func adjustCutOutsideFence(lines []string, cutIdx int) int {
	inFence := false
	var fenceChar byte
	fenceLen := 0
	lastSafe := 0
	for i := 0; i < len(lines) && i < cutIdx; i++ {
		if fc, fl, ok := parseFenceLine(lines[i]); ok {
			if !inFence {
				inFence = true
				fenceChar = fc
				fenceLen = fl
			} else if fc == fenceChar && fl >= fenceLen && strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(lines[i]), string(fc))) == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
				lastSafe = i + 1
			}
			continue
		}
		if !inFence {
			lastSafe = i + 1
		}
	}
	if !inFence {
		return cutIdx
	}
	return lastSafe
}
