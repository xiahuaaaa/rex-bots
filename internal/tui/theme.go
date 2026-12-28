package tui

import "github.com/charmbracelet/lipgloss"

// Palette defines the 24-bit Truecolor semantic token set (Midnight Indigo /
// modern pixel command deck) with AdaptiveColor light-terminal fallbacks so
// both dark and light terminals maintain legible contrast.
type Palette struct {
	Surface0      lipgloss.AdaptiveColor
	Surface1      lipgloss.AdaptiveColor
	Surface2      lipgloss.AdaptiveColor
	HeaderBg      lipgloss.AdaptiveColor
	FooterBg      lipgloss.AdaptiveColor
	SelectedBg    lipgloss.AdaptiveColor
	Border        lipgloss.AdaptiveColor
	BorderFocused lipgloss.AdaptiveColor
	Divider       lipgloss.AdaptiveColor

	Text    lipgloss.AdaptiveColor
	Subtext lipgloss.AdaptiveColor
	Muted   lipgloss.AdaptiveColor

	Accent  lipgloss.AdaptiveColor
	Info    lipgloss.AdaptiveColor
	Success lipgloss.AdaptiveColor
	Warn    lipgloss.AdaptiveColor
	Danger  lipgloss.AdaptiveColor

	ChipFgDark  lipgloss.AdaptiveColor
	ChipFgLight lipgloss.AdaptiveColor

	// Distinct dark/light hexes for pixel-art half-block rendering (foreground+background).
	PixelShellHex   string
	PixelVisorHex   string
	PixelShadowHex  string
	PixelEyeOKHex   string
	PixelEyeWorkHex string
	PixelEyeWarnHex string
	PixelEyeErrHex  string
}

// DefaultPalette is the Midnight Indigo 24-bit Truecolor semantic palette.
var DefaultPalette = Palette{
	Surface0:      lipgloss.AdaptiveColor{Light: "#F4F6FB", Dark: "#0F1221"},
	Surface1:      lipgloss.AdaptiveColor{Light: "#E8ECF6", Dark: "#171B30"},
	Surface2:      lipgloss.AdaptiveColor{Light: "#DCE3F2", Dark: "#212744"},
	HeaderBg:      lipgloss.AdaptiveColor{Light: "#1F2A4D", Dark: "#161C34"},
	FooterBg:      lipgloss.AdaptiveColor{Light: "#E6EBF5", Dark: "#13172A"},
	SelectedBg:    lipgloss.AdaptiveColor{Light: "#D7E2FB", Dark: "#242D52"},
	Border:        lipgloss.AdaptiveColor{Light: "#7D88A6", Dark: "#566396"},
	BorderFocused: lipgloss.AdaptiveColor{Light: "#3B66F5", Dark: "#7AA2F7"},
	Divider:       lipgloss.AdaptiveColor{Light: "#828DA8", Dark: "#556294"},

	Text:    lipgloss.AdaptiveColor{Light: "#182033", Dark: "#E6ECFF"},
	Subtext: lipgloss.AdaptiveColor{Light: "#4B5675", Dark: "#A8B5D9"},
	Muted:   lipgloss.AdaptiveColor{Light: "#586485", Dark: "#7380A6"},

	Accent:  lipgloss.AdaptiveColor{Light: "#4F46E5", Dark: "#9D7CD8"},
	Info:    lipgloss.AdaptiveColor{Light: "#0369A1", Dark: "#7DCFFF"},
	Success: lipgloss.AdaptiveColor{Light: "#166534", Dark: "#73DACA"},
	Warn:    lipgloss.AdaptiveColor{Light: "#B45309", Dark: "#E0AF68"},
	Danger:  lipgloss.AdaptiveColor{Light: "#B91C1C", Dark: "#F7768E"},

	ChipFgDark:  lipgloss.AdaptiveColor{Light: "#FFFFFF", Dark: "#0F1221"},
	ChipFgLight: lipgloss.AdaptiveColor{Light: "#182033", Dark: "#E6ECFF"},

	PixelShellHex:   "#3B4978",
	PixelVisorHex:   "#14192E",
	PixelShadowHex:  "#232C4D",
	PixelEyeOKHex:   "#73DACA",
	PixelEyeWorkHex: "#7DCFFF",
	PixelEyeWarnHex: "#E0AF68",
	PixelEyeErrHex:  "#F7768E",
}

// Theme holds prebuilt Lip Gloss styles derived exclusively from Palette so no
// view code embeds raw ANSI 256 color indices.
type Theme struct {
	Palette Palette

	HeaderBar        lipgloss.Style
	HeaderBrand      lipgloss.Style
	HeaderHost       lipgloss.Style
	HeaderGap        lipgloss.Style
	BadgeWorkers     lipgloss.Style
	BadgeNeedsYou    lipgloss.Style
	BadgeOk          lipgloss.Style
	BadgeMetrics     lipgloss.Style
	BadgeQuotaWarn   lipgloss.Style
	BadgeNativeMouse lipgloss.Style

	PaneBorder   lipgloss.Style
	PaneFocused  lipgloss.Style
	SectionTitle lipgloss.Style
	SectionCount lipgloss.Style
	Divider      lipgloss.Style

	SelectedRow lipgloss.Style
	Text        lipgloss.Style
	Subtext     lipgloss.Style
	Muted       lipgloss.Style

	NeedsYouTag lipgloss.Style
	WorkingTag  lipgloss.Style
	ReviewTag   lipgloss.Style
	HandedTag   lipgloss.Style
	AccentTag   lipgloss.Style

	ChipDanger  lipgloss.Style
	ChipInfo    lipgloss.Style
	ChipSuccess lipgloss.Style
	ChipWarn    lipgloss.Style
	ChipMuted   lipgloss.Style
	ChipAccent  lipgloss.Style

	RailDanger  lipgloss.Style
	RailInfo    lipgloss.Style
	RailSuccess lipgloss.Style
	RailWarn    lipgloss.Style
	RailMuted   lipgloss.Style
	RailAccent  lipgloss.Style

	ButtonKey   lipgloss.Style
	ButtonLabel lipgloss.Style

	BannerInfo lipgloss.Style
	BannerErr  lipgloss.Style
	Footer     lipgloss.Style
	FooterKey  lipgloss.Style

	MascotCard lipgloss.Style
}

// NewTheme builds a Theme from a semantic Palette.
func NewTheme(p Palette) Theme {
	return Theme{
		Palette: p,

		HeaderBar: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#F8FAFF", Dark: "#E6ECFF"}).
			Background(p.HeaderBg).
			Padding(0, 1),

		HeaderBrand: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#93C5FD", Dark: "#7DCFFF"}).
			Background(p.HeaderBg),

		HeaderHost: lipgloss.NewStyle().
			Foreground(lipgloss.AdaptiveColor{Light: "#CBD5E1", Dark: "#9AA7CC"}).
			Background(p.HeaderBg),

		HeaderGap: lipgloss.NewStyle().
			Background(p.HeaderBg),

		BadgeWorkers: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#BAE6FD", Dark: "#7DCFFF"}).
			Background(p.HeaderBg),

		BadgeNeedsYou: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#FECACA", Dark: "#F7768E"}).
			Background(p.HeaderBg),

		BadgeOk: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#A7F3D0", Dark: "#73DACA"}).
			Background(p.HeaderBg),

		BadgeMetrics: lipgloss.NewStyle().
			Foreground(lipgloss.AdaptiveColor{Light: "#FDE68A", Dark: "#E0AF68"}).
			Background(p.HeaderBg),

		BadgeQuotaWarn: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#FDE68A", Dark: "#FF9E64"}).
			Background(p.HeaderBg),

		BadgeNativeMouse: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#DDD6FE", Dark: "#BB9AF7"}).
			Background(p.HeaderBg),

		PaneBorder: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(p.Border).
			Padding(0, 1),

		PaneFocused: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(p.BorderFocused).
			Padding(0, 1),

		SectionTitle: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.Text),

		SectionCount: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.Accent),

		Divider: lipgloss.NewStyle().
			Foreground(p.Divider),

		SelectedRow: lipgloss.NewStyle().
			Background(p.SelectedBg).
			Foreground(p.Text).
			Bold(true),

		Text: lipgloss.NewStyle().
			Foreground(p.Text),

		Subtext: lipgloss.NewStyle().
			Foreground(p.Subtext),

		Muted: lipgloss.NewStyle().
			Foreground(p.Muted),

		NeedsYouTag: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.Danger),

		WorkingTag: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.Info),

		ReviewTag: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.Success),

		HandedTag: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.Warn),

		AccentTag: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.Accent),

		ChipDanger: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.ChipFgDark).
			Background(p.Danger),

		ChipInfo: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.ChipFgDark).
			Background(p.Info),

		ChipSuccess: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.ChipFgDark).
			Background(p.Success),

		ChipWarn: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.ChipFgDark).
			Background(p.Warn),

		ChipMuted: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.Subtext).
			Background(p.Surface2),

		ChipAccent: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.ChipFgDark).
			Background(p.Accent),

		RailDanger: lipgloss.NewStyle().
			Foreground(p.Danger),

		RailInfo: lipgloss.NewStyle().
			Foreground(p.Info),

		RailSuccess: lipgloss.NewStyle().
			Foreground(p.Success),

		RailWarn: lipgloss.NewStyle().
			Foreground(p.Warn),

		RailMuted: lipgloss.NewStyle().
			Foreground(p.Muted),

		RailAccent: lipgloss.NewStyle().
			Foreground(p.Accent),

		ButtonKey: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.Info),

		ButtonLabel: lipgloss.NewStyle().
			Foreground(p.Subtext),

		BannerInfo: lipgloss.NewStyle().
			Foreground(p.Success).
			Background(p.Surface1).
			Padding(0, 1),

		BannerErr: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.Danger).
			Background(p.Surface1).
			Padding(0, 1),

		Footer: lipgloss.NewStyle().
			Foreground(p.Subtext).
			Background(p.FooterBg).
			Padding(0, 1),

		FooterKey: lipgloss.NewStyle().
			Bold(true).
			Foreground(p.Text).
			Background(p.FooterBg),

		MascotCard: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(p.Border).
			Padding(0, 1),
	}
}

var defaultTheme = NewTheme(DefaultPalette)
