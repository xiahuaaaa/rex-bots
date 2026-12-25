package chief

import (
	"strings"
	"testing"
)

func TestRenderGeminiMDIncludesBunnyGuidanceAndSevenSections(t *testing.T) {
	rendered := RenderGeminiMD(TemplateData{
		RexBotsHome: "/tmp/rb",
		ChiefHome:   "/tmp/rb/chief-home",
		SpacesDir:   "/tmp/rb/spaces",
		SoulPath:    "/tmp/rb/SOUL.md",
		MemoryPath:  "/tmp/rb/MEMORY.md",
		BinaryName:  "rex-bots",
	})

	required := []string{
		"--user-request",
		"--workspace auto|direct|worktree",
		"## 1. Objective",
		"## 2. Scope & Repos",
		"## 3. Decided (Locked)",
		"## 4. Discussed (Not Locked)",
		"## 5. Current Progress",
		"## 6. Open Questions",
		"## 7. Verification & Risks",
		"chief-ctl history search",
	}
	for _, needle := range required {
		if !strings.Contains(rendered, needle) {
			t.Errorf("RenderGeminiMD missing required guidance %q", needle)
		}
	}
}
