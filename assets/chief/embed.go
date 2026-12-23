package chief

import (
	_ "embed"
	"strings"
)

//go:embed GEMINI.md.tmpl
var geminiMDTemplate string

//go:embed SOUL.md.tmpl
var soulMDTemplate string

//go:embed hooks.json.tmpl
var hooksJSONTemplate string

// TemplateData holds runtime paths rendered into chief-home templates.
type TemplateData struct {
	RexBotsHome string
	ChiefHome   string
	SpacesDir   string
	SoulPath    string
	MemoryPath  string
	BinaryName  string
}

// RenderGeminiMD renders chief-home/GEMINI.md binding SOUL.md, chief-ctl
// commands, and the ironclad rule forbidding direct edits to business repos.
func RenderGeminiMD(data TemplateData) string {
	bin := strings.TrimSpace(data.BinaryName)
	if bin == "" {
		bin = "rex-bots"
	}
	replacer := strings.NewReplacer(
		"{{REX_BOTS_HOME}}", data.RexBotsHome,
		"{{CHIEF_HOME}}", data.ChiefHome,
		"{{SPACES_DIR}}", data.SpacesDir,
		"{{SOUL_PATH}}", data.SoulPath,
		"{{MEMORY_PATH}}", data.MemoryPath,
		"{{BINARY}}", bin,
	)
	return replacer.Replace(geminiMDTemplate)
}

// DefaultSoulMD returns the baseline SOUL.md template for Chief.
func DefaultSoulMD() string {
	return soulMDTemplate
}

// DefaultHooksJSONTemplate returns the raw hooks.json template for chief-home/.agents/hooks.json.
func DefaultHooksJSONTemplate() string {
	return hooksJSONTemplate
}
