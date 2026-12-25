package tui

import (
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
)

const (
	dragMotionThreshold = 2
	osc52Prefix         = "\x1b]52;c;"
	osc52Terminator     = "\a"
)

// dragState tracks left-button drag selection across rendered terminal cells.
type dragState struct {
	active   bool
	dragging bool
	anchorX  int
	anchorY  int
	curX     int
	curY     int
	// Optional horizontal pane clip bounds [minX, maxX] (when maxX > minX)
	// so multi-line drags inside one side-by-side pane never sweep text from
	// adjacent panes (e.g. left SPACES sidebar leaking into Main Board copies).
	clipMinX int
	clipMaxX int
}

func (d dragState) normalizedBounds() (x1, y1, x2, y2 int) {
	if d.anchorY < d.curY || (d.anchorY == d.curY && d.anchorX <= d.curX) {
		return d.anchorX, d.anchorY, d.curX, d.curY
	}
	return d.curX, d.curY, d.anchorX, d.anchorY
}

func (d dragState) lineColumnBounds(y, y1, y2, x1, x2, lineMaxCol int) (startCol, endCol int) {
	minCol := 0
	maxCol := lineMaxCol
	if d.clipMaxX > d.clipMinX {
		if d.clipMinX > minCol {
			minCol = d.clipMinX
		}
		if d.clipMaxX < maxCol {
			maxCol = d.clipMaxX
		}
	}
	startCol = minCol
	endCol = maxCol
	if y == y1 && x1 > startCol {
		startCol = x1
	}
	if y == y2 && x2 < endCol {
		endCol = x2
	}
	if startCol < 0 {
		startCol = 0
	}
	return startCol, endCol
}

func (d dragState) manhattanDistance(x, y int) int {
	dx := x - d.anchorX
	if dx < 0 {
		dx = -dx
	}
	dy := y - d.anchorY
	if dy < 0 {
		dy = -dy
	}
	return dx + dy
}

// lineCell maps one visual display column of an ANSI-styled line back to its
// grapheme/rune and exact byte range inside the original line string.
type lineCell struct {
	colStart int
	colEnd   int // exclusive
	byteFrom int
	byteTo   int
	text     string
	width    int
	isBorder bool
}

// parseStyledLine breaks a single ANSI-styled terminal line into visual cell
// spans while preserving exact byte offsets of visible characters so reverse-video
// highlighting never splits an ANSI escape sequence or a double-width CJK rune.
func parseStyledLine(line string) []lineCell {
	var cells []lineCell
	col := 0
	i := 0
	n := len(line)
	for i < n {
		if line[i] == 0x1b {
			i = skipANSISequence(line, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(line[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		// Attach trailing combining/variation-selector runes (e.g. U+FE0F) to the base cell.
		end := i + size
		for end < n && line[end] != 0x1b {
			nr, nsize := utf8.DecodeRuneInString(line[end:])
			if nr == utf8.RuneError && nsize == 1 {
				break
			}
			if isCombiningOrVariationRune(nr) {
				end += nsize
				continue
			}
			break
		}
		txt := line[i:end]
		w := lipgloss.Width(txt)
		if w <= 0 {
			// Zero-width rune: attach to previous cell if present.
			if len(cells) > 0 {
				cells[len(cells)-1].byteTo = end
				cells[len(cells)-1].text += txt
			}
			i = end
			continue
		}
		cells = append(cells, lineCell{
			colStart: col,
			colEnd:   col + w,
			byteFrom: i,
			byteTo:   end,
			text:     txt,
			width:    w,
			isBorder: isBoxBorderRune(r) && len([]rune(txt)) == 1,
		})
		col += w
		i = end
	}
	return cells
}

// skipANSISequence advances past one CSI (`ESC [`), OSC (`ESC ]`), or 2-byte ESC sequence.
func skipANSISequence(s string, i int) int {
	n := len(s)
	if i+1 >= n {
		return n
	}
	switch s[i+1] {
	case '[': // CSI: ESC [ params intermediate final (0x40-0x7E)
		j := i + 2
		for j < n {
			b := s[j]
			j++
			if b >= 0x40 && b <= 0x7E {
				return j
			}
		}
		return n
	case ']': // OSC: terminated by BEL (0x07) or ST (ESC \)
		j := i + 2
		for j < n {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < n && s[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return n
	default:
		return i + 2
	}
}

func isCombiningOrVariationRune(r rune) bool {
	return (r >= 0x0300 && r <= 0x036F) ||
		(r >= 0xFE00 && r <= 0xFE0F) ||
		r == 0x200D
}

func isBoxBorderRune(r rune) bool {
	switch r {
	case '│', '┃', '║', '╭', '╮', '╰', '╯', '┌', '┐', '└', '┘', '─', '━', '═', '├', '┤', '┬', '┴', '┼':
		return true
	default:
		return false
	}
}

// extractSelectionFromFrame extracts plain UTF-8 text from frame for the drag
// range d. It strips ANSI escape sequences, preserves double-width CJK runes
// cleanly, trims box-drawing borders at line edges, and trims trailing spaces
// on each line.
func extractSelectionFromFrame(frame string, d dragState) string {
	lines := strings.Split(frame, "\n")
	if len(lines) == 0 {
		return ""
	}
	x1, y1, x2, y2 := d.normalizedBounds()
	if y1 < 0 {
		y1 = 0
	}
	if y2 >= len(lines) {
		y2 = len(lines) - 1
	}
	if y1 > y2 {
		return ""
	}

	var outLines []string
	for y := y1; y <= y2; y++ {
		cells := parseStyledLine(lines[y])
		if len(cells) == 0 {
			if y > y1 && y < y2 {
				outLines = append(outLines, "")
			}
			continue
		}
		startCol, endCol := d.lineColumnBounds(y, y1, y2, x1, x2, cells[len(cells)-1].colEnd-1)
		if endCol < startCol {
			continue
		}

		var picked []lineCell
		for _, c := range cells {
			// Include any cell whose column span intersects [startCol, endCol].
			if c.colEnd > startCol && c.colStart <= endCol {
				picked = append(picked, c)
			}
		}

		// Strip leading/trailing box-drawing border cells (and adjacent border padding spaces
		// only when a border cell was actually present at that edge).
		trimmedLeftBorder := false
		for len(picked) > 0 && picked[0].isBorder {
			picked = picked[1:]
			trimmedLeftBorder = true
		}
		if trimmedLeftBorder {
			for len(picked) > 0 && picked[0].text == " " {
				picked = picked[1:]
			}
		}

		for len(picked) > 0 && picked[len(picked)-1].isBorder {
			picked = picked[:len(picked)-1]
		}

		// When a cross-line drag spans across two side-by-side panes, drop interior
		// pane divider border glyphs (`│`) and normalize them into a clean separator.
		var lb strings.Builder
		for idx, c := range picked {
			if c.isBorder {
				// Replace interior vertical pane separator with single space if flanked by text.
				if idx > 0 && idx < len(picked)-1 {
					if cur := lb.String(); len(cur) > 0 && cur[len(cur)-1] != ' ' {
						lb.WriteByte(' ')
					}
				}
				continue
			}
			lb.WriteString(c.text)
		}
		lineText := strings.TrimRight(lb.String(), " \t")
		if trimmedLeftBorder {
			lineText = strings.TrimLeft(lineText, " ")
		}
		outLines = append(outLines, lineText)
	}

	// Trim leading/trailing empty border-only lines produced when the drag started on a frame corner.
	for len(outLines) > 0 && outLines[0] == "" {
		outLines = outLines[1:]
	}
	for len(outLines) > 0 && outLines[len(outLines)-1] == "" {
		outLines = outLines[:len(outLines)-1]
	}
	return strings.Join(outLines, "\n")
}

// applyDragHighlight overlays reverse-video SGR (`\x1b[7m` / `\x1b[27m`) onto
// the selected visual cell range of frame without corrupting existing ANSI
// escape sequences or splitting double-width CJK runes.
func applyDragHighlight(frame string, d dragState) string {
	if !d.dragging {
		return frame
	}
	lines := strings.Split(frame, "\n")
	if len(lines) == 0 {
		return frame
	}
	x1, y1, x2, y2 := d.normalizedBounds()
	if y1 < 0 {
		y1 = 0
	}
	if y2 >= len(lines) {
		y2 = len(lines) - 1
	}
	if y1 > y2 {
		return frame
	}

	for y := y1; y <= y2; y++ {
		line := lines[y]
		cells := parseStyledLine(line)
		if len(cells) == 0 {
			continue
		}
		startCol, endCol := d.lineColumnBounds(y, y1, y2, x1, x2, cells[len(cells)-1].colEnd-1)
		if endCol < startCol {
			continue
		}

		// Rebuild the line while wrapping each contiguous selected visible cell run
		// in reverse-video, re-asserting `\x1b[7m` after any embedded SGR reset inside
		// the selected range so highlighting stays continuous across styled spans.
		var out strings.Builder
		out.Grow(len(line) + 32)
		pos := 0
		inRev := false
		for _, c := range cells {
			selected := c.colEnd > startCol && c.colStart <= endCol
			if c.byteFrom > pos {
				// Copy intervening ANSI sequences verbatim.
				inter := line[pos:c.byteFrom]
				if inRev && !selected {
					out.WriteString("\x1b[27m")
					inRev = false
				}
				out.WriteString(inter)
				// An intervening SGR (e.g. \x1b[0m) may clear reverse-video; re-enable if still selected.
				if inRev && selected {
					out.WriteString("\x1b[7m")
				}
			}
			if selected && !inRev {
				out.WriteString("\x1b[7m")
				inRev = true
			} else if !selected && inRev {
				out.WriteString("\x1b[27m")
				inRev = false
			}
			out.WriteString(line[c.byteFrom:c.byteTo])
			pos = c.byteTo
		}
		if inRev {
			out.WriteString("\x1b[27m")
		}
		if pos < len(line) {
			out.WriteString(line[pos:])
		}
		lines[y] = out.String()
	}
	return strings.Join(lines, "\n")
}

// formatOSC52 encodes text into a standard OSC 52 clipboard escape sequence
// recognized by Rex local and Rex Remote terminals.
func formatOSC52(text string) string {
	return osc52Prefix + base64.StdEncoding.EncodeToString([]byte(text)) + osc52Terminator
}

// copyToClipboard writes text via the injected CopyClipboard hook when present;
// otherwise performs dual-channel copy: OSC 52 to StatusWriter (falling back to
// os.Stdout when StatusWriter is nil, e.g. under --no-osc7501) for Rex & Rex
// Remote, plus macOS `pbcopy` when available for guaranteed local host copy.
func (m Model) copyToClipboard(text string) error {
	if text == "" {
		return nil
	}
	if m.cfg.CopyClipboard != nil {
		return m.cfg.CopyClipboard(text)
	}

	var oscErr, pbErr error
	wroteOSC := false
	oscTarget := m.cfg.StatusWriter
	if oscTarget == nil {
		oscTarget = defaultOSC52Writer
	}
	if oscTarget != nil {
		_, oscErr = io.WriteString(oscTarget, formatOSC52(text))
		if oscErr == nil {
			wroteOSC = true
		}
	}

	wrotePB := false
	if runtime.GOOS == "darwin" {
		if pbPath, err := exec.LookPath("pbcopy"); err == nil {
			cmd := exec.Command(pbPath)
			cmd.Stdin = strings.NewReader(text)
			if pbErr = cmd.Run(); pbErr == nil {
				wrotePB = true
			}
		}
	}

	if wroteOSC || wrotePB {
		return nil
	}
	if pbErr != nil {
		return pbErr
	}
	if oscErr != nil {
		return oscErr
	}
	return fmt.Errorf("clipboard unavailable")
}

var defaultOSC52Writer io.Writer = os.Stdout
