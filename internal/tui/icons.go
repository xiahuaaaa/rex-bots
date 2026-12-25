package tui

import (
	"os"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// IconMode selects the inline icon tier rendered by the L2 dashboard.
// Default is IconModeNerd ("nerd"), overridable via Config.IconMode or the
// REX_BOTS_ICONS environment variable ("nerd" | "unicode" | "ascii").
type IconMode string

const (
	IconModeNerd    IconMode = "nerd"
	IconModeUnicode IconMode = "unicode"
	IconModeASCII   IconMode = "ascii"
)

// EnvIconMode is the environment variable controlling the dashboard icon tier.
const EnvIconMode = "REX_BOTS_ICONS"

// ResolveIconMode normalizes cfgMode (falling back to REX_BOTS_ICONS and
// finally IconModeNerd by default).
func ResolveIconMode(cfgMode IconMode) IconMode {
	raw := strings.ToLower(strings.TrimSpace(string(cfgMode)))
	if raw == "" {
		raw = strings.ToLower(strings.TrimSpace(os.Getenv(EnvIconMode)))
	}
	switch raw {
	case string(IconModeASCII):
		return IconModeASCII
	case string(IconModeUnicode):
		return IconModeUnicode
	default:
		return IconModeNerd
	}
}

// IconSet holds strictly 1-cell deterministic glyphs (zero multi-codepoint ZWJ
// emojis) so pane borders, truncation, and mouse Hit-Map columns stay exact.
type IconSet struct {
	Mode IconMode

	Brand        string
	Space        string
	SpaceAll     string
	NeedsYou     string
	Permission   string
	Working      string
	Reviewing    string
	HandedOff    string
	Queued       string
	Ready        string
	Merged       string
	PROpen       string
	Done         string
	Planned      string
	LoopCloud    string
	GitPR        string
	Direct       string
	Worktree     string
	Quota        string
	Clock        string
	Diff         string
	ChevronRight string
	ChevronDown  string
	Pointer      string
	SlotFull     string
	SlotEmpty    string
	DotActive    string
	DotIdle      string
	Chief        string
	TimelineMsg  string
	TimelineRun  string
	TimelineOK   string
	TimelineFail string
	TimelineEvt  string
}

// IconsForMode returns the deterministic 1-cell IconSet for mode.
func IconsForMode(mode IconMode) IconSet {
	switch ResolveIconMode(mode) {
	case IconModeASCII:
		return IconSet{
			Mode:         IconModeASCII,
			Brand:        "*",
			Space:        "#",
			SpaceAll:     "*",
			NeedsYou:     "!",
			Permission:   "!",
			Working:      "~",
			Reviewing:    "v",
			HandedOff:    "H",
			Queued:       ".",
			Ready:        "+",
			Merged:       "M",
			PROpen:       "^",
			Done:         "+",
			Planned:      "o",
			LoopCloud:    "@",
			GitPR:        "^",
			Direct:       "D",
			Worktree:     "W",
			Quota:        "!",
			Clock:        "t",
			Diff:         "d",
			ChevronRight: ">",
			ChevronDown:  "v",
			Pointer:      ">",
			SlotFull:     "#",
			SlotEmpty:    "-",
			DotActive:    "*",
			DotIdle:      "o",
			Chief:        "C",
			TimelineMsg:  ">",
			TimelineRun:  "*",
			TimelineOK:   "+",
			TimelineFail: "x",
			TimelineEvt:  "-",
		}
	case IconModeUnicode:
		return IconSet{
			Mode:         IconModeUnicode,
			Brand:        "◈",
			Space:        "◫",
			SpaceAll:     "✦",
			NeedsYou:     "▲",
			Permission:   "◆",
			Working:      "◉",
			Reviewing:    "◎",
			HandedOff:    "⊞",
			Queued:       "◌",
			Ready:        "✓",
			Merged:       "⇄",
			PROpen:       "↗",
			Done:         "✓",
			Planned:      "○",
			LoopCloud:    "☁",
			GitPR:        "⎇",
			Direct:       "⌂",
			Worktree:     "⎇",
			Quota:        "▲",
			Clock:        "◷",
			Diff:         "±",
			ChevronRight: "▸",
			ChevronDown:  "▾",
			Pointer:      "▸",
			SlotFull:     "●",
			SlotEmpty:    "○",
			DotActive:    "●",
			DotIdle:      "○",
			Chief:        "◇",
			TimelineMsg:  "›",
			TimelineRun:  "⚙",
			TimelineOK:   "✓",
			TimelineFail: "✗",
			TimelineEvt:  "◆",
		}
	default:
		// Nerd Font BMP single-cell glyphs (width == 1 in Lip Gloss & terminals).
		return IconSet{
			Mode:         IconModeNerd,
			Brand:        "\uf135", // nf-fa-rocket
			Space:        "\uf07c", // nf-fa-folder_open
			SpaceAll:     "\uf00a", // nf-fa-th_large
			NeedsYou:     "\uf071", // nf-fa-exclamation_triangle
			Permission:   "\uf023", // nf-fa-lock
			Working:      "\uf0e7", // nf-fa-bolt
			Reviewing:    "\uf002", // nf-fa-search
			HandedOff:    "\uf256", // nf-fa-hand_paper_o
			Queued:       "\uf017", // nf-fa-clock_o
			Ready:        "\uf058", // nf-fa-check_circle
			Merged:       "\ue727", // nf-dev-git_merge
			PROpen:       "\ue726", // nf-dev-git_pull_request
			Done:         "\uf00c", // nf-fa-check
			Planned:      "\uf10c", // nf-fa-circle_o
			LoopCloud:    "\uf0c2", // nf-fa-cloud
			GitPR:        "\ue726", // nf-dev-git_pull_request
			Direct:       "\uf07b", // nf-fa-folder
			Worktree:     "\ue725", // nf-dev-git_branch
			Quota:        "\uf06a", // nf-fa-exclamation_circle
			Clock:        "\uf017", // nf-fa-clock_o
			Diff:         "\uf440", // nf-oct-diff
			ChevronRight: "\uf054", // nf-fa-chevron_right
			ChevronDown:  "\uf078", // nf-fa-chevron_down
			Pointer:      "▸",
			SlotFull:     "●",
			SlotEmpty:    "○",
			DotActive:    "●",
			DotIdle:      "○",
			Chief:        "\uf086", // nf-fa-comments
			TimelineMsg:  "\uf075", // nf-fa-comment
			TimelineRun:  "\uf013", // nf-fa-cog
			TimelineOK:   "\uf00c", // nf-fa-check
			TimelineFail: "\uf00d", // nf-fa-times
			TimelineEvt:  "\uf192", // nf-fa-dot_circle_o
		}
	}
}

// MascotState represents the global board mood rendered by the pixel bot badge.
type MascotState string

const (
	MascotAllClear MascotState = "all_clear"
	MascotWorking  MascotState = "working"
	MascotNeedsYou MascotState = "needs_you"
	MascotQuotaLow MascotState = "quota_low"
)

// RenderPixelMascot renders an 8x8 pixel (8 cols x 4 rows) Unicode Half-Block
// (`▀`/`▄`/`█`) Truecolor pixel-art butler badge reflecting the board state.
// Every returned row has an exact display width of 8 cells.
func RenderPixelMascot(state MascotState, p Palette) []string {
	accent := p.PixelEyeOKHex
	grid := mascotGridAllClear
	switch state {
	case MascotQuotaLow:
		accent = p.PixelEyeWarnHex
		grid = mascotGridQuotaLow
	case MascotNeedsYou:
		accent = p.PixelEyeErrHex
		grid = mascotGridNeedsYou
	case MascotWorking:
		accent = p.PixelEyeWorkHex
		grid = mascotGridWorking
	}

	colors := map[byte]string{
		'.': "",
		'S': p.PixelShellHex,
		'D': p.PixelShadowHex,
		'V': p.PixelVisorHex,
		'A': accent,
	}

	rows := make([]string, 0, len(grid)/2)
	for y := 0; y+1 < len(grid); y += 2 {
		topRow := grid[y]
		botRow := grid[y+1]
		var b strings.Builder
		for x := 0; x < len(topRow) && x < len(botRow); x++ {
			tc := colors[topRow[x]]
			bc := colors[botRow[x]]
			switch {
			case tc == "" && bc == "":
				b.WriteByte(' ')
			case tc != "" && bc == "":
				b.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(tc)).Render("▀"))
			case tc == "" && bc != "":
				b.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(bc)).Render("▄"))
			case tc == bc:
				b.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(tc)).Render("█"))
			default:
				b.WriteString(lipgloss.NewStyle().
					Foreground(lipgloss.Color(tc)).
					Background(lipgloss.Color(bc)).
					Render("▀"))
			}
		}
		rows = append(rows, b.String())
	}
	return rows
}

// 8x8 pixel grids packed into 4 terminal rows via Unicode half-blocks:
// '.' transparent, 'S' chassis shell, 'D' chassis shadow, 'V' visor, 'A' accent eyes/antenna/expression.
var mascotGridAllClear = []string{
	"...AA...",
	".SSSSSS.",
	"SVVVVVVS",
	"SVAVVAVS",
	"SVVVVVVS",
	"SVVAAVVS",
	".DDDDDD.",
	"..D..D..",
}

var mascotGridWorking = []string{
	"...AA...",
	".SSSSSS.",
	"SVVVVVVS",
	"SVAAAVVS",
	"SVVAAAVS",
	"SVVVVVVS",
	".DDDDDD.",
	"..A..A..",
}

var mascotGridNeedsYou = []string{
	"..AAAA..",
	".SSSSSS.",
	"SVVVVVVS",
	"SVAVVAVS",
	"SVVAAVVS",
	"SVAVVAVS",
	".DDDDDD.",
	"..D..D..",
}

var mascotGridQuotaLow = []string{
	"...DD...",
	".SSSSSS.",
	"SVVVVVVS",
	"SVAAVAAS",
	"SVVVVVVS",
	"SVAAAAVS",
	".DDDDDD.",
	"..D..D..",
}

// mascotStatusLabel returns a concise human-readable caption for state.
func mascotStatusLabel(state MascotState) (title, subtitle string) {
	switch state {
	case MascotQuotaLow:
		return "QUOTA LOW", "BG tasks paused"
	case MascotNeedsYou:
		return "NEEDS YOU", "Decision waiting"
	case MascotWorking:
		return "ACTIVE", "Workers running"
	default:
		return "ALL CLEAR", "Standing by"
	}
}
