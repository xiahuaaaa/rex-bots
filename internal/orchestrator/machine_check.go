package orchestrator

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"rex-bots/internal/store"
)

const (
	machineCheckMaxFindings      = 20
	machineCheckMaxUntrackedSize = 256 * 1024

	// DoneCheckMaxFileBytes is the 32 MiB per-file safety cap for declarative
	// DoneCheck file reads. Files exceeding this cap downgrade to "unchecked".
	DoneCheckMaxFileBytes int64 = 32 * 1024 * 1024

	// trivialDocsMaxChangedLines defines the upper bound (insertions + deletions)
	// for zero-risk pure documentation changes that may skip heavy auto-review.
	trivialDocsMaxChangedLines = 40

	// 3-tier review plan thresholds.
	reviewLightMaxFiles            = 3
	reviewLightMaxDiffBytes        = 1500
	reviewLightMaxSubjectiveChecks = 2
	reviewHeavyDiffBytes           = 200 * 1024
	reviewHeavyComboFiles          = 20
	reviewHeavyComboDiffBytes      = 100 * 1024
)

// DoneCheckStatus enumerates deterministic DoneCheck evaluation outcomes.
const (
	DoneCheckStatusPassed    = "passed"
	DoneCheckStatusFailed    = "failed"
	DoneCheckStatusUnchecked = "unchecked"
)

// DoneCheckResult records the outcome of one declarative 0-token DoneCheck.
type DoneCheckResult struct {
	Kind    string `json:"kind"`
	Path    string `json:"path"`
	Pattern string `json:"pattern,omitempty"`
	Label   string `json:"label,omitempty"`
	Status  string `json:"status"` // "passed" | "failed" | "unchecked"
	Detail  string `json:"detail,omitempty"`
}

// ReviewTier classifies review depth based on real git diff size and remaining
// subjective verification criteria.
type ReviewTier string

const (
	ReviewTierLight    ReviewTier = "light"
	ReviewTierStandard ReviewTier = "standard"
	ReviewTierHeavy    ReviewTier = "heavy"
)

// ReviewPlan captures the size-driven 3-tier review classification and
// tailored reviewer instructions.
type ReviewPlan struct {
	Tier             ReviewTier `json:"tier"`
	ChangedFiles     int        `json:"changed_files"`
	DiffBytes        int        `json:"diff_bytes"`
	SubjectiveChecks int        `json:"subjective_checks"`
	Instructions     string     `json:"instructions"`
}

// ClassifyReviewPlan classifies a change into light, standard, or heavy review
// tiers based on real git diff size and remaining subjective checks.
func ClassifyReviewPlan(changedFiles, diffBytes, subjectiveChecks int) ReviewPlan {
	if changedFiles < 0 {
		changedFiles = 0
	}
	if diffBytes < 0 {
		diffBytes = 0
	}
	if subjectiveChecks < 0 {
		subjectiveChecks = 0
	}

	plan := ReviewPlan{
		ChangedFiles:     changedFiles,
		DiffBytes:        diffBytes,
		SubjectiveChecks: subjectiveChecks,
	}

	switch {
	case diffBytes >= reviewHeavyDiffBytes || (changedFiles >= reviewHeavyComboFiles && diffBytes >= reviewHeavyComboDiffBytes):
		plan.Tier = ReviewTierHeavy
		plan.Instructions = fmt.Sprintf(
			"HEAVY REVIEW PLAN (%d files, %d bytes): Do NOT attempt to ingest the entire diff linearly. Use risk-prioritized sampling: focus first on security boundaries, state/concurrency transitions, public API/schema contracts, and any failed or unchecked Done-When criteria.",
			changedFiles, diffBytes,
		)
	case changedFiles <= reviewLightMaxFiles && diffBytes <= reviewLightMaxDiffBytes && subjectiveChecks <= reviewLightMaxSubjectiveChecks:
		plan.Tier = ReviewTierLight
		plan.Instructions = fmt.Sprintf(
			"LIGHT REVIEW PLAN (%d files, %d bytes, %d subjective check(s)): Perform a fast, concise verification against Goal and remaining criteria without unnecessary ceremony.",
			changedFiles, diffBytes, subjectiveChecks,
		)
	default:
		plan.Tier = ReviewTierStandard
		plan.Instructions = fmt.Sprintf(
			"STANDARD REVIEW PLAN (%d files, %d bytes): Perform a thorough verification of changed files against Goal, Done-When criteria, and edge cases.",
			changedFiles, diffBytes,
		)
	}
	return plan
}

// CountSubjectiveChecks estimates remaining subjective Done-When checks after
// subtracting machine-verified passed DoneChecks.
func CountSubjectiveChecks(doneWhen string, results []DoneCheckResult) int {
	rawLines := strings.Split(strings.ReplaceAll(doneWhen, "\r\n", "\n"), "\n")
	total := 0
	for _, line := range rawLines {
		trimmed := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "-*•0123456789.) "))
		if trimmed != "" {
			total++
		}
	}
	passed := 0
	for _, r := range results {
		if r.Status == DoneCheckStatusPassed {
			passed++
		}
	}
	rem := total - passed
	if rem < 0 {
		return 0
	}
	return rem
}

// EvaluateDoneChecks runs deterministic 0-token local checks (file_exists,
// contains, not_contains, heading) against cwd with a 32 MiB per-file safety
// cap. Unreadable, binary, path-escaping, or oversized files downgrade to
// "unchecked" rather than false-failing.
func EvaluateDoneChecks(cwd string, checks []store.DoneCheck) []DoneCheckResult {
	if len(checks) == 0 {
		return nil
	}
	cleanRoot := filepath.Clean(strings.TrimSpace(cwd))
	results := make([]DoneCheckResult, 0, len(checks))

	for _, chk := range checks {
		kind := strings.ToLower(strings.TrimSpace(chk.Kind))
		relPath := strings.TrimSpace(chk.Path)
		res := DoneCheckResult{
			Kind:    kind,
			Path:    relPath,
			Pattern: chk.Pattern,
			Label:   chk.Label,
		}
		if cleanRoot == "" || relPath == "" {
			res.Status = DoneCheckStatusUnchecked
			res.Detail = "missing workspace root or target path"
			results = append(results, res)
			continue
		}

		absPath, safe := resolveSafeCheckPath(cleanRoot, relPath)
		if !safe {
			res.Status = DoneCheckStatusUnchecked
			res.Detail = "path escapes workspace root"
			results = append(results, res)
			continue
		}

		switch kind {
		case "file_exists":
			_, err := os.Stat(absPath)
			if err == nil {
				res.Status = DoneCheckStatusPassed
				res.Detail = "file exists"
			} else if os.IsNotExist(err) {
				res.Status = DoneCheckStatusFailed
				res.Detail = "file does not exist"
			} else {
				res.Status = DoneCheckStatusUnchecked
				res.Detail = "stat error: " + err.Error()
			}

		case "contains", "not_contains", "heading":
			raw, status, detail := readFileBoundedForCheck(absPath, DoneCheckMaxFileBytes)
			if status != "" {
				res.Status = status
				res.Detail = detail
				results = append(results, res)
				continue
			}
			content := string(raw)
			switch kind {
			case "contains":
				if chk.Pattern == "" {
					res.Status = DoneCheckStatusUnchecked
					res.Detail = "empty contains pattern"
				} else if strings.Contains(content, chk.Pattern) {
					res.Status = DoneCheckStatusPassed
					res.Detail = "pattern matched"
				} else {
					res.Status = DoneCheckStatusFailed
					res.Detail = "pattern not found"
				}
			case "not_contains":
				if chk.Pattern == "" {
					res.Status = DoneCheckStatusUnchecked
					res.Detail = "empty not_contains pattern"
				} else if !strings.Contains(content, chk.Pattern) {
					res.Status = DoneCheckStatusPassed
					res.Detail = "forbidden pattern absent"
				} else {
					res.Status = DoneCheckStatusFailed
					res.Detail = "forbidden pattern found"
				}
			case "heading":
				if strings.TrimSpace(chk.Pattern) == "" {
					res.Status = DoneCheckStatusUnchecked
					res.Detail = "empty heading pattern"
				} else if hasMarkdownHeading(content, chk.Pattern) {
					res.Status = DoneCheckStatusPassed
					res.Detail = "heading found"
				} else {
					res.Status = DoneCheckStatusFailed
					res.Detail = "heading not found"
				}
			}

		default:
			res.Status = DoneCheckStatusUnchecked
			res.Detail = fmt.Sprintf("unsupported check kind %q", chk.Kind)
		}

		results = append(results, res)
	}
	return results
}

func resolveSafeCheckPath(cleanRoot, relPath string) (string, bool) {
	if filepath.IsAbs(relPath) {
		return "", false
	}
	joined := filepath.Clean(filepath.Join(cleanRoot, filepath.FromSlash(relPath)))
	if !isWithinRoot(cleanRoot, joined) {
		return "", false
	}

	realRoot := cleanRoot
	if evalRoot, err := filepath.EvalSymlinks(cleanRoot); err == nil {
		realRoot = filepath.Clean(evalRoot)
	}

	if evalTarget, err := filepath.EvalSymlinks(joined); err == nil {
		evalTarget = filepath.Clean(evalTarget)
		if !isWithinRoot(realRoot, evalTarget) {
			return "", false
		}
		return evalTarget, true
	} else if !os.IsNotExist(err) {
		return "", false
	}

	// Target does not exist (or is a dangling symlink). Reject dangling symlinks
	// conservatively and verify the nearest existing ancestor stays within realRoot.
	if lfi, lErr := os.Lstat(joined); lErr == nil && lfi.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	cur := filepath.Dir(joined)
	for {
		if evalAncestor, err := filepath.EvalSymlinks(cur); err == nil {
			if !isWithinRoot(realRoot, filepath.Clean(evalAncestor)) {
				return "", false
			}
			return joined, true
		}
		parent := filepath.Dir(cur)
		if parent == cur || !isWithinRoot(cleanRoot, parent) {
			return "", false
		}
		cur = parent
	}
}

func isWithinRoot(root, candidate string) bool {
	if candidate == root {
		return true
	}
	prefix := root + string(filepath.Separator)
	return strings.HasPrefix(candidate, prefix)
}

func readFileBoundedForCheck(absPath string, maxBytes int64) ([]byte, string, string) {
	fi, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, DoneCheckStatusFailed, "file does not exist"
		}
		return nil, DoneCheckStatusUnchecked, "stat error: " + err.Error()
	}
	if fi.IsDir() {
		return nil, DoneCheckStatusUnchecked, "target is a directory"
	}
	if !fi.Mode().IsRegular() {
		return nil, DoneCheckStatusUnchecked, "target is not a regular file"
	}
	if fi.Size() > maxBytes {
		return nil, DoneCheckStatusUnchecked, fmt.Sprintf("file exceeds %d byte cap (%d bytes)", maxBytes, fi.Size())
	}
	f, err := os.Open(absPath)
	if err != nil {
		return nil, DoneCheckStatusUnchecked, "read error: " + err.Error()
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, DoneCheckStatusUnchecked, "read error: " + err.Error()
	}
	if int64(len(raw)) > maxBytes {
		return nil, DoneCheckStatusUnchecked, fmt.Sprintf("file exceeds %d byte cap", maxBytes)
	}
	if !utf8.Valid(raw) || strings.ContainsRune(string(raw), '\x00') {
		return nil, DoneCheckStatusUnchecked, "binary or non-UTF-8 file"
	}
	return raw, "", ""
}

func hasMarkdownHeading(content, target string) bool {
	want := normalizeHeadingKey(target)
	if want == "" {
		return false
	}
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	inFence := false
	var fenceChar byte
	fenceLen := 0
	for _, line := range lines {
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
			continue
		}
		if inFence {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "#") {
			continue
		}
		// ATX heading: 1..6 '#' followed by space.
		hashes := 0
		for hashes < len(trimmed) && trimmed[hashes] == '#' {
			hashes++
		}
		if hashes < 1 || hashes > 6 || hashes >= len(trimmed) || trimmed[hashes] != ' ' {
			continue
		}
		headingText := strings.TrimSpace(trimmed[hashes+1:])
		if strings.EqualFold(headingText, want) || normalizeHeadingKey(headingText) == want {
			return true
		}
	}
	return false
}

// FormatDoneChecksForReviewer renders declarative DoneCheck results for the
// auto-reviewer prompt, explicitly marking passed checks as machine-verified
// so the reviewer does not waste tokens re-verifying them.
func FormatDoneChecksForReviewer(results []DoneCheckResult) string {
	if len(results) == 0 {
		return ""
	}
	var b strings.Builder
	for _, r := range results {
		desc := r.Label
		if strings.TrimSpace(desc) == "" {
			if r.Pattern != "" {
				desc = fmt.Sprintf("%s(%s, %q)", r.Kind, r.Path, r.Pattern)
			} else {
				desc = fmt.Sprintf("%s(%s)", r.Kind, r.Path)
			}
		}
		switch r.Status {
		case DoneCheckStatusPassed:
			b.WriteString(fmt.Sprintf("- [PASSED - machine-verified, do not re-verify] %s\n", desc))
		case DoneCheckStatusFailed:
			b.WriteString(fmt.Sprintf("- [FAILED] %s (%s)\n", desc, r.Detail))
		default:
			b.WriteString(fmt.Sprintf("- [UNCHECKED - verify manually if relevant] %s (%s)\n", desc, r.Detail))
		}
	}
	return strings.TrimSpace(b.String())
}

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
	DoneCheckResults   []DoneCheckResult     `json:"done_check_results,omitempty"`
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
	return runMachineCheckWithDoneChecks(ctx, cwd, baseRef, nil)
}

func runMachineCheckWithDoneChecks(ctx context.Context, cwd, baseRef string, doneChecks []store.DoneCheck) MachineCheckReport {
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

	// 6. Evaluate declarative 0-token DoneChecks if configured.
	doneCheckFailed := false
	if len(doneChecks) > 0 {
		rep.DoneCheckResults = EvaluateDoneChecks(cwd, doneChecks)
		for _, r := range rep.DoneCheckResults {
			if r.Status == DoneCheckStatusFailed {
				doneCheckFailed = true
			}
		}
	}

	rep.Passed = len(rep.MissingFiles) == 0 && !rep.HasHardPlaceholder && !doneCheckFailed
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
	failedDoneChecks := 0
	for _, r := range rep.DoneCheckResults {
		if r.Status == DoneCheckStatusFailed {
			failedDoneChecks++
		}
	}
	if failedDoneChecks > 0 {
		parts = append(parts, fmt.Sprintf("%d done_check(s) failed", failedDoneChecks))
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
