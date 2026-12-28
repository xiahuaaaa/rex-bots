package tui

import (
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
)

// parseHexRGB parses a "#RRGGBB" TrueColor hex string into 0..1 sRGB channels.
func parseHexRGB(hex string) (r, g, b float64, err error) {
	h := strings.TrimPrefix(strings.TrimSpace(hex), "#")
	if len(h) != 6 {
		return 0, 0, 0, fmt.Errorf("invalid hex color %q", hex)
	}
	rv, err := strconv.ParseUint(h[0:2], 16, 8)
	if err != nil {
		return 0, 0, 0, err
	}
	gv, err := strconv.ParseUint(h[2:4], 16, 8)
	if err != nil {
		return 0, 0, 0, err
	}
	bv, err := strconv.ParseUint(h[4:6], 16, 8)
	if err != nil {
		return 0, 0, 0, err
	}
	return float64(rv) / 255.0, float64(gv) / 255.0, float64(bv) / 255.0, nil
}

// wcagRelativeLuminance computes WCAG 2.1 relative luminance (0.0..1.0).
func wcagRelativeLuminance(hex string) (float64, error) {
	r, g, b, err := parseHexRGB(hex)
	if err != nil {
		return 0, err
	}
	linearize := func(c float64) float64 {
		if c <= 0.04045 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	return 0.2126*linearize(r) + 0.7152*linearize(g) + 0.0722*linearize(b), nil
}

// wcagContrastRatio returns the WCAG 2.1 contrast ratio between two "#RRGGBB" colors (1.0..21.0).
func wcagContrastRatio(fgHex, bgHex string) (float64, error) {
	l1, err := wcagRelativeLuminance(fgHex)
	if err != nil {
		return 0, err
	}
	l2, err := wcagRelativeLuminance(bgHex)
	if err != nil {
		return 0, err
	}
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	return (l1 + 0.05) / (l2 + 0.05), nil
}

func TestThemeWCAGAAContrastDarkAndLight(t *testing.T) {
	p := DefaultPalette

	type contrastCase struct {
		name     string
		fg       lipgloss.AdaptiveColor
		bg       lipgloss.AdaptiveColor
		minRatio float64
	}

	const (
		minTextRatio    = 4.5
		minNonTextRatio = 3.0
	)

	headerBarFg := lipgloss.AdaptiveColor{Light: "#F8FAFF", Dark: "#E6ECFF"}
	headerBrandFg := lipgloss.AdaptiveColor{Light: "#93C5FD", Dark: "#7DCFFF"}
	headerHostFg := lipgloss.AdaptiveColor{Light: "#CBD5E1", Dark: "#9AA7CC"}
	badgeWorkersFg := lipgloss.AdaptiveColor{Light: "#BAE6FD", Dark: "#7DCFFF"}
	badgeNeedsYouFg := lipgloss.AdaptiveColor{Light: "#FECACA", Dark: "#F7768E"}
	badgeOkFg := lipgloss.AdaptiveColor{Light: "#A7F3D0", Dark: "#73DACA"}
	badgeMetricsFg := lipgloss.AdaptiveColor{Light: "#FDE68A", Dark: "#E0AF68"}
	badgeQuotaFg := lipgloss.AdaptiveColor{Light: "#FDE68A", Dark: "#FF9E64"}
	badgeMouseFg := lipgloss.AdaptiveColor{Light: "#DDD6FE", Dark: "#BB9AF7"}

	cases := []contrastCase{
		// Text semantic tokens on Surface0 (>= 4.5:1)
		{"Text/Surface0", p.Text, p.Surface0, minTextRatio},
		{"Subtext/Surface0", p.Subtext, p.Surface0, minTextRatio},
		{"Muted/Surface0", p.Muted, p.Surface0, minTextRatio},
		{"Accent/Surface0", p.Accent, p.Surface0, minTextRatio},
		{"Info/Surface0", p.Info, p.Surface0, minTextRatio},
		{"Success/Surface0", p.Success, p.Surface0, minTextRatio},
		{"Warn/Surface0", p.Warn, p.Surface0, minTextRatio},
		{"Danger/Surface0", p.Danger, p.Surface0, minTextRatio},

		// Selected row, footer, banners, and chips (>= 4.5:1)
		{"Text/SelectedBg", p.Text, p.SelectedBg, minTextRatio},
		{"Text/FooterBg", p.Text, p.FooterBg, minTextRatio},
		{"Subtext/FooterBg", p.Subtext, p.FooterBg, minTextRatio},
		{"Success/Surface1(BannerInfo)", p.Success, p.Surface1, minTextRatio},
		{"Danger/Surface1(BannerErr)", p.Danger, p.Surface1, minTextRatio},
		{"ChipFgDark/Danger", p.ChipFgDark, p.Danger, minTextRatio},
		{"ChipFgDark/Info", p.ChipFgDark, p.Info, minTextRatio},
		{"ChipFgDark/Success", p.ChipFgDark, p.Success, minTextRatio},
		{"ChipFgDark/Warn", p.ChipFgDark, p.Warn, minTextRatio},
		{"ChipFgDark/Accent", p.ChipFgDark, p.Accent, minTextRatio},
		{"Subtext/Surface2(ChipMuted)", p.Subtext, p.Surface2, minTextRatio},

		// Header tokens on HeaderBg (>= 4.5:1)
		{"HeaderBar/HeaderBg", headerBarFg, p.HeaderBg, minTextRatio},
		{"HeaderBrand/HeaderBg", headerBrandFg, p.HeaderBg, minTextRatio},
		{"HeaderHost/HeaderBg", headerHostFg, p.HeaderBg, minTextRatio},
		{"BadgeWorkers/HeaderBg", badgeWorkersFg, p.HeaderBg, minTextRatio},
		{"BadgeNeedsYou/HeaderBg", badgeNeedsYouFg, p.HeaderBg, minTextRatio},
		{"BadgeOk/HeaderBg", badgeOkFg, p.HeaderBg, minTextRatio},
		{"BadgeMetrics/HeaderBg", badgeMetricsFg, p.HeaderBg, minTextRatio},
		{"BadgeQuotaWarn/HeaderBg", badgeQuotaFg, p.HeaderBg, minTextRatio},
		{"BadgeNativeMouse/HeaderBg", badgeMouseFg, p.HeaderBg, minTextRatio},

		// Non-text UI rails, borders, and dividers on Surface0 (>= 3.0:1)
		{"Border/Surface0", p.Border, p.Surface0, minNonTextRatio},
		{"BorderFocused/Surface0", p.BorderFocused, p.Surface0, minNonTextRatio},
		{"Divider/Surface0", p.Divider, p.Surface0, minNonTextRatio},
		{"RailDanger/Surface0", p.Danger, p.Surface0, minNonTextRatio},
		{"RailInfo/Surface0", p.Info, p.Surface0, minNonTextRatio},
		{"RailSuccess/Surface0", p.Success, p.Surface0, minNonTextRatio},
		{"RailWarn/Surface0", p.Warn, p.Surface0, minNonTextRatio},
		{"RailMuted/Surface0", p.Muted, p.Surface0, minNonTextRatio},
		{"RailAccent/Surface0", p.Accent, p.Surface0, minNonTextRatio},
	}

	for _, tc := range cases {
		for _, mode := range []struct {
			label string
			fgHex string
			bgHex string
		}{
			{"Dark", tc.fg.Dark, tc.bg.Dark},
			{"Light", tc.fg.Light, tc.bg.Light},
		} {
			ratio, err := wcagContrastRatio(mode.fgHex, mode.bgHex)
			if err != nil {
				t.Errorf("%s [%s]: invalid hex: %v", tc.name, mode.label, err)
				continue
			}
			if ratio < tc.minRatio {
				t.Errorf("%s [%s]: fg=%s bg=%s contrast=%.2f:1 < %.1f:1 WCAG AA minimum",
					tc.name, mode.label, mode.fgHex, mode.bgHex, ratio, tc.minRatio)
			}
		}
	}
}

func TestThemeNoRawANSI256Indices(t *testing.T) {
	reANSI256 := regexp.MustCompile(`lipgloss\.Color\("\d+"\)`)
	for _, file := range []string{"theme.go", "view.go", "shell_highlight.go"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if m := reANSI256.FindString(string(data)); m != "" {
			t.Fatalf("%s contains forbidden raw ANSI 256 color index: %s", file, m)
		}
	}
}
