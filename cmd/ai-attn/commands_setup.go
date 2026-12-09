package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

var claudeHookEvents = []string{
	"Notification",
	"PermissionRequest",
	"Elicitation",
	"Stop",
	"UserPromptSubmit",
	"ElicitationResult",
	"SessionEnd",
	"SessionStart",
	"PreToolUse",
	"PostToolUse",
	"PostToolUseFailure",
	"StopFailure",
}

// claudeSyncHookEvents are the in-turn Claude events whose hooks run
// synchronously. Claude Code does not wait for async hooks, so a slow async
// PreToolUse write could land after Stop and leave a finished session stuck
// at "working". Running these synchronously guarantees each write completes
// before Claude moves on, so Stop is always the last write of a turn.
// SessionStart is synchronous for the same reason: its empty-state record
// for /clear or a resume must land before the UserPromptSubmit that follows,
// which a launch with an initial prompt (`claude -c "..."`) fires within
// milliseconds. Its hook prints nothing, so no context is added.
var claudeSyncHookEvents = map[string]bool{
	"SessionStart":     true,
	"UserPromptSubmit": true,
	"PreToolUse":       true,
	"PostToolUse":      true,
}

var codexHookEvents = []string{
	"UserPromptSubmit",
	"PermissionRequest",
	"PreToolUse",
	"PostToolUse",
	"Stop",
}

var allAgents = []string{"claude", "codex", "opencode", "muse", "cortex", "gemini", "agy", "copilot", "grok", "pi", "omp"}

// parseInterspersed parses fs's flags wherever they appear in args and
// returns the positional arguments in order. flag.FlagSet.Parse stops at the
// first positional argument, so `setup cortex --dry-run` used to ignore
// --dry-run and write for real. A "--" ends flag parsing as usual.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return positional, nil
		}
		if len(args) > len(rest) && args[len(args)-len(rest)-1] == "--" {
			return append(positional, rest...), nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

func cmdSetup(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dryRun := fs.Bool("dry-run", false, "Show what would be done without writing files")
	force := fs.Bool("force", false, "Overwrite config files when setup would otherwise refuse")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), `Usage: ai-attn setup [--dry-run] [--force] [agent]

Installs ai-attn hooks into agent configuration files.
Safe to re-run — removes existing ai-attn hooks and re-adds them fresh,
preserving all other settings and non-ai-attn hooks.

If no agent is specified, auto-detects installed agents and sets up
those found.

Supported agents:
  claude    Install hooks into ~/.claude/settings.json
  codex     Install hooks into ~/.codex/hooks.json
  opencode  Install plugin into ~/.config/opencode/opencode.jsonc
  muse      Install plugin into Muse via 'muse plugins install'
  cortex    Install hooks into ~/.snowflake/cortex/hooks.json
  gemini    Install hooks into ~/.gemini/settings.json
  agy       Install hooks into ~/.gemini/config/hooks.json (Antigravity CLI)
  copilot   Write ~/.copilot/hooks/ai-attn.json (GitHub Copilot CLI)
  grok      Write ~/.grok/hooks/ai-attn.json (Grok Build)
  pi        Write the extension ~/.pi/agent/extensions/ai-attn.ts
  omp       Write the extension ~/.omp/agent/extensions/ai-attn.ts (Oh My Pi)`)
	}
	positional, err := parseInterspersed(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if len(positional) > 1 {
		fmt.Fprintf(stderr, "setup takes at most one agent, got %d: %s\n", len(positional), strings.Join(positional, " "))
		fs.Usage()
		return exitUsage
	}

	var agents []string
	if len(positional) > 0 {
		name := positional[0]
		valid := false
		for _, a := range allAgents {
			if a == name {
				valid = true
				break
			}
		}
		if !valid {
			fmt.Fprintf(stderr, "unsupported agent: %s\n", name)
			fs.Usage()
			return exitUsage
		}
		agents = []string{name}
	} else {
		agents = detectAgents()
		if len(agents) == 0 {
			fmt.Fprintln(stdout, "No supported agents detected. Install an agent first, then run 'ai-attn setup'.")
			return exitOK
		}
	}

	exitCode := exitOK
	for _, agent := range agents {
		var rc int
		switch agent {
		case "claude":
			rc = setupClaude(stdout, stderr, *dryRun)
		case "codex":
			rc = setupCodex(stdout, stderr, *dryRun, *force)
		case "opencode":
			rc = setupOpencode(stdout, stderr, *dryRun, *force)
		case "muse":
			rc = setupMuse(stdout, stderr, *dryRun)
		case "cortex":
			rc = setupCortex(stdout, stderr, *dryRun)
		case "gemini":
			rc = setupGemini(stdout, stderr, *dryRun, *force)
		case "agy":
			rc = setupAgy(stdout, stderr, *dryRun)
		case "copilot":
			rc = setupCopilot(stdout, stderr, *dryRun)
		case "grok":
			rc = setupGrok(stdout, stderr, *dryRun)
		case "pi":
			rc = setupExtension(piAgent, stdout, stderr, *dryRun)
		case "omp":
			rc = setupExtension(ompAgent, stdout, stderr, *dryRun)
		}
		if rc != exitOK {
			exitCode = rc
		}
	}
	return exitCode
}

func detectAgents() []string {
	home := homeDir()
	checks := []struct {
		name string
		dir  string
	}{
		{"claude", filepath.Join(home, ".claude")},
		{"codex", filepath.Join(home, ".codex")},
		{"opencode", filepath.Join(home, ".config", "opencode")},
		{"muse", filepath.Join(home, ".config", "muse")},
		{"cortex", cortexHome()},
	}
	var detected []string
	for _, c := range checks {
		if info, err := os.Stat(c.dir); err == nil && info.IsDir() {
			detected = append(detected, c.name)
		}
	}
	more := []struct {
		name      string
		installed bool
	}{
		{"gemini", geminiInstalled()},
		{"agy", agyInstalled()},
		{"copilot", dirExists(copilotHome())},
		{"grok", dirExists(grokHome())},
		{"pi", piAgent.installed()},
		{"omp", ompAgent.installed()},
	}
	for _, c := range more {
		if c.installed {
			detected = append(detected, c.name)
		}
	}
	return detected
}

const (
	claudeHookSuffix   = "ai-attn/hooks/claude.sh"
	cortexHookSuffix   = "ai-attn/hooks/cortex.sh"
	codexHookSuffix    = "ai-attn/hooks/codex.sh"
	aiAttnPluginMarker = "ai-attn/plugins/opencode"
	musePluginID       = "ai-attn"
)

// cortexHome is Cortex Code's config directory.
func cortexHome() string {
	return filepath.Join(homeDir(), ".snowflake", "cortex")
}

// setupCortex installs the Claude-shaped hooks into Cortex Code's own
// hooks.json. Legacy Claude ai-attn entries in that file are replaced too.
// Hooks imported from Claude settings write the same Cortex identity. Cortex hooks have no
// async option and always run synchronously.
func setupCortex(stdout, stderr io.Writer, dryRun bool) int {
	hooksPath := filepath.Join(cortexHome(), "hooks.json")
	hookCmd := "bash ~/.local/share/ai-attn/hooks/cortex.sh"

	var config map[string]any
	data, err := os.ReadFile(hooksPath)
	switch {
	case os.IsNotExist(err):
		config = map[string]any{}
	case err != nil:
		fmt.Fprintf(stderr, "failed to read %s: %v\n", hooksPath, err)
		return exitError
	default:
		if err := json.Unmarshal(data, &config); err != nil {
			fmt.Fprintf(stderr, "failed to parse %s: %v\n", hooksPath, err)
			return exitError
		}
	}

	if config == nil {
		config = map[string]any{}
	}
	hooks, _ := config["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	for event, val := range hooks {
		hooks[event] = removeHookEntries(val, func(command string) bool {
			return strings.Contains(command, cortexHookSuffix) || strings.Contains(command, claudeHookSuffix)
		})
	}
	for _, event := range claudeHookEvents {
		matcher := map[string]any{
			"matcher": "",
			"hooks": []any{map[string]any{
				"type":    "command",
				"command": hookCmd,
				"timeout": 10,
			}},
		}
		existing, _ := hooks[event].([]any)
		hooks[event] = append(existing, matcher)
	}
	config["hooks"] = hooks

	out, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "failed to marshal hooks: %v\n", err)
		return exitError
	}
	out = append(out, '\n')

	if dryRun {
		fmt.Fprintf(stdout, "cortex: would install %d hooks in %s (dry-run)\n", len(claudeHookEvents), hooksPath)
		return exitOK
	}
	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o755); err != nil {
		fmt.Fprintf(stderr, "failed to create directory: %v\n", err)
		return exitError
	}
	if err := os.WriteFile(hooksPath, out, 0o644); err != nil {
		fmt.Fprintf(stderr, "failed to write %s: %v\n", hooksPath, err)
		return exitError
	}
	fmt.Fprintf(stdout, "cortex: installed %d hooks in %s\n", len(claudeHookEvents), hooksPath)
	return exitOK
}

func setupClaude(stdout, stderr io.Writer, dryRun bool) int {
	settingsPath := filepath.Join(homeDir(), ".claude", "settings.json")
	hookCmd := "bash ~/.local/share/ai-attn/hooks/claude.sh"

	if !dryRun {
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
			fmt.Fprintf(stderr, "failed to create directory: %v\n", err)
			return exitError
		}
	}

	var settings map[string]any

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(stderr, "failed to read %s: %v\n", settingsPath, err)
			return exitError
		}
		settings = map[string]any{}
	} else {
		if err := json.Unmarshal(data, &settings); err != nil {
			fmt.Fprintf(stderr, "failed to parse %s: %v\n", settingsPath, err)
			return exitError
		}
	}

	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}

	for event, val := range hooks {
		hooks[event] = removeAiAttnEntries(val)
	}

	for _, event := range claudeHookEvents {
		hook := map[string]any{
			"type":    "command",
			"command": hookCmd,
			"timeout": 10,
		}
		if !claudeSyncHookEvents[event] {
			hook["async"] = true
		}
		matcher := map[string]any{
			"matcher": "",
			"hooks":   []any{hook},
		}
		existing, _ := hooks[event].([]any)
		hooks[event] = append(existing, matcher)
	}

	settings["hooks"] = hooks

	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "failed to marshal settings: %v\n", err)
		return exitError
	}
	out = append(out, '\n')

	if dryRun {
		fmt.Fprintf(stdout, "claude: would install %d hooks in %s (dry-run)\n",
			len(claudeHookEvents), settingsPath)
		return exitOK
	}

	if err := os.WriteFile(settingsPath, out, 0o644); err != nil {
		fmt.Fprintf(stderr, "failed to write %s: %v\n", settingsPath, err)
		return exitError
	}

	fmt.Fprintf(stdout, "claude: installed %d hooks in %s\n",
		len(claudeHookEvents), settingsPath)
	return exitOK
}

// codexBlockBegin and codexBlockEnd mark the ai-attn hooks in Codex's
// config.toml. Setup rewrites only the text between them, so comments and
// other tools' hooks (such as a peon-ping block) are left untouched.
const (
	codexBlockBegin = "# ai-attn Codex hooks begin"
	codexBlockEnd   = "# ai-attn Codex hooks end"
)

// setupCodex writes ai-attn's hooks into ~/.codex/config.toml. Earlier
// versions wrote them to ~/.codex/hooks.json; those entries are moved, since
// Codex warns when hooks come from both files.
func setupCodex(stdout, stderr io.Writer, dryRun, force bool) int {
	hooksPath := filepath.Join(homeDir(), ".codex", "hooks.json")
	configPath := filepath.Join(homeDir(), ".codex", "config.toml")
	hookPath := filepath.Join(homeDir(), ".local", "share", "ai-attn", "hooks", "codex.sh")
	hookCmd := "bash " + shellQuote(hookPath)

	if !dryRun {
		if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
			fmt.Fprintf(stderr, "failed to create directory: %v\n", err)
			return exitError
		}
	}

	data, err := os.ReadFile(configPath)
	if err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(stderr, "failed to read %s: %v\n", configPath, err)
		return exitError
	}
	if _, err := toml.Decode(string(data), new(map[string]any)); err != nil {
		fmt.Fprintf(stderr, "failed to parse %s: %v\n", configPath, err)
		return exitError
	}

	// Drop the previous block first, so the legacy cleanup below (which
	// re-encodes the file) never sees ai-attn's hooks as plain data.
	config := []byte(removeCodexBlock(string(data)))
	if cleaned, changed, cleanupErr := cleanupLegacyCodexConfig(config, configPath, force); cleanupErr != nil {
		fmt.Fprintln(stderr, cleanupErr)
		return exitError
	} else if changed {
		config = cleaned
	}
	legacyCleaned := string(config) != removeCodexBlock(string(data))

	updated := appendCodexBlock(string(config), codexHooksBlock(hookCmd))
	if _, err := toml.Decode(updated, new(map[string]any)); err != nil {
		fmt.Fprintf(stderr, "codex: refusing to write %s: the result would not parse (%v)\n", configPath, err)
		fmt.Fprintln(stderr, "  Its existing hooks may be in a form ai-attn's [[hooks.<Event>]] tables cannot extend.")
		return exitError
	}

	migrated, hooksJSON, removeHooksJSON, migrateErr := migrateCodexHooksJSON(hooksPath)
	if migrateErr != nil {
		fmt.Fprintln(stderr, migrateErr)
		return exitError
	}

	if dryRun {
		fmt.Fprintf(stdout, "codex: would install %d hooks in %s (dry-run)\n", len(codexHookEvents), configPath)
		if legacyCleaned {
			fmt.Fprintf(stdout, "codex: would remove legacy ai-attn notify from %s (dry-run)\n", configPath)
		}
		if migrated {
			fmt.Fprintf(stdout, "codex: would move ai-attn hooks out of %s (dry-run)\n", hooksPath)
		}
		return exitOK
	}

	if err := os.WriteFile(configPath, []byte(updated), 0o644); err != nil {
		fmt.Fprintf(stderr, "failed to write %s: %v\n", configPath, err)
		return exitError
	}
	if migrated {
		if removeHooksJSON {
			err = os.Remove(hooksPath)
		} else {
			err = os.WriteFile(hooksPath, hooksJSON, 0o644)
		}
		if err != nil {
			fmt.Fprintf(stderr, "failed to update %s: %v\n", hooksPath, err)
			return exitError
		}
	}

	fmt.Fprintf(stdout, "codex: installed %d hooks in %s\n", len(codexHookEvents), configPath)
	if migrated {
		fmt.Fprintf(stdout, "codex: moved ai-attn hooks out of %s\n", hooksPath)
	}
	fmt.Fprintln(stdout, "codex: approve the hooks in Codex (/hooks) if it asks; Codex skips hooks it has not approved")
	return exitOK
}

// codexHooksBlock renders ai-attn's hooks as config.toml array tables,
// between the block markers. Codex reads the same fields as in hooks.json.
func codexHooksBlock(hookCmd string) string {
	var b strings.Builder
	b.WriteString(codexBlockBegin + "\n")
	for i, event := range codexHookEvents {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "[[hooks.%s]]\nmatcher = \"\"\n\n", event)
		fmt.Fprintf(&b, "[[hooks.%s.hooks]]\n", event)
		fmt.Fprintf(&b, "type = \"command\"\ncommand = %s\ntimeout = 10\nstatusMessage = \"Updating ai-attn\"\n", tomlString(hookCmd))
	}
	b.WriteString(codexBlockEnd + "\n")
	return b.String()
}

// removeCodexBlock returns content without ai-attn's marked block.
func removeCodexBlock(content string) string {
	begin := strings.Index(content, codexBlockBegin)
	if begin < 0 {
		return content
	}
	end := strings.Index(content[begin:], codexBlockEnd)
	if end < 0 {
		return content
	}
	end += begin + len(codexBlockEnd)
	if end < len(content) && content[end] == '\n' {
		end++
	}
	before := strings.TrimRight(content[:begin], "\n")
	after := content[end:]
	if before == "" {
		return strings.TrimLeft(after, "\n")
	}
	if strings.TrimSpace(after) == "" {
		return before + "\n"
	}
	return before + "\n\n" + strings.TrimLeft(after, "\n")
}

// appendCodexBlock appends block at the end of content. Array tables must
// come after any plain keys, and the end of the file is the one place where
// a new table cannot capture keys that belong to another.
func appendCodexBlock(content, block string) string {
	content = strings.TrimRight(content, "\n")
	if content == "" {
		return block
	}
	return content + "\n\n" + block
}

// tomlString quotes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\u%04X", r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// migrateCodexHooksJSON removes ai-attn's entries from a hooks.json written
// by an earlier setup. It returns whether anything was removed, the new file
// contents, and whether the file should be deleted because nothing is left.
func migrateCodexHooksJSON(hooksPath string) (bool, []byte, bool, error) {
	data, err := os.ReadFile(hooksPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil, false, nil
		}
		return false, nil, false, fmt.Errorf("failed to read %s: %v", hooksPath, err)
	}
	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		return false, nil, false, fmt.Errorf("failed to parse %s: %v", hooksPath, err)
	}
	hooks, _ := settings["hooks"].(map[string]any)
	removed := false
	for event, val := range hooks {
		before := len(flattenHookCommands(val))
		kept := removeCodexAiAttnEntries(val)
		if len(flattenHookCommands(kept)) != before {
			removed = true
		}
		if len(kept) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = kept
		}
	}
	if !removed {
		return false, nil, false, nil
	}
	if len(hooks) == 0 {
		delete(settings, "hooks")
	}
	if len(settings) == 0 {
		return true, nil, true, nil
	}
	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return false, nil, false, fmt.Errorf("failed to marshal %s: %v", hooksPath, err)
	}
	return true, append(out, '\n'), false, nil
}

// flattenHookCommands lists the commands in one event's hook groups.
func flattenHookCommands(eventEntry any) []string {
	var commands []string
	groups, _ := eventEntry.([]any)
	for _, g := range groups {
		group, _ := g.(map[string]any)
		if command, ok := group["command"].(string); ok {
			commands = append(commands, command)
		}
		hooks, _ := group["hooks"].([]any)
		for _, h := range hooks {
			hook, _ := h.(map[string]any)
			if command, ok := hook["command"].(string); ok {
				commands = append(commands, command)
			}
		}
	}
	return commands
}

func setupOpencode(stdout, stderr io.Writer, dryRun, force bool) int {
	configPath := filepath.Join(homeDir(), ".config", "opencode", "opencode.jsonc")
	pluginPath := filepath.Join(homeDir(), ".local", "share", "ai-attn", "plugins", "opencode")

	if !dryRun {
		if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
			fmt.Fprintf(stderr, "failed to create directory: %v\n", err)
			return exitError
		}
	}

	var config map[string]any

	data, err := os.ReadFile(configPath)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(stderr, "failed to read %s: %v\n", configPath, err)
			return exitError
		}
		config = map[string]any{}
	} else {
		if hasJSONCComments(string(data)) && !force {
			fmt.Fprintf(stderr, "opencode: refusing to overwrite %s: file contains comments that would be lost\n", configPath)
			fmt.Fprintln(stderr, "  Setup re-emits the config as plain JSON, dropping // and /* */ comments.")
			fmt.Fprintln(stderr, "  Either remove the comments, wire the plugin manually (see AGENTS.md),")
			fmt.Fprintln(stderr, "  or re-run with --force to overwrite.")
			return exitError
		}
		stripped := stripJSONCComments(string(data))
		if err := json.Unmarshal([]byte(stripped), &config); err != nil {
			fmt.Fprintf(stderr, "failed to parse %s: %v\n", configPath, err)
			return exitError
		}
	}

	plugins, _ := config["plugin"].([]any)

	var kept []any
	for _, p := range plugins {
		s, ok := p.(string)
		if ok && strings.Contains(s, aiAttnPluginMarker) {
			continue
		}
		kept = append(kept, p)
	}
	kept = append(kept, pluginPath)
	config["plugin"] = kept

	out, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "failed to marshal config: %v\n", err)
		return exitError
	}
	out = append(out, '\n')

	if dryRun {
		fmt.Fprintf(stdout, "opencode: would install plugin in %s (dry-run)\n", configPath)
		return exitOK
	}

	if err := os.WriteFile(configPath, out, 0o644); err != nil {
		fmt.Fprintf(stderr, "failed to write %s: %v\n", configPath, err)
		return exitError
	}

	fmt.Fprintf(stdout, "opencode: installed plugin in %s\n", configPath)
	return exitOK
}

// setupMuse installs the ai-attn plugin bundle into Muse.
//
// Unlike the other agents, Muse's hooks cannot be wired by editing a config
// file. Hook capabilities are delivered as a plugin: Muse copies the bundle
// into its own package cache and then requires the capabilities to be trusted
// before they will run. Setup therefore drives 'muse plugins' rather than
// writing JSON, and re-runs both steps every time — the trust decision is
// pinned to a content hash, so an updated bundle needs a fresh approval.
func setupMuse(stdout, stderr io.Writer, dryRun bool) int {
	pluginPath := filepath.Join(homeDir(), ".local", "share", "ai-attn", "plugins", "muse")

	if _, err := os.Stat(filepath.Join(pluginPath, ".muse-plugin", "plugin.json")); err != nil {
		fmt.Fprintf(stderr, "muse: plugin bundle not found at %s\n", pluginPath)
		fmt.Fprintln(stderr, "  Re-run the installer, or 'make install' from a source checkout.")
		return exitError
	}

	museBin, err := exec.LookPath("muse")
	if err != nil {
		fmt.Fprintln(stderr, "muse: 'muse' not found in PATH; skipping plugin install")
		return exitError
	}

	if dryRun {
		fmt.Fprintf(stdout, "muse: would install plugin %q from %s (dry-run)\n", musePluginID, pluginPath)
		return exitOK
	}

	// Muse gates its plugin subsystem behind an experimental flag. Setting it
	// here keeps setup working on builds where the feature is off by default;
	// builds without the gate ignore the variable.
	env := append(os.Environ(), "MUSE_EXPERIMENTAL_PLUGINS=1")

	steps := [][]string{
		{"plugins", "install", pluginPath, "--scope", "user"},
		{"plugins", "approve", musePluginID},
	}
	for _, args := range steps {
		cmd := exec.Command(museBin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			fmt.Fprintf(stderr, "muse: 'muse %s' failed: %v\n", strings.Join(args, " "), err)
			if trimmed := strings.TrimSpace(string(out)); trimmed != "" {
				fmt.Fprintf(stderr, "  %s\n", trimmed)
			}
			fmt.Fprintln(stderr, "  If Muse reports that plugins are unavailable in this build, the hook")
			fmt.Fprintln(stderr, "  path is gated off and ai-attn cannot receive Muse events yet.")
			return exitError
		}
	}

	fmt.Fprintf(stdout, "muse: installed plugin %q from %s\n", musePluginID, pluginPath)
	return exitOK
}

func hasJSONCComments(s string) bool {
	inString := false
	for i := 0; i < len(s); i++ {
		if inString {
			if s[i] == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if s[i] == '"' {
				inString = false
			}
			continue
		}
		if s[i] == '"' {
			inString = true
			continue
		}
		if i+1 < len(s) && s[i] == '/' && (s[i+1] == '/' || s[i+1] == '*') {
			return true
		}
	}
	return false
}

func stripJSONCComments(s string) string {
	var out strings.Builder
	inString := false
	inBlock := false
	i := 0
	for i < len(s) {
		if inBlock {
			if i+1 < len(s) && s[i] == '*' && s[i+1] == '/' {
				inBlock = false
				i += 2
				continue
			}
			if s[i] == '\n' {
				out.WriteByte('\n')
			}
			i++
			continue
		}
		if inString {
			if s[i] == '\\' && i+1 < len(s) {
				out.WriteByte(s[i])
				out.WriteByte(s[i+1])
				i += 2
				continue
			}
			if s[i] == '"' {
				inString = false
			}
			out.WriteByte(s[i])
			i++
			continue
		}
		if s[i] == '"' {
			inString = true
			out.WriteByte(s[i])
			i++
			continue
		}
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '/' {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '*' {
			inBlock = true
			i += 2
			continue
		}
		out.WriteByte(s[i])
		i++
	}
	return stripTrailingCommas(out.String())
}

// stripTrailingCommas removes commas immediately followed by ] or } (with any
// intervening whitespace), but only when they appear outside string literals.
// It runs after stripJSONCComments has already removed // and /* */ comments,
// so the only context we need to track here is whether we're inside a string.
func stripTrailingCommas(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	inString := false
	for i := 0; i < len(s); i++ {
		if inString {
			if s[i] == '\\' && i+1 < len(s) {
				out.WriteByte(s[i])
				out.WriteByte(s[i+1])
				i++
				continue
			}
			if s[i] == '"' {
				inString = false
			}
			out.WriteByte(s[i])
			continue
		}
		if s[i] == '"' {
			inString = true
			out.WriteByte(s[i])
			continue
		}
		if s[i] == ',' {
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
				j++
			}
			if j < len(s) && (s[j] == ']' || s[j] == '}') {
				i = j - 1
				continue
			}
		}
		out.WriteByte(s[i])
	}
	return out.String()
}

func removeAiAttnEntries(eventEntry any) []any {
	return removeHookEntries(eventEntry, func(command string) bool {
		return strings.Contains(command, claudeHookSuffix)
	})
}

func removeCodexAiAttnEntries(eventEntry any) []any {
	return removeHookEntries(eventEntry, codexCommandIsAiAttn)
}

func removeHookEntries(eventEntry any, matches func(string) bool) []any {
	matchers, ok := eventEntry.([]any)
	if !ok {
		return nil
	}
	var kept []any
	for _, m := range matchers {
		matcher, ok := m.(map[string]any)
		if !ok {
			kept = append(kept, m)
			continue
		}

		hookList, ok := matcher["hooks"].([]any)
		if !ok {
			if command, ok := matcher["command"].(string); ok && matches(command) {
				continue
			}
			kept = append(kept, m)
			continue
		}

		filtered := make([]any, 0, len(hookList))
		for _, h := range hookList {
			hook, ok := h.(map[string]any)
			if !ok {
				filtered = append(filtered, h)
				continue
			}
			if command, ok := hook["command"].(string); ok && matches(command) {
				continue
			}
			filtered = append(filtered, h)
		}
		if len(filtered) == 0 {
			continue
		}
		matcher["hooks"] = filtered
		kept = append(kept, matcher)
	}
	return kept
}

func codexCommandIsAiAttn(command string) bool {
	return strings.Contains(command, codexHookSuffix) ||
		strings.Contains(command, "ai-attn hook --agent codex")
}

// cleanupLegacyCodexConfig removes settings left by pre-hooks versions of
// ai-attn from config.toml's contents (data). It re-encodes the file, so it
// returns changed=false, and the caller keeps data as is, when there is
// nothing to remove.
func cleanupLegacyCodexConfig(data []byte, configPath string, force bool) ([]byte, bool, error) {
	if len(data) == 0 {
		return nil, false, nil
	}

	var config map[string]any
	if err := toml.Unmarshal(data, &config); err != nil {
		return nil, false, fmt.Errorf("failed to parse %s: %v", configPath, err)
	}

	changed := false
	if existing, ok := config["notify"].([]any); ok && legacyNotifyIsAiAttn(existing) {
		delete(config, "notify")
		changed = true
	}

	if features, ok := config["features"].(map[string]any); ok {
		if raw, ok := features["codex_hooks"]; ok {
			if _, hasHooks := features["hooks"]; !hasHooks {
				features["hooks"] = raw
			}
			delete(features, "codex_hooks")
			changed = true
		}
		if len(features) == 0 {
			delete(config, "features")
		}
	}

	if !changed {
		return nil, false, nil
	}

	var buf strings.Builder
	if err := toml.NewEncoder(&buf).Encode(config); err != nil {
		return nil, false, fmt.Errorf("failed to marshal config: %v", err)
	}
	return []byte(buf.String()), true, nil
}

func legacyNotifyIsAiAttn(notify []any) bool {
	for _, v := range notify {
		if s, ok := v.(string); ok && strings.Contains(s, codexHookSuffix) {
			return true
		}
	}
	return false
}

func shellQuote(value string) string {
	if value == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
