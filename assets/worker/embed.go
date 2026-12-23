package worker

import _ "embed"

//go:embed hooks.json.tmpl
var hooksJSONTemplate string

// DefaultHooksJSONTemplate returns the workspace-local PreToolUse hooks.json
// template injected into worker worktrees (and hidden via git info/exclude).
func DefaultHooksJSONTemplate() string {
	return hooksJSONTemplate
}
