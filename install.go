package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const usage = `Usage
  codex-video-mcp [command] [flags]
  Without arguments, run the stdio MCP server.

Commands
  install     Check the gateway and configure Codex
  uninstall   Remove the managed block, private configuration and cache
  version     Print the version
  help        Show this help

Flags
  --codex-home DIR   Codex directory for install or uninstall (CODEX_HOME or ~/.codex)
  --base-url URL     Gateway for install (defaults to CODEX_VIDEO_BASE_URL)
  --api-key-stdin    Read the installation key from standard input
  --yes              Reuse a found key without asking
  --no-prompt        Never prompt; exit 3 if a key is needed

Examples
  codex-video-mcp install --base-url https://api.example.com
  codex-video-mcp uninstall`

const appName = "codex-video-mcp"
const legacyApp = "newapi-video-mcp"

var keyRequired = errors.New("API key required")

type config struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
}

func configPath() (string, error) {
	return appConfigPath(appName)
}

func appConfigPath(name string) (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", errors.New("Cannot locate user configuration directory")
	}
	return filepath.Abs(filepath.Join(dir, name, "config.json"))
}

func runtimeConfig() (config, string, error) {
	env := func(prefix string) config {
		return config{os.Getenv(prefix + "BASE_URL"), os.Getenv(prefix + "API_KEY")}
	}
	if c := env("CODEX_VIDEO_"); c != (config{}) {
		return c, "CODEX_VIDEO_", nil
	}
	path := os.Getenv("CODEX_VIDEO_MCP_CONFIG")
	if path == "" {
		// Keep credentials paired so a new URL cannot inherit an unrelated key.
		if c := env("NEWAPI_"); c != (config{}) {
			return c, "NEWAPI_", nil
		}
		path = os.Getenv("NEWAPI_VIDEO_MCP_CONFIG")
	}
	explicit := path != ""
	if !explicit {
		var err error
		path, err = configPath()
		if err != nil {
			return config{}, "", err
		}
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if explicit {
			return config{}, "", errors.New("CODEX_VIDEO_MCP_CONFIG file missing. Run codex-video-mcp install again.")
		}
		return env("OPENAI_"), "OPENAI_", nil
	}
	var c config
	switch {
	case err != nil || json.Unmarshal(data, &c) != nil:
		return c, "", errors.New("Cannot read codex-video-mcp/config.json")
	case c.BaseURL == "":
		return c, "", errors.New("Missing base_url in config.json")
	case c.APIKey == "":
		return c, "", errors.New("Missing api_key in config.json")
	}
	return c, "", nil
}

type toolList struct {
	Result struct{ Tools []struct{ Name string } }
	Error  *struct{ Code any }
}

var safeCode = regexp.MustCompile("^[a-zA-Z0-9_.-]{1,80}$")

type probeFailure struct {
	error
	hint string
}

func probeError(status int, code any, key string) error {
	detail := ""
	if s, ok := code.(string); ok && safeCode.MatchString(s) && !strings.Contains(s, key) {
		detail = ", " + s
	} else if n, ok := code.(float64); ok {
		detail = fmt.Sprintf(", %g", n)
	}
	reason := "Gateway rejected tools/list"
	hint := "Check that the gateway supports video understanding."
	if status == 401 {
		reason = "Invalid API key"
		hint = "Check the key, or run again and enter it"
	} else if code == "video_no_channel" {
		reason = "Video channel is not enabled on this site"
		hint = "Ask the site admin to enable Video understanding on a CPR channel"
	} else if status == 404 {
		reason = "Video endpoint not found"
		hint = "This gateway has no video endpoints. New API needs video support; CPR needs 3.67+"
	}
	return probeFailure{fmt.Errorf("%s (HTTP %d%s)", reason, status, detail), hint}
}

func checkTools(cfg config) (string, error) {
	g := gatewayFor(cfg)
	var list toolList
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	status, data, err := g.postJSON(ctx, "/ps/mcp", object{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if err != nil {
		return "", probeFailure{err, "Check the address and your network"}
	}
	err = json.Unmarshal(data, &list)
	if list.Error != nil {
		return "", probeError(status, list.Error.Code, cfg.APIKey)
	}
	if status/100 != 2 {
		return "", probeError(status, nil, cfg.APIKey)
	}
	if err != nil {
		return "", fmt.Errorf("Invalid tools/list response (HTTP %d)", status)
	}
	available := make(map[string]bool)
	for _, tool := range list.Result.Tools {
		available[tool.Name] = true
	}
	if !available["video_understanding.video_view"] {
		return "", fmt.Errorf("Gateway tools/list did not include video_understanding.video_view (HTTP %d)", status)
	}
	if available["video_understanding.get_metadata"] {
		return "get_metadata, video_view", nil
	}
	return "video_view", nil
}

// Only interpret simple TOML tables and string assignments. Keep the original
// lines for rewriting so comments, line endings and unrelated values survive.
type codexFile struct {
	original, kept string
	target         string
	blockOffset    int
	mode           os.FileMode
	exists         bool
	providers      []codexProvider
	topURL         string
	legacy         legacyBlock
}

type codexProvider struct {
	name   string
	values map[string]string
}

const tomlKey = `(?:[\w-]+|"(?:[^"\\]|\\.)*"|'[^']*')`

var headerRE = regexp.MustCompile(`^\[\[?\s*(` + tomlKey + `(?:\s*\.\s*` + tomlKey + `)*)\s*\]\]?\s*(?:#.*)?$`)
var keyRE = regexp.MustCompile(tomlKey)
var assignmentRE = regexp.MustCompile(`^(\s*` + tomlKey + `(?:\s*\.\s*` + tomlKey + `)*)\s*=`)
var stringRE = regexp.MustCompile(`^\s*([\w-]+)\s*=\s*("(?:[^"\\]|\\.)*"|'[^']*')\s*(?:#.*)?$`)

const (
	blockStart  = "# >>> codex-video-mcp (managed) >>>"
	blockEnd    = "# <<< codex-video-mcp (managed) <<<"
	legacyStart = "# >>> newapi-video-mcp (managed) >>>"
	legacyEnd   = "# <<< newapi-video-mcp (managed) <<<"
	bom         = "\uFEFF"
)

func conflict(name string) error {
	return fmt.Errorf("Unmanaged %s configuration. Resolve it manually in config.toml and retry.", name)
}

var badMarkers = errors.New("Invalid managed block markers. Repair config.toml manually and retry.")

func tomlParts(s string) []string {
	parts := keyRE.FindAllString(s, -1)
	for i, p := range parts {
		switch p[0] {
		case '"':
			parts[i], _ = strconv.Unquote(p)
		case '\'':
			parts[i] = p[1 : len(p)-1]
		}
	}
	return parts
}

func snapshot(path string) (codexFile, error) {
	c := codexFile{mode: 0600, target: path, blockOffset: -1}
	_, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if parent, resolveErr := filepath.EvalSymlinks(filepath.Dir(path)); resolveErr == nil {
			c.target = filepath.Join(parent, filepath.Base(path))
		}
		return c, nil
	}
	c.target, err = filepath.EvalSymlinks(path)
	if err != nil {
		return c, errors.New("Cannot resolve Codex config.toml")
	}
	info, err := os.Stat(c.target)
	if err != nil || !info.Mode().IsRegular() {
		return c, errors.New("Cannot access Codex config.toml")
	}
	data, err := os.ReadFile(c.target)
	if err != nil {
		return c, errors.New("Cannot read Codex config.toml")
	}
	c.exists, c.mode, c.original = true, info.Mode().Perm(), string(data)
	return c, nil
}

// Track triple-quoted strings even inside arrays. Their contents may look
// exactly like installer markers, TOML tables or comments.
func multilineAfter(line, quote string) string {
	for i := 0; i < len(line); {
		ch := line[i]
		if quote == "" {
			if ch == '#' {
				break
			}
			if ch != '"' && ch != '\'' {
				i++
				continue
			}
			quote = line[i : i+1]
			if i+2 < len(line) && line[i+1] == ch && line[i+2] == ch {
				quote = line[i : i+3]
			}
			i += len(quote)
			continue
		}
		if quote[0] == '"' && ch == '\\' {
			i += 2
			continue
		}
		if strings.HasPrefix(line[i:], quote) {
			i += len(quote)
			if len(quote) == 3 {
				for i < len(line) && line[i] == ch {
					i++
				}
			}
			quote = ""
			continue
		}
		i++
	}
	if len(quote) == 3 {
		return quote
	}
	return ""
}

func videoServer(name string) bool {
	return name == "codex_video" || name == "newapi_video"
}

type legacyBlock struct {
	section         []string
	command, config string
}

// Recognize the inline environment emitted by the old installer. Leave
// unfamiliar values untrusted even when their table can safely be migrated.
var legacyHeader = regexp.MustCompile(`^\[\s*(` + tomlKey + `(?:\s*\.\s*` + tomlKey + `)*)\s*\]\s*(?:#.*)?$`)
var legacyInline = regexp.MustCompile(`^env\s*=\s*\{\s*(NEWAPI_VIDEO_MCP_CONFIG\s*=\s*(?:"(?:[^"\\]|\\.)*"|'[^']*'))\s*\}\s*(?:#.*)?$`)

func (b *legacyBlock) readLine(text string) error {
	if text == "" || strings.HasPrefix(text, "#") {
		return nil
	}
	if strings.HasPrefix(text, "[") {
		m := legacyHeader.FindStringSubmatch(text)
		if m == nil {
			return badMarkers
		}
		parts := tomlParts(m[1])
		if len(parts) < 2 || parts[0] != "mcp_servers" || parts[1] != "newapi_video" || (len(parts) == 2) != (b.section == nil) {
			return badMarkers
		}
		b.section = parts
		return nil
	}
	if b.section == nil || !assignmentRE.MatchString(text) {
		return badMarkers
	}
	root := len(b.section) == 2
	env := len(b.section) == 3 && b.section[2] == "env"
	if m := legacyInline.FindStringSubmatch(text); root && m != nil {
		text, env = m[1], true
	}
	if m := stringRE.FindStringSubmatch(text); m != nil {
		value := m[2][1 : len(m[2])-1]
		if m[2][0] == '"' {
			var err error
			value, err = strconv.Unquote(m[2])
			if err != nil {
				return badMarkers
			}
		}
		switch {
		case root && m[1] == "command":
			if b.command != "" {
				return badMarkers
			}
			b.command = value
		case env && m[1] == "NEWAPI_VIDEO_MCP_CONFIG":
			if b.config != "" {
				return badMarkers
			}
			b.config = value
		}
	}
	return nil
}

func readCodex(path string) (codexFile, error) {
	c, err := snapshot(path)
	if err != nil {
		return c, err
	}
	var kept strings.Builder
	body := strings.TrimPrefix(c.original, bom)
	if body != c.original {
		kept.WriteString(bom)
	}
	credentials := !strings.Contains(body, "\"\"\"") && !strings.Contains(body, "'''")
	var provider map[string]string
	var section []string
	seen := make(map[string]bool)
	var expectedEnd string
	var multiline string
	for line := range strings.SplitAfterSeq(body, "\n") {
		raw := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if multiline == "" {
			switch raw {
			case blockStart, legacyStart:
				if expectedEnd != "" || seen[raw] {
					return c, badMarkers
				}
				seen[raw] = true
				if c.blockOffset < 0 || raw == blockStart {
					c.blockOffset = kept.Len()
				}
				expectedEnd = blockEnd
				if raw == legacyStart {
					expectedEnd = legacyEnd
				}
				continue
			case blockEnd, legacyEnd:
				if expectedEnd != raw || raw == legacyEnd && c.legacy.section == nil {
					return c, badMarkers
				}
				expectedEnd = ""
				continue
			}
		}
		text := strings.TrimSpace(raw)
		continuation := multiline != ""
		if !credentials {
			multiline = multilineAfter(raw, multiline)
		}
		if expectedEnd != "" {
			if expectedEnd == legacyEnd && !continuation {
				if err := c.legacy.readLine(text); err != nil {
					return c, err
				}
			}
			continue
		}
		kept.WriteString(line)
		if continuation {
			continue
		}
		if m := headerRE.FindStringSubmatch(text); m != nil {
			section = tomlParts(m[1])
			provider = nil
			if len(section) >= 2 && section[0] == "mcp_servers" && videoServer(section[1]) {
				return c, conflict("mcp_servers." + section[1])
			}
			if credentials && len(section) == 2 && section[0] == "model_providers" {
				provider = map[string]string{}
				c.providers = append(c.providers, codexProvider{section[1], provider})
			}
			continue
		}
		if m := assignmentRE.FindStringSubmatch(text); m != nil {
			keys := append(section[:len(section):len(section)], tomlParts(m[1])...)
			if keys[0] == "mcp_servers" {
				if len(keys) == 1 {
					return c, conflict("mcp_servers")
				}
				if videoServer(keys[1]) {
					return c, conflict("mcp_servers." + keys[1])
				}
			}
		}
		if m := stringRE.FindStringSubmatch(text); m != nil {
			value := m[2][1 : len(m[2])-1]
			if m[2][0] == '"' {
				value, err = strconv.Unquote(m[2])
				if err != nil {
					value = ""
				}
			}
			if credentials && len(section) == 0 && m[1] == "openai_base_url" {
				c.topURL = value
			}
			if provider != nil {
				provider[m[1]] = value
			}
		}
	}
	if expectedEnd != "" {
		return c, badMarkers
	}
	c.kept = kept.String()
	return c, nil
}

func sameSite(a, b string) bool {
	a, b = siteRoot(a), siteRoot(b)
	if validateRoot(a) != nil || validateRoot(b) != nil {
		return false
	}
	first, _ := url.Parse(a)
	second, _ := url.Parse(b)
	return first.Scheme == second.Scheme && strings.EqualFold(first.Host, second.Host) && first.EscapedPath() == second.EscapedPath()
}

func installPrefix() string {
	if os.Getenv("CODEX_VIDEO_BASE_URL") != "" || os.Getenv("CODEX_VIDEO_API_KEY") != "" {
		return "CODEX_VIDEO_"
	}
	return "NEWAPI_"
}

func installBase() string {
	return os.Getenv(installPrefix() + "BASE_URL")
}

func (b legacyBlock) previousKey(root string) string {
	path, err := configPath()
	if err != nil {
		return ""
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return ""
	}
	old, err := appConfigPath(legacyApp)
	if err != nil || !b.defaultConfig(old) {
		return ""
	}
	var cfg config
	if data, err := os.ReadFile(old); err == nil && json.Unmarshal(data, &cfg) == nil && sameSite(cfg.BaseURL, root) {
		return cfg.APIKey
	}
	return ""
}

func (c codexFile) existingKey(root, home string) (string, string) {
	base := installBase()
	keyName := installPrefix() + "API_KEY"
	allowEnv := sameSite(base, root) || base == "" && os.Getenv("NEWAPI_BASE_URL") == ""
	if key := os.Getenv(keyName); allowEnv && key != "" {
		return key, keyName
	}
	if key := c.legacy.previousKey(root); key != "" {
		return key, "previous newapi-video-mcp config"
	}
	for _, provider := range c.providers {
		p := provider.values
		if !sameSite(p["base_url"], root) {
			continue
		}
		if key := p["experimental_bearer_token"]; key != "" {
			return key, provider.source(key, "experimental_bearer_token")
		}
		if (strings.EqualFold(p["env_key"], "CODEX_VIDEO_API_KEY") || strings.EqualFold(p["env_key"], "NEWAPI_API_KEY")) &&
			(!allowEnv || !strings.EqualFold(p["env_key"], keyName)) {
			continue
		}
		if key := os.Getenv(p["env_key"]); key != "" {
			return key, provider.source(key, "env_key")
		}
	}
	if sameSite(c.topURL, root) {
		var auth struct {
			Key string `json:"OPENAI_API_KEY"`
		}
		if b, err := os.ReadFile(filepath.Join(home, "auth.json")); err == nil && json.Unmarshal(b, &auth) == nil && auth.Key != "" {
			return auth.Key, "Codex auth.json"
		}
	}
	return "", ""
}

func (p codexProvider) source(key, field string) string {
	name := strings.ReplaceAll(p.name, key, "[redacted]")
	return fmt.Sprintf("Codex provider %q (%s)", name, field)
}

func readKey(r io.Reader) (string, error) {
	s, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && err != io.EOF {
		return "", errors.New("Cannot read API key")
	}
	key := strings.TrimSpace(s)
	if key == "" {
		return "", keyRequired
	}
	return key, nil
}

func promptKey(tty *os.File) (string, error) {
	stty := func(arg string) error {
		cmd := exec.Command("stty", arg)
		cmd.Stdin = tty
		return cmd.Run()
	}
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	defer signal.Stop(interrupt)
	if stty("-echo") != nil {
		return "", errors.New("Cannot disable terminal echo; use --api-key-stdin")
	}
	defer func() { stty("echo"); fmt.Fprintln(tty) }()
	fmt.Fprint(tty, "Paste your API key (New API token or CPR Client Key, input hidden): ")
	line := make(chan string, 1)
	go func() { s, _ := readKey(tty); line <- s }()
	select {
	case <-interrupt:
		return "", errors.New("Cancelled")
	case key := <-line:
		if key == "" {
			return "", keyRequired
		}
		return key, nil
	}
}

func chooseKey(c codexFile, home, root string, stdin, yes, noPrompt bool, in io.Reader, out io.Writer) (string, string, error) {
	if stdin {
		key, err := readKey(in)
		return key, "entered", err
	}
	key, source := c.existingKey(root, home)
	if noPrompt || yes && key != "" {
		if key == "" {
			return "", "", keyRequired
		}
		return key, "from " + source, nil
	}
	terminal := "/dev/tty"
	if runtime.GOOS == "windows" {
		terminal = "CONIN$"
	}
	tty, err := os.OpenFile(terminal, os.O_RDWR, 0)
	if err != nil {
		if key != "" {
			return key, "from " + source, nil
		}
		return "", "", keyRequired
	}
	defer tty.Close()
	if key != "" {
		label := strings.TrimSuffix(strings.TrimSuffix(source, " (env_key)"), " (experimental_bearer_token)")
		fmt.Fprintf(out, "  Use the API key from %s? [Y/n] ", label)
		answer, err := bufio.NewReader(tty).ReadString('\n')
		if err != nil {
			return "", "", errors.New("Confirmation cancelled")
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "", "y", "yes":
			return key, "from " + source, nil
		case "n", "no":
		default:
			return "", "", errors.New("Confirmation cancelled")
		}
	}
	if runtime.GOOS == "windows" {
		return "", "", keyRequired
	}
	key, err = promptKey(tty)
	return key, "entered", err
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".codex-video-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func backupCodex(path string, c codexFile) (string, error) {
	for stamp := time.Now(); ; stamp = stamp.Add(time.Second) {
		name := path + ".bak-codex-video-" + stamp.Format("20060102-150405")
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err = f.WriteString(c.original); err == nil {
			err = f.Chmod(0600)
		}
		closeErr := f.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			os.Remove(name)
			return "", err
		}
		return name, nil
	}
}

func serverTable(exe, configFile string) string {
	// JSON string escapes for paths are also valid in TOML basic strings.
	quoted, _ := json.Marshal(exe)
	cfg, _ := json.Marshal(configFile)
	return blockStart + "\n[mcp_servers.codex_video]\ncommand = " + string(quoted) + "\ntool_timeout_sec = 900\n" +
		// Declare both tools on every turn instead of hiding them behind tool
		// search or Code Mode, so the model calls them directly.
		"omit_tools_from = [\"deferred\", \"code_mode\"]\n" +
		"env = { CODEX_VIDEO_MCP_CONFIG = " + string(cfg) + " }\n" + blockEnd + "\n"
}

func (c codexFile) installed(exe, configFile string) string {
	nl := "\n"
	if strings.Contains(c.original, "\r\n") {
		nl = "\r\n"
	}
	block := strings.ReplaceAll(serverTable(exe, configFile), "\n", nl)
	if i := c.blockOffset; i >= 0 {
		return c.kept[:i] + block + c.kept[i:]
	}
	text := c.kept
	if text != "" && text != bom && !strings.HasSuffix(text, "\n") {
		text += nl
	}
	return text + block
}

func (c codexFile) rewrite(path, text string) (string, error) {
	current, err := snapshot(path)
	if err != nil || current.target != c.target || current.exists != c.exists || current.mode != c.mode || current.original != c.original {
		return "", errors.New("Codex config.toml changed. Retry the command.")
	}
	path = c.target
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	var backup string
	if c.exists {
		backup, err = backupCodex(path, c)
		if err != nil {
			return "", err
		}
	}
	return backup, atomicWrite(path, []byte(text), c.mode)
}

func (c codexFile) rollback(backup, installed string) error {
	current, err := snapshot(c.target)
	if err != nil || current.target != c.target || !current.exists || current.original != installed {
		return errors.New("Codex configuration changed again; check it manually")
	}
	if !c.exists {
		return os.Remove(c.target)
	}
	data, err := os.ReadFile(backup)
	if err != nil || string(data) != c.original {
		return errors.New("Cannot verify Codex backup")
	}
	return atomicWrite(c.target, data, c.mode)
}

func checkConfigDir(path string) error {
	dir := filepath.Dir(path)
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return errors.New("Expected a private configuration directory without links")
	}
	old, err := appConfigPath(legacyApp)
	if err != nil {
		return err
	}
	if previous, err := os.Lstat(filepath.Dir(old)); err == nil && os.SameFile(info, previous) {
		return errors.New("New and previous configuration directories must be distinct")
	}
	return nil
}

func savePrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if filepath.Base(dir) == appName {
		if err := checkConfigDir(path); err != nil {
			return err
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0700); err != nil {
			return err
		}
	}
	return atomicWrite(path, data, 0600)
}

func removePrivateFile(path string) error {
	dir := filepath.Dir(path)
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return errors.New("Cannot safely clean private directory")
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = os.Remove(dir) // Leave directories containing other files intact.
	return nil
}

func regularOrAbsent(path string) bool {
	info, err := os.Lstat(filepath.Dir(path))
	if os.IsNotExist(err) {
		return true
	}
	if err != nil || !info.IsDir() {
		return false
	}
	info, err = os.Lstat(path)
	return os.IsNotExist(err) || err == nil && info.Mode().IsRegular()
}

func (b legacyBlock) defaultConfig(path string) bool {
	return b.config == path && regularOrAbsent(path)
}

func (b legacyBlock) cleanup() error {
	path, err := appConfigPath(legacyApp)
	if err != nil {
		return err
	}
	dir, err := cacheDir()
	if err != nil {
		return err
	}
	cache := filepath.Join(dir, legacyApp, "uploads.json")
	if !b.defaultConfig(path) || !regularOrAbsent(cache) {
		if b.section == nil {
			_, cfgErr := os.Lstat(path)
			_, cacheErr := os.Lstat(cache)
			if os.IsNotExist(cfgErr) && os.IsNotExist(cacheErr) {
				return nil
			}
		}
		return errors.New("Check previous configuration and cache manually")
	}
	return errors.Join(removePrivateFile(path), removePrivateFile(cache))
}

func legacyBinary() string {
	if runtime.GOOS == "windows" {
		if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
			return filepath.Join(dir, "Programs", legacyApp, legacyApp+".exe")
		}
	} else if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "bin", legacyApp)
	}
	return ""
}

func (b legacyBlock) handleBinary(exe string, remove bool, out io.Writer) {
	old := legacyBinary()
	if old == "" || old == exe {
		return
	}
	if _, err := os.Lstat(old); os.IsNotExist(err) {
		if b.command != "" && b.command != old {
			newUI(out).note("Review the previous custom binary manually.")
		}
		return
	}
	if remove && b.command == old && regularOrAbsent(old) &&
		(runtime.GOOS == "windows" || filepath.Dir(exe) == filepath.Dir(old)) {
		if os.Remove(old) == nil {
			return
		}
	}
	newUI(out).note("Check the previous binary manually: " + displayPath(old))
}

func configureCLI(action string, args []string, in io.Reader, out, errOut io.Writer) (result error) {
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	home := fs.String("codex-home", os.Getenv("CODEX_HOME"), "")
	var base string
	var stdin, removeBinary bool
	var opts struct{ yes, noPrompt bool }
	fs.BoolVar(&opts.yes, "yes", false, "")
	fs.BoolVar(&opts.noPrompt, "no-prompt", false, "")
	if action == "install" {
		fs.StringVar(&base, "base-url", installBase(), "")
		fs.BoolVar(&stdin, "api-key-stdin", false, "")
		fs.BoolVar(&removeBinary, "remove-legacy-binary", false, "")
	}
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(out, usage)
			return nil
		}
		fmt.Fprintln(errOut, usage)
		return errors.New(usage)
	}
	ui := newUI(out)
	failure := newUI(errOut)
	step := "Codex"
	// PowerShell retries with hidden input when automatic lookup exits 3.
	lookup := runtime.GOOS == "windows" && opts.noPrompt && !stdin && cmp.Or(os.Getenv("CODEX_VIDEO_MCP_PS_LOOKUP"), os.Getenv("NEWAPI_VIDEO_MCP_PS_LOOKUP")) == "1"
	if !lookup {
		ui.title()
	}
	defer func() {
		if result == nil || lookup && errors.Is(result, keyRequired) {
			return
		}
		if lookup {
			ui.title()
		}
		failure.step("✗", step, result.Error())
		if probe, ok := result.(probeFailure); ok {
			failure.note("    " + probe.hint)
		}
	}()
	if *home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		*home = filepath.Join(dir, ".codex")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return err
	}
	path, err := configPath()
	if err != nil {
		return err
	}
	toml := filepath.Join(*home, "config.toml")
	c, err := readCodex(toml)
	if err != nil {
		return err
	}
	if action == "uninstall" {
		if c.blockOffset >= 0 {
			backup, err := c.rewrite(toml, c.kept)
			if err != nil {
				return err
			}
			ui.step("✓", step, "Removed managed block from "+codexDetail(c.target, backup))
		} else {
			ui.step("✓", step, "No managed block found")
		}
		step = "Key file"
		if err = removePrivateFile(path); err != nil {
			return err
		}
		ui.step("✓", step, "Deleted or already absent: "+displayPath(path))
		step = "Cache"
		dir, err := cacheDir()
		if err != nil {
			return err
		}
		if err = removePrivateFile(filepath.Join(dir, appName, "uploads.json")); err != nil {
			return err
		}
		if c.legacy.cleanup() != nil {
			failure.note("Check previous configuration and cache manually.")
		}
		ui.step("✓", step, "Cleared "+displayPath(filepath.Join(dir, appName)))
		fmt.Fprintln(out)
		ui.note("Remove the binary: " + removeCommand(exe))
		return nil
	}
	step = "Key file"
	if err := checkConfigDir(path); err != nil {
		return err
	}
	old, err := appConfigPath(legacyApp)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(old); (c.legacy.section != nil || !os.IsNotExist(err)) && !c.legacy.defaultConfig(old) {
		failure.note("Previous configuration was not verified. Migrate it manually.")
	}
	step = "Gateway"
	root := siteRoot(base)
	if root == "" {
		return errors.New("Provide --base-url or CODEX_VIDEO_BASE_URL")
	}
	if err := validateRoot(root); err != nil {
		return err
	}
	step = "API key"
	// sameSite normalizes both inputs once, so pass the original URL here.
	key, source, err := chooseKey(c, *home, base, stdin, opts.yes, opts.noPrompt, in, out)
	if err != nil {
		return err
	}
	if lookup {
		ui.title()
		lookup = false
	}
	ui.step("✓", "Gateway", strings.ReplaceAll(root, key, "[redacted]"))
	ui.step("✓", step, source)
	step = "Video tools"
	cfg := config{root, key}
	clear := ui.checking()
	names, err := checkTools(cfg)
	clear()
	if err != nil {
		return err
	}
	ui.step("✓", step, names+" available")
	step = "Key stored"
	data, err := json.Marshal(cfg)
	if err != nil {
		return errors.New("Cannot encode configuration")
	}
	// Keep the previous private file in place until the Codex write succeeds.
	text := c.installed(exe, path)
	step = "Codex"
	if err := checkConfigDir(path); err != nil {
		return err
	}
	backup, err := c.rewrite(toml, text)
	if err != nil {
		return err
	}
	ui.step("✓", step, codexDetail(c.target, backup))
	step = "Key stored"
	if err = savePrivate(path, data); err != nil {
		if restoreErr := c.rollback(backup, text); restoreErr != nil {
			return fmt.Errorf("Cannot save private configuration (%w). Codex rollback failed: %v", err, restoreErr)
		}
		return fmt.Errorf("Cannot save private configuration (%w). Codex configuration restored.", err)
	}
	detail := displayPath(path)
	if runtime.GOOS != "windows" {
		detail += " (0600)"
	}
	ui.step("✓", step, detail)
	if c.legacy.cleanup() != nil {
		failure.note("Warning: check previous configuration and cache manually.")
	}
	c.legacy.handleBinary(exe, removeBinary, out)
	ui.ready()
	return nil
}
