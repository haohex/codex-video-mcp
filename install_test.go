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
	t.Setenv("NEWAPI_API_KEY", "")
	t.Setenv("NEWAPI_BASE_URL", "")
	t.Setenv("NEWAPI_VIDEO_MCP_CONFIG", "")
	t.Setenv("OPENAI_API_KEY", "fallback")
	t.Setenv("OPENAI_BASE_URL", "https://api.example.com/v1/")
	return dir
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
	t.Setenv("NEWAPI_VIDEO_MCP_CONFIG", custom)
	if err := newGateway().validate(); err == nil || !strings.Contains(err.Error(), "install") {
		t.Fatal("missing explicit file did not stop fallback")
	}
	if os.WriteFile(custom, []byte(`{"base_url":"https://api.example.com","api_key":"explicit"}`), 0600) != nil || newGateway().key != "explicit" {
		t.Fatal("explicit file ignored")
	}
	t.Setenv("NEWAPI_BASE_URL", "https://api.example.com")
	if newGateway().validate() == nil {
		t.Fatal("partial environment should not inherit saved key")
	}
	t.Setenv("NEWAPI_API_KEY", "dedicated")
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
	t.Setenv("NEWAPI_BASE_URL", server.URL+"/v1/")
	t.Setenv("NEWAPI_API_KEY", "lower-priority")
	const before = bom + "# preserve\r\nmodel = 'demo'\r\n"
	const old = blockStart + "\r\n[mcp_servers.newapi_video] # old\r\ncommand='old'\r\n[mcp_servers.newapi_video.env]\r\nEXAMPLE='ignored'\r\n" + blockEnd + "\r\n"
	const after = "[projects.'demo#1']\r\nvalue=1\r\n[mcp_servers.newapi_video_extra]\r\ncommand='keep'"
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
	requireOutput(t, log.String(), appName+" "+version, "[ok] Gateway", "[ok] API key", "entered", "[ok] Video tools", "get_metadata, video_view available", "[ok] Codex", filepath.Join("~", "config.toml"), "backup: config.toml.bak-newapi-video-", "[ok] Key stored", "Restart Codex", "[..] Summarize /path/to/clip.mp4", "0:10 and 0:20", "audio input", "Uninstall: "+appName+" uninstall")
	backups, _ := filepath.Glob(path + ".bak-newapi-video-*")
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
	if read(backups[0]) != before+old+after || read(path) != before+wantBlock+after || !strings.Contains(read(path), "env = { NEWAPI_VIDEO_MCP_CONFIG = ") {
		t.Fatal("unrelated TOML modified or backup incorrect")
	}
	t.Setenv("NEWAPI_BASE_URL", "")
	t.Setenv("NEWAPI_API_KEY", "")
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
	requireOutput(t, log.String(), appName+" "+version, "[ok] Codex", "Removed managed block", "backup: config.toml.bak-newapi-video-", "[ok] Key file", "Deleted", "[ok] Cache", "Cleared", removeCommand(exe))
	for _, p := range []string{cfg, cachePath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal("uninstall left private files")
		}
	}
	backups, _ = filepath.Glob(path + ".bak-newapi-video-*")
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
	t.Setenv("NEWAPI_API_KEY", "sensitive")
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
	t.Setenv("NEWAPI_BASE_URL", a.URL+"/v1")
	t.Setenv("NEWAPI_API_KEY", "site-a")
	putFixture(t, filepath.Join(dir, "auth.json"), `{"OPENAI_API_KEY":"auth-a"}`)
	path := filepath.Join(dir, "config.toml")
	base := fmt.Sprintf("openai_base_url='%s'\n[model_providers.a]\nbase_url='%s'\nexperimental_bearer_token='provider-a'\n[model_providers.b]\nbase_url='%s'\n", a.URL, a.URL, b.URL)
	for _, suffix := range []string{"", "env_key='NEWAPI_API_KEY'", "env_key='TEST_EMPTY_KEY'"} {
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
	t.Setenv("NEWAPI_API_KEY", "fixture")
	t.Setenv("NEWAPI_BASE_URL", s.URL)
	path := filepath.Join(dir, "config.toml")
	for _, text := range []string{
		"[mcp_servers.newapi_video] # manual",
		"[mcp_servers.'newapi_video'.env]",
		"mcp_servers . newapi_video.command = 'manual'",
		"[mcp_servers]\nnewapi_video = {}",
		"mcp_servers = { other = {} }",
		" " + blockStart + "\n[mcp_servers.newapi_video]",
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
	original := bom + "args = [\"\"\"\r\n" + blockStart + "\r\n[mcp_servers.newapi_video]\r\n" + blockEnd + "\r\n\"\"\"]"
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
