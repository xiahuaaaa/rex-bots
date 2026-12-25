package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"rex-bots/internal/harness"
)

type doctorHarnessEntry struct {
	Name         string              `json:"name"`
	Binary       string              `json:"binary"`
	Available    bool                `json:"available"`
	Path         string              `json:"path,omitempty"`
	Version      string              `json:"version,omitempty"`
	IsDefault    bool                `json:"is_default"`
	Capabilities harness.HarnessCaps `json:"capabilities"`
}

type doctorToolEntry struct {
	Name      string `json:"name"`
	Binary    string `json:"binary"`
	Available bool   `json:"available"`
	Path      string `json:"path,omitempty"`
	Version   string `json:"version,omitempty"`
}

type doctorReport struct {
	ActiveDefaultHarness     string               `json:"active_default_harness"`
	ConfiguredDefaultHarness string               `json:"configured_default_harness,omitempty"`
	Harnesses                []doctorHarnessEntry `json:"harnesses"`
	Tools                    []doctorToolEntry    `json:"tools"`
}

func (a *app) cmdDoctor(args []string) error {
	fs := newFlagSet("doctor", a.stderr)
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	lookPath := a.doctorLookPathFn
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	probeVer := a.doctorVersionFn
	if probeVer == nil {
		probeVer = probeBinaryVersion
	}

	configuredDefault := ""
	if paths, err := a.resolvePaths(); err == nil {
		if rtCfg, rErr := paths.LoadRuntimeConfig(); rErr == nil {
			configuredDefault = strings.TrimSpace(rtCfg.Harness.Default)
		}
	}

	reg := buildDefaultHarnessRegistry(lookPath)
	if configuredDefault != "" {
		_ = reg.SetDefault(configuredDefault)
	}

	activeDefault := ""
	if def, err := reg.Default(); err == nil && def != nil {
		activeDefault = def.Name()
	}

	ctx := context.Background()
	statuses := reg.Inspect()
	harnesses := make([]doctorHarnessEntry, 0, len(statuses))
	for _, st := range statuses {
		ver := ""
		if st.Available && st.BinaryPath != "" {
			ver = probeVer(ctx, st.BinaryPath)
		}
		harnesses = append(harnesses, doctorHarnessEntry{
			Name:         st.Name,
			Binary:       st.BinaryName,
			Available:    st.Available,
			Path:         st.BinaryPath,
			Version:      ver,
			IsDefault:    st.Name == activeDefault,
			Capabilities: st.Caps,
		})
	}

	toolBins := []string{"rex", "leaf", "git"}
	tools := make([]doctorToolEntry, 0, len(toolBins))
	for _, bin := range toolBins {
		p, err := lookPath(bin)
		avail := err == nil && p != ""
		ver := ""
		if avail {
			ver = probeVer(ctx, p)
		}
		tools = append(tools, doctorToolEntry{
			Name:      bin,
			Binary:    bin,
			Available: avail,
			Path:      p,
			Version:   ver,
		})
	}

	rep := doctorReport{
		ActiveDefaultHarness:     activeDefault,
		ConfiguredDefaultHarness: configuredDefault,
		Harnesses:                harnesses,
		Tools:                    tools,
	}

	if *asJSON {
		return a.writeJSON(rep)
	}

	fmt.Fprintf(a.stdout, "rex-bots doctor\n")
	fmt.Fprintf(a.stdout, "Active default harness: %s", activeDefault)
	if configuredDefault != "" {
		fmt.Fprintf(a.stdout, " (configured: %s)", configuredDefault)
	}
	fmt.Fprintln(a.stdout)
	fmt.Fprintln(a.stdout)

	fmt.Fprintln(a.stdout, "Agent CLIs:")
	for _, h := range rep.Harnesses {
		status := "missing"
		if h.Available {
			status = "ok"
		}
		defMark := ""
		if h.IsDefault {
			defMark = " [default]"
		}
		verStr := ""
		if h.Version != "" {
			verStr = " (" + h.Version + ")"
		}
		fmt.Fprintf(a.stdout, "  %-10s %-7s%s%s\n", h.Name, status, defMark, verStr)
		fmt.Fprintf(a.stdout, "             caps: %s\n", formatCapsSummary(h.Capabilities))
	}

	fmt.Fprintln(a.stdout)
	fmt.Fprintln(a.stdout, "System Tools:")
	for _, t := range rep.Tools {
		status := "missing"
		if t.Available {
			status = "ok"
		}
		verStr := ""
		if t.Version != "" {
			verStr = " (" + t.Version + ")"
		}
		fmt.Fprintf(a.stdout, "  %-10s %-7s%s\n", t.Name, status, verStr)
	}
	return nil
}

func formatCapsSummary(c harness.HarnessCaps) string {
	var tags []string
	if c.SupportsACP {
		tags = append(tags, "acp")
	}
	if c.SupportsHostPermissions {
		tags = append(tags, "host-perms")
	}
	if c.SupportsPreToolHooks {
		tags = append(tags, "pre-tool-hooks")
	}
	if c.SupportsResume {
		tags = append(tags, "resume")
	}
	if c.SupportsSandbox {
		tags = append(tags, "sandbox")
	}
	if c.SupportsThoughtLevel {
		tags = append(tags, "thought-level")
	}
	if c.SupportsModelSelect {
		tags = append(tags, "model-select")
	}
	if len(tags) == 0 {
		return "none"
	}
	return strings.Join(tags, ", ")
}

func probeBinaryVersion(ctx context.Context, binaryPath string) string {
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pCtx, binaryPath, "--version")
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return ""
	}
	for _, line := range strings.Split(buf.String(), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > 120 {
				line = line[:120]
			}
			return line
		}
	}
	return ""
}
