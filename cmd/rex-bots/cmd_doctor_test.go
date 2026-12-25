package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"rex-bots/internal/config"
)

func TestCmdDoctor_JSONAndHumanOutput(t *testing.T) {
	home := t.TempDir()
	installed := map[string]string{
		"claude": "/usr/local/bin/claude",
		"codex":  "/usr/local/bin/codex",
		"git":    "/usr/bin/git",
	}
	versions := map[string]string{
		"/usr/local/bin/claude": "claude 1.2.3",
		"/usr/local/bin/codex":  "codex 0.9.0",
		"/usr/bin/git":          "git version 2.45.0",
	}

	makeApp := func() (*app, *bytes.Buffer, *bytes.Buffer) {
		var out, errBuf bytes.Buffer
		a := newDefaultApp()
		a.homeDir = home
		a.stdout = &out
		a.stderr = &errBuf
		a.doctorLookPathFn = func(bin string) (string, error) {
			if p, ok := installed[bin]; ok {
				return p, nil
			}
			return "", exec.ErrNotFound
		}
		a.doctorVersionFn = func(_ context.Context, path string) string {
			return versions[path]
		}
		return a, &out, &errBuf
	}

	// 1. JSON output when agy is missing -> active default auto-detects claude.
	a, out, errBuf := makeApp()
	if code := a.run([]string{"doctor", "--json"}); code != 0 {
		t.Fatalf("doctor --json failed (code=%d): %s", code, errBuf.String())
	}
	var rep doctorReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v\n%s", err, out.String())
	}
	if rep.ActiveDefaultHarness != "claude" {
		t.Fatalf("ActiveDefaultHarness = %q, want claude", rep.ActiveDefaultHarness)
	}
	if len(rep.Harnesses) != 5 {
		t.Fatalf("expected 5 harnesses, got %d", len(rep.Harnesses))
	}
	if len(rep.Tools) != 3 {
		t.Fatalf("expected 3 tools (rex, leaf, git), got %d", len(rep.Tools))
	}

	// 2. Human-readable output with configured default harness in config.json.
	paths, err := config.FromHome(home)
	if err != nil {
		t.Fatal(err)
	}
	rtCfg := config.DefaultRuntimeConfig()
	rtCfg.Harness.Default = "codex"
	if err := paths.SaveRuntimeConfig(rtCfg); err != nil {
		t.Fatal(err)
	}

	a2, out2, errBuf2 := makeApp()
	if code := a2.run([]string{"doctor"}); code != 0 {
		t.Fatalf("doctor failed (code=%d): %s", code, errBuf2.String())
	}
	text := out2.String()
	for _, want := range []string{"Active default harness: codex", "claude", "codex", "gemini", "opencode", "agy", "git"} {
		if !strings.Contains(text, want) {
			t.Fatalf("doctor output missing %q:\n%s", want, text)
		}
	}
}
