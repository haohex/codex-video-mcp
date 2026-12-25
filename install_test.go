package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func configure(action string, args []string, in io.Reader, out io.Writer) error {
	return configureCLI(action, args, in, out, out)
}

func isolatedHome(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(k, dir)
	}
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("LocalAppData", filepath.Join(dir, "cache"))
	t.Setenv("CODEX_HOME", dir)
	clearVideoEnv(t)
	t.Setenv("OPENAI_API_KEY", "fallback")
	t.Setenv("OPENAI_BASE_URL", "https://api.example.com/v1/")
	return dir
}

func clearVideoEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"CODEX_VIDEO_API_KEY", "CODEX_VIDEO_BASE_URL", "CODEX_VIDEO_MCP_CONFIG",
		"NEWAPI_API_KEY", "NEWAPI_BASE_URL", "NEWAPI_VIDEO_MCP_CONFIG"} {
		t.Setenv(name, "")
	}
}

func TestLegacyEnvironment(t *testing.T) {
	dir := isolatedHome(t)
	old := filepath.Join(dir, "old.json")
	current := filepath.Join(dir, "current.json")
	for path, value := range map[string]string{old: "old", current: "current"} {
		if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"base_url":"https://api.example.com","api_key":%q}`, value)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NEWAPI_VIDEO_MCP_CONFIG", old)
	if newGateway().key != "old" {
		t.Fatal("legacy config ignored")
	}
	t.Setenv("CODEX_VIDEO_MCP_CONFIG", current)
	if newGateway().key != "current" {
		t.Fatal("explicit new config ignored")
	}
	t.Setenv("CODEX_VIDEO_MCP_CONFIG", "")
	t.Setenv("NEWAPI_BASE_URL", "https://api.example.com")
	t.Setenv("NEWAPI_API_KEY", "legacy")
	check := func(root, want string) {
		t.Helper()
		g := newGateway()
		key, _ := (codexFile{}).existingKey(root, dir)
		if installBase() != root || g.root != root || g.key != want || key != want {
			t.Fatal("incorrect environment precedence")
		}
	}
	check("https://api.example.com", "legacy")
	t.Setenv("CODEX_VIDEO_BASE_URL", "https://api.example.com:8443")
	check("https://api.example.com:8443", "")
	t.Setenv("CODEX_VIDEO_API_KEY", "current")
	check("https://api.example.com:8443", "current")
}

func TestLegacyMigration(t *testing.T) {
	dir := isolatedHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer previous" {
			t.Error("incorrect migration credential")
		}
		fmt.Fprint(w, `{"result":{"tools":[{"name":"video_understanding.video_view"}]}}`)
	}))
	defer server.Close()
	path := filepath.Join(dir, "config.toml")
	old, _ := appConfigPath(legacyApp)
	current, _ := configPath()
	cacheRoot, _ := cacheDir()
	oldCache := filepath.Join(cacheRoot, legacyApp, "uploads.json")
	currentCache := filepath.Join(cacheRoot, appName, "uploads.json")
	write := func(p, content string) {
		t.Helper()
		if err := savePrivate(p, []byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	absent := func(paths ...string) {
		t.Helper()
		for _, p := range paths {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Fatal("migration data left behind")
			}
		}
	}
	legacy := legacyTable(legacyBinary(), old)
	const keep = "# preserve\n"
	write(path, keep+legacy)
	write(oldCache, "{}")
	write(legacyBinary(), "fixture")
	write(old, fmt.Sprintf(`{"base_url":%q,"api_key":"previous"}`, server.URL+"/v1"))
	b := legacyBlock{config: old}
	if b.previousKey("https://api.example.com") != "" {
		t.Fatal("cross-site reuse")
	}
	var log bytes.Buffer
	if err := configure("install", []string{"--base-url", server.URL, "--no-prompt"}, nil, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "previous newapi-video-mcp config") || !strings.Contains(log.String(), displayPath(legacyBinary())) {
		t.Fatal("migration details missing")
	}
	if _, err := os.Stat(legacyBinary()); err != nil {
		t.Fatal("old binary removed by CLI")
	}
	backups, _ := filepath.Glob(path + ".bak-codex-video-*")
	if len(backups) != 1 {
		t.Fatal("expected one backup")
	}
	backup, _ := os.ReadFile(backups[0])
	installed, _ := os.ReadFile(path)
	if string(backup) != keep+legacy || bytes.Contains(installed, []byte("newapi")) || bytes.Count(installed, []byte("[mcp_servers.codex_video]")) != 1 {
		t.Fatal("incorrect managed block migration")
	}
	absent(filepath.Dir(old), filepath.Dir(oldCache))
	write(old, fmt.Sprintf(`{"base_url":%q,"api_key":"previous"}`, server.URL))
	if b.previousKey(server.URL) != "" {
		t.Fatal("legacy key reused despite new config")
	}
	write(oldCache, "{}")
	write(currentCache, "{}")
	write(path, legacy+string(installed))
	if err := configure("uninstall", nil, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	absent(old, oldCache, current, currentCache)
	if got, err := os.ReadFile(path); err != nil || string(got) != keep {
		t.Fatal("uninstall did not preserve unrelated TOML")
	}
}

func legacyTable(command, path string) string {
	return fmt.Sprintf("%s\n[mcp_servers.newapi_video]\ncommand = %q\nenv = { NEWAPI_VIDEO_MCP_CONFIG = %q }\n%s\n", legacyStart, command, path, legacyEnd)
}

func TestLegacyPartialEnvironment(t *testing.T) {
	for _, field := range []string{"BASE_URL", "API_KEY"} {
		isolatedHome(t)
		missing := "NEWAPI_BASE_URL"
		if field == "BASE_URL" {
			t.Setenv("NEWAPI_BASE_URL", "https://api.example.com")
			missing = "NEWAPI_API_KEY"
		} else {
			t.Setenv("NEWAPI_API_KEY", "fixture")
		}
		if err := newGateway().validate(); err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatal("missing legacy variable not identified")
		}
	}
}

func TestLegacyNoMixedCredentials(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }))
	defer s.Close()
	for _, pair := range [][2]string{{"CODEX_VIDEO_BASE_URL", "NEWAPI_API_KEY"}, {"NEWAPI_BASE_URL", "CODEX_VIDEO_API_KEY"}} {
		dir := isolatedHome(t)
		t.Setenv(pair[0], s.URL)
		t.Setenv(pair[1], "fixture")
		putFixture(t, filepath.Join(dir, "config.toml"), fmt.Sprintf("[model_providers.demo]\nbase_url=%q\nenv_key=%q", s.URL, pair[1]))
		if err := configure("install", []string{"--no-prompt", "--base-url", s.URL}, nil, io.Discard); !errors.Is(err, keyRequired) {
			t.Fatal("mixed environment selected")
		}
		if err := configure("install", []string{"--no-prompt"}, nil, io.Discard); err == nil {
			t.Fatal("incomplete pair accepted")
		}
	}
}

func TestLegacySitePath(t *testing.T) {
	isolatedHome(t)
	old, _ := appConfigPath(legacyApp)
	b := legacyBlock{config: old}
	for _, tc := range []struct {
		url string
		ok  bool
	}{
		{"https://API.EXAMPLE.COM/a/v1/", true},
		{"https://api.example.com/a/", true},
		{"https://api.example.com/b", false},
		{"https://api.example.com/A", false},
		{"https://api.example.com/a?tenant=b", false},
		{"https://api.example.com/a#foo", false},
		{"https://api.example.com:8443/a", false},
	} {
		if err := savePrivate(old, []byte(fmt.Sprintf(`{"base_url":%q,"api_key":"fixture"}`, tc.url))); err != nil {
			t.Fatal(err)
		}
		if (b.previousKey("https://api.example.com/a") != "") != tc.ok {
			t.Fatal("incorrect site match", tc.url)
		}
	}
}

func TestLegacyDirectoryAlias(t *testing.T) {
	for _, targetOld := range []bool{true, false} {
		dir := isolatedHome(t)
		path := filepath.Join(dir, "config.toml")
		old, _ := appConfigPath(legacyApp)
		current, _ := configPath()
		target := filepath.Dir(old)
		if !targetOld {
			target = t.TempDir()
		}
		if err := os.MkdirAll(filepath.Dir(current), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(target, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0755); err != nil {
			t.Fatal(err)
		}
		before, _ := os.Stat(target)
		putFixture(t, filepath.Join(target, "config.json"), "unchanged")
		putFixture(t, path, "# original")
		if err := os.Symlink(target, filepath.Dir(current)); err != nil {
			t.Skip("symlinks unavailable")
		}
		if err := mockInstall(t, func() { t.Error("probe before path verification") }); err == nil {
			t.Fatal("alias accepted")
		}
		expectFile(t, path, "# original")
		expectFile(t, filepath.Join(target, "config.json"), "unchanged")
		after, err := os.Stat(target)
		if err != nil || before.Mode() != after.Mode() {
			t.Fatal("directory permissions changed")
		}
		if files, _ := filepath.Glob(path + ".bak-*"); len(files) != 0 {
			t.Fatal("unexpected backup")
		}
	}
}

func TestLegacyBlockOwnership(t *testing.T) {
	dir := isolatedHome(t)
	path := filepath.Join(dir, "config.toml")
	const table = "[mcp_servers.newapi_video]\n"
	for _, body := range []string{"", table + table, table + "[mcp_servers.other]\n", table + "[projects.demo]\n", table + "[[mcp_servers.other]]\n", "x=1\n" + table} {
		original := serverTable("demo", "demo") + legacyStart + "\n" + body + legacyEnd + "\n"
		putFixture(t, path, original)
		for _, action := range []string{"install", "uninstall"} {
			if err := configure(action, nil, nil, io.Discard); !errors.Is(err, badMarkers) {
				t.Fatal("ambiguous block accepted")
			}
			expectFile(t, path, original)
		}
	}
	putFixture(t, path, legacyStart+"\n"+table+"note='''\n"+legacyEnd+"\n[other]\n'''\n[mcp_servers.newapi_video.env]\nNEWAPI_VIDEO_MCP_CONFIG='demo'\n"+legacyEnd+"\n# keep")
	if c, err := readCodex(path); err != nil || c.kept != "# keep" || c.legacy.config != "demo" {
		t.Fatal("multiline marker or env subtable misread")
	}
	for _, name := range []string{"newapi_video", "codex_video"} {
		for _, line := range []string{"[mcp_servers." + name + "]", "mcp_servers." + name + ".command='demo'"} {
			putFixture(t, path, line)
			if _, err := readCodex(path); err == nil || !strings.Contains(err.Error(), "mcp_servers."+name) {
				t.Fatal("wrong conflict diagnostic")
			}
		}
	}
}

func TestLegacyUnverifiedPaths(t *testing.T) {
	for _, kind := range []string{"custom", "absent", "file link", "directory link"} {
		t.Run(kind, func(t *testing.T) {
			dir := isolatedHome(t)
			path := filepath.Join(dir, "config.toml")
			old, _ := appConfigPath(legacyApp)
			custom := filepath.Join(t.TempDir(), "config.json")
			const data = `{"base_url":"https://api.example.com","api_key":"fixture"}`
			putFixture(t, custom, data)
			declared := old
			if err := os.MkdirAll(filepath.Dir(filepath.Dir(old)), 0700); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "directory link":
				if os.Symlink(filepath.Dir(custom), filepath.Dir(old)) != nil {
					t.Skip("symlinks unavailable")
				}
			case "file link":
				if err := os.MkdirAll(filepath.Dir(old), 0700); err != nil {
					t.Fatal(err)
				}
				if os.Symlink(custom, old) != nil {
					t.Skip("symlinks unavailable")
				}
			default:
				if err := savePrivate(old, []byte(data)); err != nil {
					t.Fatal(err)
				}
				declared = custom
			}
			if kind != "absent" {
				putFixture(t, path, legacyTable(legacyBinary(), declared))
			}
			c, err := readCodex(path)
			if err != nil || c.legacy.previousKey("https://api.example.com") != "" {
				t.Fatal("unverified config accepted")
			}
			var log bytes.Buffer
			if err := configure("uninstall", nil, nil, &log); err != nil || !strings.Contains(log.String(), "manually") {
				t.Fatal("expected manual cleanup notice")
			}
			expectFile(t, old, data)
			expectFile(t, custom, data)
		})
	}
}

func TestLegacyBinaryScope(t *testing.T) {
	isolatedHome(t)
	old := legacyBinary()
	custom := filepath.Join(t.TempDir(), legacyApp)
	if err := savePrivate(old, []byte("default")); err != nil {
		t.Fatal(err)
	}
	putFixture(t, custom, "custom")
	exe := filepath.Join(filepath.Dir(old), appName)
	for _, command := range []string{"", custom} {
		(legacyBlock{command: command}).handleBinary(exe, true, io.Discard)
		expectFile(t, old, "default")
		expectFile(t, custom, "custom")
	}
	b := legacyBlock{command: old}
	if runtime.GOOS != "windows" {
		b.handleBinary(filepath.Join(filepath.Dir(custom), appName), true, io.Discard)
		expectFile(t, old, "default")
		expectFile(t, custom, "custom")
	}
	b.handleBinary(exe, true, io.Discard)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("confirmed binary not removed")
	}
	if os.Symlink(custom, old) != nil {
		t.Skip("symlinks unavailable")
	}
	b.handleBinary(exe, true, io.Discard)
	expectFile(t, old, "custom")
}

func TestLegacyInstallerGuards(t *testing.T) {
	ps, err := os.ReadFile("scripts/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	script := string(ps)
	dir := strings.Index(script, "$oldDir).Attributes -band [IO.FileAttributes]::ReparsePoint")
	file := strings.Index(script, "$old).Attributes -band [IO.FileAttributes]::ReparsePoint")
	enable := strings.Index(script, "$cleanupArgs = @('--remove-legacy-binary')")
	if dir < 0 || file <= dir || enable <= file || strings.Contains(script, "Remove-Item -LiteralPath $old") || strings.Count(script, "@cleanupArgs") != 2 {
		t.Fatal("PowerShell must check both reparse points before authorizing cleanup")
	}
	if runtime.GOOS == "windows" {
		return
	}
	isolatedHome(t)
	sh, err := os.ReadFile("scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, tail, ok := strings.Cut(string(sh), "old=$bin_dir/newapi-video-mcp")
	if !ok {
		t.Fatal("missing binary check")
	}
	old := legacyBinary()
	if err := savePrivate(old, []byte("default")); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	custom := filepath.Join(binDir, legacyApp)
	putFixture(t, custom, "custom")
	stub := filepath.Join(binDir, appName)
	putFixture(t, stub, "#!/bin/sh\ncase \"$*\" in *--remove-legacy-binary*) exit 1;; esac\n")
	if err := os.Chmod(stub, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", "set -eu\nbin_dir=$1; bin=$2; key_stdin=yes; url=unused; shift 2\nold=$bin_dir/newapi-video-mcp"+tail, "sh", binDir, stub)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	expectFile(t, old, "default")
	expectFile(t, custom, "custom")
}

func TestRuntimeConfig(t *testing.T) {
	isolatedHome(t)
	if g := newGateway(); g.key != "fallback" || g.root != "https://api.example.com" {
		t.Fatal("expected fallback pair")
	}
	path, err := configPath()
	if err != nil || os.MkdirAll(filepath.Dir(path), 0700) != nil {
		t.Fatal("cannot create test config directory")
	}
	write := func(data string) {
		if os.WriteFile(path, []byte(data), 0600) != nil {
			t.Fatal("cannot write test config")
		}
	}
	write("{")
	if newGateway().validate() == nil {
		t.Fatal("invalid configuration silently ignored")
	}
	write("{\"base_url\":\"https://api.example.com:8443/v1\",\"api_key\":\"saved\"}")
	if g := newGateway(); g.root != "https://api.example.com:8443" || g.key != "saved" {
		t.Fatal("configuration not selected")
	}
	custom := filepath.Join(t.TempDir(), "custom.json")
	t.Setenv("CODEX_VIDEO_MCP_CONFIG", custom)
	if err := newGateway().validate(); err == nil || !strings.Contains(err.Error(), "install") {
		t.Fatal("missing explicit file did not stop fallback")
	}
	if os.WriteFile(custom, []byte(`{"base_url":"https://api.example.com","api_key":"explicit"}`), 0600) != nil || newGateway().key != "explicit" {
		t.Fatal("explicit file ignored")
	}
	t.Setenv("CODEX_VIDEO_BASE_URL", "https://api.example.com")
	if newGateway().validate() == nil {
		t.Fatal("partial environment should not inherit saved key")
	}
	t.Setenv("CODEX_VIDEO_API_KEY", "dedicated")
	if g := newGateway(); g.key != "dedicated" || g.root != "https://api.example.com" {
		t.Fatal("environment pair not selected")
	}
}

func TestCodexKeyLookup(t *testing.T) {
	dir := isolatedHome(t)
	const root = "https://api.example.com"
	t.Setenv("TEST_PROVIDER_KEY", "from-env")
	if os.WriteFile(filepath.Join(dir, "auth.json"), []byte("{\"OPENAI_API_KEY\":\"auth\"}"), 0600) != nil {
		t.Fatal("auth fixture")
	}
	for _, tc := range []struct{ content, want string }{
		{"[model_providers.demo]\nbase_url = 'https://API.EXAMPLE.COM/v1/' # ok\nexperimental_bearer_token=\"direct\"\nenv_key='TEST_PROVIDER_KEY'", "direct"},
		{"[model_providers.demo]\nbase_url='https://api.example.com'\nenv_key = \"TEST_PROVIDER_KEY\"", "from-env"},
		{"openai_base_url='https://api.example.com/v1'", "auth"},
		{"[model_providers.demo]\nbase_url='https://api.example.com'", ""},
		{"openai_base_url='https://api.example.com:8443'\n[model_providers.demo]\nbase_url='https://api.example.com'", ""},
		{"openai_base_url='https://api.example.com'\nnote='''hello'''", ""},
		{"[model_providers.demo]\nbase_url='https://api.example.com'\nenv_key='TEST_PROVIDER_KEY'\nargs=[\"\"\"hello\"\"\"]", ""},
		{"[model_providers.demo]\nbase_url='https://api.example.com:8443'\nexperimental_bearer_token='ignored'", ""},
		{"[other]\nopenai_base_url='https://api.example.com'", ""},
	} {
		path := filepath.Join(dir, "config.toml")
		if os.WriteFile(path, []byte(tc.content), 0600) != nil {
			t.Fatal("toml fixture")
		}
		c, err := readCodex(path)
		key, _ := c.existingKey(root, dir)
		if err != nil || key != tc.want {
			t.Fatal("incorrect credential source")
		}
	}
}

func TestInstallAndUninstall(t *testing.T) {
	dir := isolatedHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/openai/backend-api/ps/mcp" || r.Header.Get("Authorization") != "Bearer from-input" {
			t.Error("invalid probe")
		}
		var msg struct {
			JSONRPC, Method string
			ID              int
		}
		if json.NewDecoder(r.Body).Decode(&msg) != nil || msg.JSONRPC != "2.0" || msg.Method != "tools/list" || msg.ID != 1 {
			t.Error("invalid tools/list payload")
		}
		fmt.Fprint(w, `{"result":{"tools":[{"name":"video_understanding.video_view"},{"name":"video_understanding.get_metadata"}]}}`)
	}))
	defer server.Close()
	t.Setenv("CODEX_VIDEO_BASE_URL", server.URL+"/v1/")
	t.Setenv("CODEX_VIDEO_API_KEY", "lower-priority")
	const before = bom + "# preserve\r\nmodel = 'demo'\r\n"
	const old = blockStart + "\r\n[mcp_servers.codex_video] # old\r\ncommand='old'\r\n[mcp_servers.codex_video.env]\r\nEXAMPLE='ignored'\r\n" + blockEnd + "\r\n"
	const after = "[projects.'demo#1']\r\nvalue=1\r\n[mcp_servers.codex_video_extra]\r\ncommand='keep'"
	path := filepath.Join(dir, "config.toml")
	if os.WriteFile(path, []byte(before+old+after), 0640) != nil {
		t.Fatal("fixture failed")
	}
	var log bytes.Buffer
	if err := configure("install", []string{"--api-key-stdin"}, strings.NewReader("from-input\nignored"), &log); err != nil {
		t.Fatal("install failed")
	}
	if strings.Contains(log.String(), "from-input") || strings.ContainsAny(log.String(), "\x1b\r") || strings.Contains(log.String(), "Checking gateway") {
		t.Fatal("unexpected installation output")
	}
	requireOutput(t, log.String(), appName+" "+version, "[ok] Gateway", "[ok] API key", "entered", "[ok] Video tools", "get_metadata, video_view available", "[ok] Codex", filepath.Join("~", "config.toml"), "backup: config.toml.bak-codex-video-", "[ok] Key stored", "Restart Codex", "[..] Summarize /path/to/clip.mp4", "0:10 and 0:20", "audio input", "Uninstall: "+appName+" uninstall")
	backups, _ := filepath.Glob(path + ".bak-codex-video-*")
	if len(backups) != 1 {
		t.Fatal("missing backup")
	}
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal("read failed")
		}
		return string(b)
	}
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	cfg, _ := configPath()
	wantBlock := strings.ReplaceAll(serverTable(exe, cfg), "\n", "\r\n")
	if read(backups[0]) != before+old+after || read(path) != before+wantBlock+after || !strings.Contains(read(path), "env = { CODEX_VIDEO_MCP_CONFIG = ") {
		t.Fatal("unrelated TOML modified or backup incorrect")
	}
	t.Setenv("CODEX_VIDEO_BASE_URL", "")
	t.Setenv("CODEX_VIDEO_API_KEY", "")
	if g := newGateway(); g.root != server.URL || g.key != "from-input" {
		t.Fatal("saved credentials incorrect")
	}
	if runtime.GOOS != "windows" {
		for p, want := range map[string]os.FileMode{cfg: 0600, filepath.Dir(cfg): 0700, path: 0640, backups[0]: 0600} {
			if st, err := os.Stat(p); err != nil || st.Mode().Perm() != want {
				t.Fatal("wrong file permissions")
			}
		}
	}
	cacheBase, _ := cacheDir()
	cachePath := filepath.Join(cacheBase, appName)
	if os.MkdirAll(cachePath, 0700) != nil {
		t.Fatal("cache fixture")
	}
	log.Reset()
	if configure("uninstall", nil, nil, &log) != nil || read(path) != before+after {
		t.Fatal("uninstall failed")
	}
	requireOutput(t, log.String(), appName+" "+version, "[ok] Codex", "Removed managed block", "backup: config.toml.bak-codex-video-", "[ok] Key file", "Deleted", "[ok] Cache", "Cleared", removeCommand(exe))
	for _, p := range []string{cfg, cachePath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal("uninstall left private files")
		}
	}
	backups, _ = filepath.Glob(path + ".bak-codex-video-*")
	if len(backups) != 2 {
		t.Fatal("backup overwritten")
	}
}

func TestProbeFailureWritesNothing(t *testing.T) {
	dir := isolatedHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		fmt.Fprint(w, "{\"error\":{\"code\":\"video_no_channel\",\"message\":\"sensitive\"}}")
	}))
	defer server.Close()
	args := []string{"--base-url", server.URL, "--no-prompt"}
	if !errors.Is(configure("install", args, nil, &bytes.Buffer{}), keyRequired) {
		t.Fatal("expected prompt fallback")
	}
	t.Setenv("CODEX_VIDEO_API_KEY", "sensitive")
	var log bytes.Buffer
	err := configure("install", args, nil, &log)
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "video_no_channel") || strings.Contains(log.String()+err.Error(), "sensitive") {
		t.Fatal("unsafe or incomplete probe error")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("failed probe wrote files")
	}
}

func TestWindowsCommand(t *testing.T) {
	if !strings.Contains(serverTable("/bin/v", "c.json"), "\nomit_tools_from = [\"deferred\", \"code_mode\"]\n") {
		t.Fatal("tools must be declared directly")
	}
	if !strings.Contains(serverTable("C:\\Program Files\\video.exe", "config.json"), "command = \"C:\\\\Program Files\\\\video.exe\"") {
		t.Fatal("incorrect path escaping")
	}
}

func putFixture(t *testing.T, path, text string) {
	t.Helper()
	if os.WriteFile(path, []byte(text), 0600) != nil {
		t.Fatal("fixture write failed")
	}
}

func expectFile(t *testing.T, path, text string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != text {
		t.Fatal("unexpected file contents")
	}
}

func TestTwoSites(t *testing.T) {
	dir := isolatedHome(t)
	deny := func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected cross-site request") }
	a := httptest.NewServer(http.HandlerFunc(deny))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(deny))
	defer b.Close()
	t.Setenv("CODEX_VIDEO_BASE_URL", a.URL+"/v1")
	t.Setenv("CODEX_VIDEO_API_KEY", "site-a")
	putFixture(t, filepath.Join(dir, "auth.json"), `{"OPENAI_API_KEY":"auth-a"}`)
	path := filepath.Join(dir, "config.toml")
	base := fmt.Sprintf("openai_base_url='%s'\n[model_providers.a]\nbase_url='%s'\nexperimental_bearer_token='provider-a'\n[model_providers.b]\nbase_url='%s'\n", a.URL, a.URL, b.URL)
	for _, suffix := range []string{"", "env_key='CODEX_VIDEO_API_KEY'", "env_key='TEST_EMPTY_KEY'"} {
		t.Setenv("TEST_EMPTY_KEY", "")
		putFixture(t, path, base+suffix)
		if !errors.Is(configure("install", []string{"--base-url", b.URL, "--no-prompt"}, nil, io.Discard), keyRequired) {
			t.Fatal("cross-site key selected")
		}
	}
	putFixture(t, path, base+"experimental_bearer_token='provider-b'")
	c, err := readCodex(path)
	k1, _ := c.existingKey(a.URL, dir)
	k2, _ := c.existingKey(b.URL, dir)
	if err != nil || k1 != "site-a" || k2 != "provider-b" {
		t.Fatal("wrong matching credential")
	}
}

func TestUnmanagedConflict(t *testing.T) {
	dir := isolatedHome(t)
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("probe before conflict check") }))
	defer s.Close()
	t.Setenv("CODEX_VIDEO_API_KEY", "fixture")
	t.Setenv("CODEX_VIDEO_BASE_URL", s.URL)
	path := filepath.Join(dir, "config.toml")
	for _, text := range []string{
		"[mcp_servers.codex_video] # manual",
		"[mcp_servers.newapi_video] # manual",
		"mcp_servers.newapi_video.command = 'manual'",
		legacyStart + "\n" + blockEnd,
		blockStart + "\n" + legacyEnd,
		"[mcp_servers.'codex_video'.env]",
		"mcp_servers . codex_video.command = 'manual'",
		"[mcp_servers]\ncodex_video = {}",
		"mcp_servers = { other = {} }",
		" " + blockStart + "\n[mcp_servers.codex_video]",
		blockStart + "\nmissing_end=true",
	} {
		putFixture(t, path, text)
		for _, action := range []string{"install", "uninstall"} {
			if err := configure(action, nil, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "manually") {
				t.Fatal("manual configuration not protected")
			}
			expectFile(t, path, text)
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Fatal("unexpected write on conflict")
			}
		}
	}
}

func TestMultilineMarkers(t *testing.T) {
	dir := isolatedHome(t)
	path := filepath.Join(dir, "config.toml")
	original := bom + "args = [\"\"\"\r\n" + blockStart + "\r\n[mcp_servers.codex_video]\r\n" + blockEnd + "\r\n\"\"\"]"
	putFixture(t, path, original)
	c, err := readCodex(path)
	if err != nil || c.kept != original || c.blockOffset != -1 {
		t.Fatal("literal markers treated as managed block")
	}
	text := c.installed("exe", "cfg")
	if !strings.HasPrefix(text, original+"\r\n"+blockStart+"\r\n") {
		t.Fatal("missing appended CRLF")
	}
	putFixture(t, path, text)
	c, err = readCodex(path)
	if err != nil || c.kept != original+"\r\n" {
		t.Fatal("uninstall modified multiline literal")
	}
}

func mockInstall(t *testing.T, duringProbe func()) error {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if duringProbe != nil {
			duringProbe()
		}
		fmt.Fprint(w, `{"result":{"tools":[{"name":"video_understanding.video_view"}]}}`)
	}))
	defer s.Close()
	return configure("install", []string{"--base-url", s.URL, "--api-key-stdin"}, strings.NewReader("fixture\n"), io.Discard)
}

func TestChangedDuringProbe(t *testing.T) {
	dir := isolatedHome(t)
	path := filepath.Join(dir, "config.toml")
	putFixture(t, path, "# before")
	private, _ := configPath()
	if os.MkdirAll(filepath.Dir(private), 0700) != nil {
		t.Fatal("fixture directory")
	}
	putFixture(t, private, "previous")
	err := mockInstall(t, func() {
		if os.WriteFile(path, []byte("# edited"), 0600) != nil {
			t.Error("edit failed")
		}
	})
	if err == nil || !strings.Contains(err.Error(), "Retry") {
		t.Fatal("concurrent modification ignored")
	}
	expectFile(t, path, "# edited")
	expectFile(t, private, "previous")
	if files, _ := filepath.Glob(path + ".bak-*"); len(files) != 0 {
		t.Fatal("unexpected backup")
	}
}

func TestSymlinkPreserved(t *testing.T) {
	dir := isolatedHome(t)
	path := filepath.Join(dir, "config.toml")
	target := filepath.Join(t.TempDir(), "dotfile")
	putFixture(t, target, "# before")
	if err := os.Symlink(target, path); err != nil {
		t.Skip("symlinks unavailable")
	}
	if err := mockInstall(t, nil); err != nil {
		t.Fatal("install via symlink failed")
	}
	files, _ := filepath.Glob(target + ".bak-*")
	if len(files) != 1 {
		t.Fatal("backup not next to target")
	}
	expectFile(t, files[0], "# before")
	if err := configure("uninstall", nil, nil, io.Discard); err != nil {
		t.Fatal("uninstall via symlink failed")
	}
	if got, err := os.Readlink(path); err != nil || got != target {
		t.Fatal("symlink replaced")
	}
	expectFile(t, target, "# before\n")
}

func TestRollbackPrivateWrite(t *testing.T) {
	for _, existing := range []bool{false, true} {
		dir := isolatedHome(t)
		path := filepath.Join(dir, "config.toml")
		if existing {
			putFixture(t, path, "# original")
		}
		private, _ := configPath()
		if os.MkdirAll(private, 0700) != nil {
			t.Fatal("fixture directory")
		}
		err := mockInstall(t, nil)
		if err == nil || !strings.Contains(err.Error(), "restored") {
			t.Fatal("rollback not reported")
		}
		if existing {
			expectFile(t, path, "# original")
		} else if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("new config left behind")
		}
	}
}
