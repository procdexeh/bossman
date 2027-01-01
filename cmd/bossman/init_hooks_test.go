package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initGitRepoForTest(t *testing.T) string {
	t.Helper()
	t.Setenv("BOSSMAN_DB", "")
	dir := t.TempDir()
	t.Chdir(dir)
	if out, err := exec.Command("git", "init", "-q").CombinedOutput(); err != nil {
		t.Skipf("git init unavailable: %v (%s)", err, out)
	}
	return dir
}

func readSettingsMap(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read settings %s: %v", path, err)
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("parse settings %s: %v\n%s", path, err, data)
	}
	return root
}

func eventGroups(t *testing.T, root map[string]any, event string) []any {
	t.Helper()
	hooks, ok := root["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("settings missing hooks object: %+v", root)
	}
	raw, ok := hooks[event]
	if !ok {
		t.Fatalf("settings missing hook event %s: %+v", event, hooks)
	}
	groups, ok := raw.([]any)
	if !ok {
		t.Fatalf("hook event %s is not an array: %T", event, raw)
	}
	return groups
}

func groupCommands(t *testing.T, groups []any) []string {
	t.Helper()
	var cmds []string
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			t.Fatalf("hook group is not an object: %T", g)
		}
		hooksRaw, ok := gm["hooks"].([]any)
		if !ok {
			continue
		}
		for _, h := range hooksRaw {
			hm, ok := h.(map[string]any)
			if !ok {
				continue
			}
			if c, ok := hm["command"].(string); ok {
				cmds = append(cmds, c)
			}
		}
	}
	return cmds
}

func containsStringValue(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func countCommandValue(values []string, want string) int {
	n := 0
	for _, v := range values {
		if v == want {
			n++
		}
	}
	return n
}

func TestInitInstallsClaudeHooksAndScripts(t *testing.T) {
	dir := initGitRepoForTest(t)
	out, err := captureStdout(t, func() error { return (&app{json: true}).cmdInit(nil) })
	if err != nil {
		t.Fatalf("cmdInit --json: %v", err)
	}
	var res map[string]any
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode init JSON %q: %v", out, err)
	}
	settingsPath := filepath.Join(dir, ".claude", "settings.json")
	if res["hooks_installed"] != true {
		t.Errorf("init hooks_installed = %v, want true", res["hooks_installed"])
	}
	if res["claude_settings_path"] != settingsPath {
		t.Errorf("init claude_settings_path = %v, want %s", res["claude_settings_path"], settingsPath)
	}

	root := readSettingsMap(t, settingsPath)
	wantCmds := map[string]string{
		"SessionStart": filepath.Join(dir, ".bossman", "session-start.sh"),
		"PostToolUse":  filepath.Join(dir, ".bossman", "post-tool.sh"),
		"Stop":         filepath.Join(dir, ".bossman", "stop.sh"),
		"SubagentStop": filepath.Join(dir, ".bossman", "stop.sh"),
	}
	for event, wantCmd := range wantCmds {
		groups := eventGroups(t, root, event)
		if len(groups) != 1 {
			t.Fatalf("%s groups = %d, want 1", event, len(groups))
		}
		cmds := groupCommands(t, groups)
		if len(cmds) != 1 || cmds[0] != wantCmd {
			t.Errorf("%s commands = %v, want [%s]", event, cmds, wantCmd)
		}
		if !filepath.IsAbs(wantCmd) {
			t.Errorf("%s command %q is not absolute", event, wantCmd)
		}
		group := groups[0].(map[string]any)
		if event == "PostToolUse" {
			if group["matcher"] != postToolMatcher {
				t.Errorf("PostToolUse matcher = %v, want Edit|Write|MultiEdit|Bash", group["matcher"])
			}
		} else if _, has := group["matcher"]; has {
			t.Errorf("%s group unexpectedly has matcher %v", event, group["matcher"])
		}
	}

	// Scripts are executable 0755 and hooks.json documents the same hooks.
	for _, name := range []string{"session-start.sh", "post-tool.sh", "stop.sh"} {
		p := filepath.Join(dir, ".bossman", name)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Errorf("%s mode = %v, want 0755", name, info.Mode().Perm())
		}
	}
	hooksJSONPath := filepath.Join(dir, ".bossman", "hooks.json")
	hookDoc := readSettingsMap(t, hooksJSONPath)
	if hooksMap, ok := hookDoc["hooks"].(map[string]any); !ok || len(hooksMap) != 4 {
		t.Errorf(".bossman/hooks.json hooks = %+v, want 4 events", hookDoc["hooks"])
	}
	if g := eventGroups(t, hookDoc, "PostToolUse"); len(g) == 0 || g[0].(map[string]any)["matcher"] != postToolMatcher {
		t.Errorf(".bossman/hooks.json PostToolUse matcher incorrect: %+v", g)
	}

	// Human output reports the hooks line.
	human, err := captureStdout(t, func() error { return (&app{}).cmdInit(nil) })
	if err != nil {
		t.Fatalf("cmdInit human: %v", err)
	}
	if !strings.Contains(human, "hooks: .claude/settings.json (SessionStart, PostToolUse, Stop, SubagentStop)") {
		t.Errorf("init human output missing hooks line:\n%s", human)
	}
}

func piExtensionProjectDirLiteral(t *testing.T, content string) string {
	t.Helper()
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "const PROJECT_DIR = ") {
			continue
		}
		literal := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(line, "const PROJECT_DIR = ")), ";")
		var got string
		if err := json.Unmarshal([]byte(literal), &got); err != nil {
			t.Fatalf("PROJECT_DIR literal %q is not a valid JSON/TS string: %v", literal, err)
		}
		return got
	}
	t.Fatalf("pi extension missing PROJECT_DIR declaration:\n%s", content)
	return ""
}

func bunExecutableForTest(t *testing.T) string {
	t.Helper()
	if bun, err := exec.LookPath("bun"); err == nil {
		return bun
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidate := filepath.Join(home, ".bun", "bin", "bun")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	t.Skip("bun not found on PATH or in ~/.bun/bin/bun")
	return ""
}

func TestInitInstallsPiExtensionAndIsIdempotent(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	dir := initGitRepoForTest(t)

	out, err := captureStdout(t, func() error { return (&app{json: true}).cmdInit(nil) })
	if err != nil {
		t.Fatalf("cmdInit --json: %v", err)
	}
	var res map[string]any
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode init JSON %q: %v", out, err)
	}
	piPath := filepath.Join(dir, ".pi", "extensions", "bossman.ts")
	if res["pi_extension_path"] != piPath {
		t.Errorf("init pi_extension_path = %v, want %s", res["pi_extension_path"], piPath)
	}
	info, err := os.Stat(piPath)
	if err != nil {
		t.Fatalf("stat pi extension %s: %v", piPath, err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("pi extension mode = %v, want 0644", info.Mode().Perm())
	}
	first, err := os.ReadFile(piPath)
	if err != nil {
		t.Fatalf("read pi extension: %v", err)
	}
	content := string(first)
	for _, want := range []string{
		"bossman hook post-tool",
		"bossman hook stop",
		"agent_before_settle",
		"tool_result",
		"before_agent_start",
		"resources_discover",
		"session_compact",
		"bossman-close-guard",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("pi extension missing %q", want)
		}
	}
	if strings.Contains(content, "__BOSSMAN_PROJECT_DIR__") {
		t.Errorf("pi extension still contains project dir placeholder")
	}
	if got := piExtensionProjectDirLiteral(t, content); got != dir {
		t.Errorf("pi extension PROJECT_DIR = %q, want %q", got, dir)
	}

	// Re-running init rewrites the same extension cleanly and never touches
	// global ~/.pi (HOME points at an isolated temp dir).
	human, err := captureStdout(t, func() error { return (&app{}).cmdInit(nil) })
	if err != nil {
		t.Fatalf("cmdInit human: %v", err)
	}
	if !strings.Contains(human, "pi hooks: .pi/extensions/bossman.ts (loads when project trusted)") {
		t.Errorf("init human output missing pi hooks line:\n%s", human)
	}
	second, err := os.ReadFile(piPath)
	if err != nil {
		t.Fatalf("read pi extension after rerun: %v", err)
	}
	if string(second) != content {
		t.Errorf("re-running init changed pi extension content")
	}
	if _, err := os.Stat(filepath.Join(tempHome, ".pi")); !os.IsNotExist(err) {
		t.Errorf("init touched global ~/.pi: err=%v", err)
	}
	extEntries, err := os.ReadDir(filepath.Join(dir, ".pi", "extensions"))
	if err != nil {
		t.Fatalf("read .pi/extensions: %v", err)
	}
	if len(extEntries) != 1 || extEntries[0].Name() != "bossman.ts" {
		t.Errorf(".pi/extensions entries = %v, want only bossman.ts", extEntries)
	}
}

func TestRenderPiExtensionQuotesProjectDir(t *testing.T) {
	projectDir := `/tmp/proj "quoted" dir with spaces \ backslash`
	rendered, err := renderPiExtension(projectDir)
	if err != nil {
		t.Fatalf("renderPiExtension: %v", err)
	}
	if strings.Contains(rendered, "__BOSSMAN_PROJECT_DIR__") {
		t.Fatalf("renderPiExtension left placeholder unreplaced")
	}
	if got := piExtensionProjectDirLiteral(t, rendered); got != projectDir {
		t.Errorf("PROJECT_DIR literal = %q, want %q", got, projectDir)
	}
}

func TestInitPiExtensionBunBuild(t *testing.T) {
	bun := bunExecutableForTest(t)
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("BOSSMAN_DB", "")
	repoDir := filepath.Join(t.TempDir(), `proj "quoted" dir`)
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	t.Chdir(repoDir)
	if out, err := exec.Command("git", "init", "-q").CombinedOutput(); err != nil {
		t.Skipf("git init unavailable: %v (%s)", err, out)
	}
	if _, err := captureStdout(t, func() error { return (&app{}).cmdInit(nil) }); err != nil {
		t.Fatalf("cmdInit: %v", err)
	}
	piPath := filepath.Join(repoDir, ".pi", "extensions", "bossman.ts")
	data, err := os.ReadFile(piPath)
	if err != nil {
		t.Fatalf("read pi extension: %v", err)
	}
	if got := piExtensionProjectDirLiteral(t, string(data)); got != repoDir {
		t.Fatalf("PROJECT_DIR literal = %q, want %q", got, repoDir)
	}
	outDir := t.TempDir()
	cmd := exec.Command(bun, "build", piPath, "--outdir", outDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bun build failed: %v\n%s\n--- extension ---\n%s", err, out, data)
	}
	built, err := os.ReadDir(outDir)
	if err != nil || len(built) == 0 {
		t.Errorf("bun build produced no output: entries=%v err=%v", built, err)
	}
	if _, err := os.Stat(filepath.Join(tempHome, ".pi")); !os.IsNotExist(err) {
		t.Errorf("pi extension build/install touched global ~/.pi: err=%v", err)
	}
}

func TestInitHooksMergePreservesSettingsAndIsIdempotent(t *testing.T) {
	dir := initGitRepoForTest(t)
	settingsPath := filepath.Join(dir, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	original := `{
  "model": "x",
  "permissions": {"allow": ["Bash(ls:*)"]},
  "hooks": {
    "PostToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "echo custom"}]}
    ]
  }
}
`
	if err := os.WriteFile(settingsPath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	postToolCmd := filepath.Join(dir, ".bossman", "post-tool.sh")
	stopCmd := filepath.Join(dir, ".bossman", "stop.sh")
	sessionCmd := filepath.Join(dir, ".bossman", "session-start.sh")

	for i := 0; i < 2; i++ {
		if _, err := captureStdout(t, func() error { return (&app{}).cmdInit(nil) }); err != nil {
			t.Fatalf("cmdInit run %d: %v", i+1, err)
		}
		root := readSettingsMap(t, settingsPath)
		if root["model"] != "x" {
			t.Errorf("run %d: model = %v, want x", i+1, root["model"])
		}
		perms, ok := root["permissions"].(map[string]any)
		if !ok || perms["allow"] == nil {
			t.Errorf("run %d: permissions not preserved: %+v", i+1, root["permissions"])
		}
		postGroups := eventGroups(t, root, "PostToolUse")
		if len(postGroups) != 2 {
			t.Fatalf("run %d: PostToolUse groups = %d, want 2 (custom + bossman)", i+1, len(postGroups))
		}
		cmds := groupCommands(t, postGroups)
		if !containsStringValue(cmds, "echo custom") {
			t.Errorf("run %d: custom hook lost: %v", i+1, cmds)
		}
		if countCommandValue(cmds, postToolCmd) != 1 {
			t.Errorf("run %d: bossman PostToolUse commands = %v, want exactly one %s", i+1, cmds, postToolCmd)
		}
		if customGroup, ok := postGroups[0].(map[string]any); !ok || customGroup["matcher"] != "Bash" {
			t.Errorf("run %d: custom group matcher not preserved: %+v", i+1, postGroups[0])
		}
		for event, wantCmd := range map[string]string{
			"SessionStart": sessionCmd,
			"Stop":         stopCmd,
			"SubagentStop": stopCmd,
		} {
			groups := eventGroups(t, root, event)
			if len(groups) != 1 {
				t.Errorf("run %d: %s groups = %d, want 1", i+1, event, len(groups))
			}
			if evCmds := groupCommands(t, groups); len(evCmds) != 1 || evCmds[0] != wantCmd {
				t.Errorf("run %d: %s commands = %v, want [%s]", i+1, event, evCmds, wantCmd)
			}
		}
	}
}

func TestInitNoHooksSkipsSettings(t *testing.T) {
	t.Run("fresh repo does not create settings", func(t *testing.T) {
		dir := initGitRepoForTest(t)
		settingsPath := filepath.Join(dir, ".claude", "settings.json")
		human, err := captureStdout(t, func() error { return (&app{}).cmdInit([]string{"--no-hooks"}) })
		if err != nil {
			t.Fatalf("cmdInit --no-hooks: %v", err)
		}
		if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
			t.Errorf("--no-hooks created %s: err=%v", settingsPath, err)
		}
		piPath := filepath.Join(dir, ".pi", "extensions", "bossman.ts")
		if _, err := os.Stat(piPath); !os.IsNotExist(err) {
			t.Errorf("--no-hooks created %s: err=%v", piPath, err)
		}
		if !strings.Contains(human, "hooks: skipped (--no-hooks)") {
			t.Errorf("human output missing skipped hooks line:\n%s", human)
		}
		for _, name := range []string{"session-start.sh", "post-tool.sh", "stop.sh"} {
			p := filepath.Join(dir, ".bossman", name)
			info, err := os.Stat(p)
			if err != nil {
				t.Errorf("missing script %s: %v", p, err)
				continue
			}
			if info.Mode().Perm() != 0o755 {
				t.Errorf("%s mode = %v, want 0755", name, info.Mode().Perm())
			}
		}
		if _, err := os.Stat(filepath.Join(dir, ".bossman", "hooks.json")); err != nil {
			t.Errorf("--no-hooks should still write hooks.json: %v", err)
		}
	})

	t.Run("existing settings unchanged", func(t *testing.T) {
		dir := initGitRepoForTest(t)
		settingsPath := filepath.Join(dir, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
			t.Fatal(err)
		}
		original := `{"model":"x","hooks":{"PostToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"echo custom"}]}]}}` + "\n"
		if err := os.WriteFile(settingsPath, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := captureStdout(t, func() error { return (&app{json: true}).cmdInit([]string{"--no-hooks"}) })
		if err != nil {
			t.Fatalf("cmdInit --no-hooks --json: %v", err)
		}
		var res map[string]any
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("decode init JSON: %v", err)
		}
		if res["hooks_installed"] != false {
			t.Errorf("hooks_installed = %v, want false", res["hooks_installed"])
		}
		piPath := filepath.Join(dir, ".pi", "extensions", "bossman.ts")
		if _, err := os.Stat(piPath); !os.IsNotExist(err) {
			t.Errorf("--no-hooks created %s: err=%v", piPath, err)
		}
		got, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != original {
			t.Errorf("--no-hooks modified existing settings:\ngot:  %q\nwant: %q", string(got), original)
		}
	})
}
