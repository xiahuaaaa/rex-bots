package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	machineCheckMaxFindings      = 20
	machineCheckMaxUntrackedSize = 256 * 1024

	// trivialDocsMaxChangedLines defines the upper bound (insertions + deletions)
	// for zero-risk pure documentation changes that may skip heavy auto-review.
	trivialDocsMaxChangedLines = 40
)

// IsTrivialDocOnlyChange returns true iff:
//  1. At least one file was changed (tracked or untracked) relative to baseRef;
//  2. Every changed file is a pure documentation file (*.md, *.txt, or docs/**)
//     and NOT a code, script, or config file;
//  3. Total added + deleted lines across all changed/untracked files is <= 40;
//  4. Zero-token machine check passed (no missing files, no placeholders).
func IsTrivialDocOnlyChange(ctx context.Context, cwd, baseRef string, mcRep MachineCheckReport) bool {
	if !mcRep.Passed || mcRep.HasHardPlaceholder {
		return false
	}
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return false
	}
	ref := strings.TrimSpace(baseRef)
	if ref == "" {
		ref = "HEAD"
	}

	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	seenFiles := make(map[string]struct{})
	totalLines := 0

	// 1. Tracked file changes via git diff --numstat.
	if numstat, err := gitRunOutput(cmdCtx, cwd, "diff", "--numstat", ref); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(numstat), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			fields := strings.Split(line, "\t")
			if len(fields) < 3 {
				continue
			}
			// Binary files report "-" in numstat -> never trivial doc-only.
			if fields[0] == "-" || fields[1] == "-" {
				return false
			}
			addN, errA := strconv.Atoi(strings.TrimSpace(fields[0]))
			delN, errD := strconv.Atoi(strings.TrimSpace(fields[1]))
			if errA != nil || errD != nil {
				return false
			}
			relPath := strings.TrimSpace(fields[len(fields)-1])
			if !isPureDocPath(relPath) {
				return false
			}
			seenFiles[relPath] = struct{}{}
			totalLines += addN + delN
			if totalLines > trivialDocsMaxChangedLines {
				return false
			}
		}
	}

	// 2. Untracked non-ignored files.
	if untrackedOut, err := gitRunOutput(cmdCtx, cwd, "ls-files", "--others", "--exclude-standard"); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(untrackedOut), "\n") {
			relPath := strings.TrimSpace(line)
			if relPath == "" {
				continue
			}
			if !isPureDocPath(relPath) {
				return false
			}
			seenFiles[relPath] = struct{}{}
			raw, rErr := os.ReadFile(filepath.Join(cwd, filepath.FromSlash(relPath)))
			if rErr != nil || !utf8.Valid(raw) {
				return false
			}
			if len(raw) > 0 {
				lines := strings.Count(string(raw), "\n")
				if !strings.HasSuffix(string(raw), "\n") {
					lines++
				}
				totalLines += lines
				if totalLines > trivialDocsMaxChangedLines {
					return false
				}
			}
		}
	}

	return len(seenFiles) > 0 && totalLines <= trivialDocsMaxChangedLines
}

func isPureDocPath(relPath string) bool {
	norm := filepath.ToSlash(filepath.Clean(strings.TrimSpace(relPath)))
	if norm == "" || norm == "." || strings.HasPrefix(norm, "../") {
		return false
	}
	lower := strings.ToLower(norm)
	ext := strings.ToLower(filepath.Ext(lower))

	// Explicitly allow pure prose documentation extensions anywhere.
	if ext == ".md" || ext == ".txt" {
		return true
	}
	// Inside docs/**, allow only doc/text extensions (never scripts, code, or config files!).
	if strings.HasPrefix(lower, "docs/") {
		switch ext {
		case ".md", ".txt", ".rst", ".adoc":
			return true
		default:
			return false
		}
	}
	return false
}

// MachineCheckFinding represents a single zero-token pre-delivery finding.
type MachineCheckFinding struct {
	File    string `json:"file"`
	Line    int    `json:"line,omitempty"`
	Kind    string `json:"kind"` // "missing_file" | "placeholder"
	Pattern string `json:"pattern"`
	Snippet string `json:"snippet,omitempty"`
}

// MachineCheckReport summarizes the local zero-token pre-delivery code check (Bunny §4.2).
type MachineCheckReport struct {
	Passed             bool                  `json:"passed"`
	HasHardPlaceholder bool                  `json:"has_hard_placeholder"`
	CheckedFiles       int                   `json:"checked_files"`
	MissingFiles       []string              `json:"missing_files,omitempty"`
	Findings           []MachineCheckFinding `json:"findings,omitempty"`
	Summary            string                `json:"summary"`
}

type placeholderPattern struct {
	label string
	re    *regexp.Regexp
}

var hardPlaceholderPatterns = []placeholderPattern{
	{label: "TODO: implement", re: regexp.MustCompile(`(?i)\bTODO(?:\([^)]*\))?\s*:\s*implement\b`)},
	{label: "FIXME", re: regexp.MustCompile(`\bFIXME\b(?:\s*[:(]|\s|$)`)},
	{label: `panic("not implemented")`, re: regexp.MustCompile(`(?i)\bpanic\s*\(\s*["'\x60](?:not\s+implemented|unimplemented|todo)["'\x60]\s*\)`)},
	{label: "NotImplementedError", re: regexp.MustCompile(`\bNotImplementedError\b`)},
	{label: "unimplemented!()", re: regexp.MustCompile(`\b(?:unimplemented|todo)!\s*\(`)},
	{label: "PLACEHOLDER", re: regexp.MustCompile(`\bPLACEHOLDER\b`)},
}

var diffHunkHeaderRe = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

// runMachineCheck performs a pure local, 0-token verification on changed and
// untracked files in cwd relative to baseRef:
//  1. Verifies all non-deleted changed files actually exist on disk.
//  2. Scans added `+` lines (and untracked new text files) for high-confidence
//     incomplete placeholder markers (TODO: implement, FIXME,
//     panic("not implemented"), NotImplementedError, PLACEHOLDER).
func runMachineCheck(ctx context.Context, cwd, baseRef string) MachineCheckReport {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return MachineCheckReport{Passed: true, Summary: "PASS (0 files)"}
	}
	info, err := os.Stat(cwd)
	if err != nil || !info.IsDir() {
		return MachineCheckReport{Passed: true, Summary: "PASS (0 files)"}
	}

	ref := strings.TrimSpace(baseRef)
	if ref == "" {
		ref = "HEAD"
	}

	cmdCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	existingFiles := make(map[string]struct{})

	// 1. Collect tracked changed files from git diff --name-status.
	if nameStatus, err := gitRunOutput(cmdCtx, cwd, "diff", "--name-status", ref); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(nameStatus), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			fields := strings.Split(line, "\t")
			if len(fields) < 2 {
				continue
			}
			status := strings.TrimSpace(fields[0])
			if strings.HasPrefix(status, "D") {
				// Deleted files are intentionally absent on disk.
				continue
			}
			relPath := strings.TrimSpace(fields[len(fields)-1])
			if relPath != "" {
				existingFiles[relPath] = struct{}{}
			}
		}
	}

	// 2. Collect untracked non-ignored files.
	var untrackedFiles []string
	if untrackedOut, err := gitRunOutput(cmdCtx, cwd, "ls-files", "--others", "--exclude-standard"); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(untrackedOut), "\n") {
			relPath := strings.TrimSpace(line)
			if relPath == "" {
				continue
			}
			existingFiles[relPath] = struct{}{}
			untrackedFiles = append(untrackedFiles, relPath)
		}
	}

	sortedFiles := make([]string, 0, len(existingFiles))
	for f := range existingFiles {
		sortedFiles = append(sortedFiles, f)
	}
	sort.Strings(sortedFiles)

	rep := MachineCheckReport{
		CheckedFiles: len(sortedFiles),
	}

	// 3. Verify every non-deleted changed file exists on disk.
	for _, rel := range sortedFiles {
		abs := filepath.Join(cwd, filepath.FromSlash(rel))
		if _, sErr := os.Stat(abs); sErr != nil {
			rep.MissingFiles = append(rep.MissingFiles, rel)
			if len(rep.Findings) < machineCheckMaxFindings {
				rep.Findings = append(rep.Findings, MachineCheckFinding{
					File:    rel,
					Kind:    "missing_file",
					Pattern: "file_missing_on_disk",
					Snippet: sErr.Error(),
				})
			}
		}
	}

	// 4. Scan added lines in git diff -U0 against baseRef.
	if diffOut, err := gitRunOutput(cmdCtx, cwd, "diff", "-U0", "--no-color", ref); err == nil && diffOut != "" {
		scanUnifiedDiffAddedLines(diffOut, &rep)
	}

	// 5. Scan untracked new files (which do not appear in git diff).
	sort.Strings(untrackedFiles)
	for _, rel := range untrackedFiles {
		if len(rep.Findings) >= machineCheckMaxFindings {
			break
		}
		abs := filepath.Join(cwd, filepath.FromSlash(rel))
		fi, sErr := os.Stat(abs)
		if sErr != nil || fi.IsDir() || fi.Size() > machineCheckMaxUntrackedSize {
			continue
		}
		raw, rErr := os.ReadFile(abs)
		if rErr != nil || !utf8.Valid(raw) || strings.ContainsRune(string(raw), '\x00') {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		for idx, line := range lines {
			if len(rep.Findings) >= machineCheckMaxFindings {
				break
			}
			if pat, matched := matchHardPlaceholder(line); matched {
				rep.HasHardPlaceholder = true
				rep.Findings = append(rep.Findings, MachineCheckFinding{
					File:    rel,
					Line:    idx + 1,
					Kind:    "placeholder",
					Pattern: pat,
					Snippet: trimSnippet(line, 120),
				})
			}
		}
	}

	rep.Passed = len(rep.MissingFiles) == 0 && !rep.HasHardPlaceholder
	rep.Summary = formatMachineCheckSummary(rep)
	return rep
}

func scanUnifiedDiffAddedLines(diffText string, rep *MachineCheckReport) {
	var (
		curFile string
		curLine int
	)
	for _, rawLine := range strings.Split(strings.ReplaceAll(diffText, "\r\n", "\n"), "\n") {
		if len(rep.Findings) >= machineCheckMaxFindings {
			return
		}
		switch {
		case strings.HasPrefix(rawLine, "+++ b/"):
			curFile = strings.TrimSpace(strings.TrimPrefix(rawLine, "+++ b/"))
			curLine = 0
		case strings.HasPrefix(rawLine, "+++ /dev/null"):
			curFile = ""
			curLine = 0
		case strings.HasPrefix(rawLine, "@@ "):
			if m := diffHunkHeaderRe.FindStringSubmatch(rawLine); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil {
					curLine = n
				}
			}
		case strings.HasPrefix(rawLine, "+") && !strings.HasPrefix(rawLine, "+++"):
			if curFile == "" {
				continue
			}
			added := rawLine[1:]
			if pat, matched := matchHardPlaceholder(added); matched {
				rep.HasHardPlaceholder = true
				rep.Findings = append(rep.Findings, MachineCheckFinding{
					File:    curFile,
					Line:    curLine,
					Kind:    "placeholder",
					Pattern: pat,
					Snippet: trimSnippet(added, 120),
				})
			}
			if curLine > 0 {
				curLine++
			}
		}
	}
}

func matchHardPlaceholder(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", false
	}
	for _, p := range hardPlaceholderPatterns {
		if p.re.MatchString(trimmed) {
			return p.label, true
		}
	}
	return "", false
}

func trimSnippet(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}

func formatMachineCheckSummary(rep MachineCheckReport) string {
	if rep.Passed {
		return fmt.Sprintf("PASS (%d files)", rep.CheckedFiles)
	}
	var parts []string
	if len(rep.MissingFiles) > 0 {
		parts = append(parts, fmt.Sprintf("%d missing file(s)", len(rep.MissingFiles)))
	}
	placeholderCount := 0
	for _, f := range rep.Findings {
		if f.Kind == "placeholder" {
			placeholderCount++
		}
	}
	if placeholderCount > 0 {
		parts = append(parts, fmt.Sprintf("%d placeholder(s)", placeholderCount))
	}
	return fmt.Sprintf("FAIL (%d files: %s)", rep.CheckedFiles, strings.Join(parts, ", "))
}

func formatMachineCheckReworkFeedback(rep MachineCheckReport) string {
	var b strings.Builder
	b.WriteString("Zero-token pre-delivery machine check found incomplete placeholder code. Please complete these items before submitting for review:\n")
	for _, f := range rep.Findings {
		if f.Kind != "placeholder" {
			continue
		}
		if f.Line > 0 {
			b.WriteString(fmt.Sprintf("- %s:%d [%s]: %s\n", f.File, f.Line, f.Pattern, f.Snippet))
		} else {
			b.WriteString(fmt.Sprintf("- %s [%s]: %s\n", f.File, f.Pattern, f.Snippet))
		}
	}
	return strings.TrimSpace(b.String())
}
