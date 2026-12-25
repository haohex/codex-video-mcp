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

const usage = `用法
  codex-video-mcp [命令] [选项]
  不带参数时，通过标准输入和输出运行 MCP 服务。

命令
  install     检查网关并配置 Codex
  uninstall   移除托管配置、密钥文件和上传缓存
  version     显示版本号
  help        显示帮助

选项
  --codex-home DIR   安装或卸载时使用的 Codex 目录（默认取 CODEX_HOME 或 ~/.codex）
  --base-url URL     安装时使用的网关地址（默认取 CODEX_VIDEO_BASE_URL）
  --api-key-stdin    从标准输入读取密钥
  --yes              直接复用找到的密钥，跳过确认
  --no-prompt        禁用交互提示，缺少密钥时返回退出码 3

示例
  codex-video-mcp install --base-url https://api.example.com
  codex-video-mcp uninstall`

const appName = "codex-video-mcp"
const legacyApp = "newapi-video-mcp"

var keyRequired = errors.New("缺少密钥。请设置 CODEX_VIDEO_API_KEY 或重新安装并输入密钥")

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
	reason := "网关拒绝了 tools/list 请求"
	hint := "请确认网关支持视频理解。"
	if status == 401 {
		reason = "密钥无效"
		hint = "请核对密钥，或重新运行安装命令并输入密钥。"
	} else if code == "video_no_channel" {
		reason = "站点未开启视频渠道"
		hint = "请联系站点管理员，在 CPR 渠道开启视频理解。"
	} else if status == 404 {
		reason = "未找到视频接口"
		hint = "请确认 New API 站点提供视频接口，或使用 CPR 3.67 及以上版本。"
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
		return "", probeFailure{errors.New("请求网关失败"), "请检查网关地址和网络连接。"}
	}
	err = json.Unmarshal(data, &list)
	if list.Error != nil {
		return "", probeError(status, list.Error.Code, cfg.APIKey)
	}
	if status/100 != 2 {
		return "", probeError(status, nil, cfg.APIKey)
	}
	if err != nil {
		return "", fmt.Errorf("网关返回的 tools/list 响应格式无效 (HTTP %d)", status)
	}
	available := make(map[string]bool)
	for _, tool := range list.Result.Tools {
		available[tool.Name] = true
	}
	if !available["video_understanding.video_view"] {
		return "", fmt.Errorf("网关工具列表缺少 video_understanding.video_view (HTTP %d)", status)
	}
	if available["video_understanding.get_metadata"] {
		return "get_metadata、video_view", nil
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
	return fmt.Errorf("托管块外已有 %s 配置，请手动处理 config.toml 中的冲突后重试", name)
}

var badMarkers = errors.New("托管块标记或内容异常，请手动检查 config.toml 后重试")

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
		return c, errors.New("无法解析 Codex 配置文件 config.toml 的路径")
	}
	info, err := os.Stat(c.target)
	if err != nil || !info.Mode().IsRegular() {
		return c, errors.New("无法访问 Codex 配置文件 config.toml")
	}
	data, err := os.ReadFile(c.target)
	if err != nil {
		return c, errors.New("无法读取 Codex 配置文件 config.toml")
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
		return key, "旧版配置"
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
	name := strings.ReplaceAll(p.name, key, "[已隐藏]")
	return fmt.Sprintf("Codex 提供方 %q（%s）", name, field)
}

func readKey(r io.Reader) (string, error) {
	s, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && err != io.EOF {
		return "", errors.New("无法读取密钥")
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
		return "", errors.New("无法隐藏终端输入，请使用 --api-key-stdin")
	}
	defer func() { stty("echo"); fmt.Fprintln(tty) }()
	fmt.Fprint(tty, "请输入 New API 令牌或 CPR Client Key（输入不显示）：")
	line := make(chan string, 1)
	go func() { s, _ := readKey(tty); line <- s }()
	select {
	case <-interrupt:
		return "", errors.New("已取消输入")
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
		return key, "手动输入", err
	}
	key, source := c.existingKey(root, home)
	if noPrompt || yes && key != "" {
		if key == "" {
			return "", "", keyRequired
		}
		return key, "来自 " + source, nil
	}
	terminal := "/dev/tty"
	if runtime.GOOS == "windows" {
		terminal = "CONIN$"
	}
	tty, err := os.OpenFile(terminal, os.O_RDWR, 0)
	if err != nil {
		if key != "" {
			return key, "来自 " + source, nil
		}
		return "", "", keyRequired
	}
	defer tty.Close()
	if key != "" {
		label := strings.TrimSuffix(strings.TrimSuffix(source, "（env_key）"), "（experimental_bearer_token）")
		fmt.Fprintf(out, "  是否使用来自 %s 的密钥？ [Y/n] ", label)
		answer, err := bufio.NewReader(tty).ReadString('\n')
		if err != nil {
			return "", "", errors.New("已取消确认")
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "", "y", "yes":
			return key, "来自 " + source, nil
		case "n", "no":
		default:
			return "", "", errors.New("已取消确认")
		}
	}
	if runtime.GOOS == "windows" {
		return "", "", keyRequired
	}
	key, err = promptKey(tty)
	return key, "手动输入", err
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
		return "", errors.New("Codex 配置文件 config.toml 已更改，请重试")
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
		return errors.New("Codex 配置再次发生变化，请手动检查")
	}
	if !c.exists {
		return os.Remove(c.target)
	}
	data, err := os.ReadFile(backup)
	if err != nil || string(data) != c.original {
		return errors.New("无法验证 Codex 配置备份")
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
		return errors.New("无法安全访问配置目录，请确认它是普通目录且不是链接")
	}
	old, err := appConfigPath(legacyApp)
	if err != nil {
		return err
	}
	if previous, err := os.Lstat(filepath.Dir(old)); err == nil && os.SameFile(info, previous) {
		return errors.New("新旧配置目录不能指向同一位置")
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
		return errors.New("无法安全清理目录，请检查目录类型和权限")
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
		return errors.New("请手动检查旧配置和上传缓存")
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
			newUI(out).note("请手动检查自定义目录中的旧程序。")
		}
		return
	}
	if remove && b.command == old && regularOrAbsent(old) &&
		(runtime.GOOS == "windows" || filepath.Dir(exe) == filepath.Dir(old)) {
		if os.Remove(old) == nil {
			return
		}
	}
	newUI(out).note("请手动检查旧程序：" + displayPath(old))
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
	step := "Codex 配置"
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
		failure.step("✗", step, installError(result))
		if probe, ok := result.(probeFailure); ok {
			failure.note("    " + probe.hint)
		}
	}()
	if *home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			return errors.New("无法定位用户主目录，请指定 --codex-home")
		}
		*home = filepath.Join(dir, ".codex")
	}
	exe, err := os.Executable()
	if err != nil {
		return errors.New("无法定位当前程序")
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return errors.New("无法解析程序路径，请检查符号链接")
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return errors.New("无法获取程序的绝对路径")
	}
	path, err := configPath()
	if err != nil {
		return errors.New("无法定位用户配置目录")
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
			ui.step("✓", step, "已移除托管块："+codexDetail(c.target, backup))
		} else {
			ui.step("✓", step, "未找到托管块")
		}
		step = "密钥文件"
		if err = removePrivateFile(path); err != nil {
			return err
		}
		ui.step("✓", step, "已删除或不存在："+displayPath(path))
		step = "上传缓存"
		dir, err := cacheDir()
		if err != nil {
			return errors.New("无法定位上传缓存目录")
		}
		if err = removePrivateFile(filepath.Join(dir, appName, "uploads.json")); err != nil {
			return err
		}
		if c.legacy.cleanup() != nil {
			failure.note("请手动检查旧配置和上传缓存。")
		}
		ui.step("✓", step, "已清理："+displayPath(filepath.Join(dir, appName)))
		fmt.Fprintln(out)
		ui.note("卸载完成。请重启 Codex，并手动删除程序：" + removeCommand(exe))
		return nil
	}
	step = "密钥文件"
	if err := checkConfigDir(path); err != nil {
		return err
	}
	old, err := appConfigPath(legacyApp)
	if err != nil {
		return errors.New("无法定位旧版配置目录")
	}
	if _, err := os.Lstat(old); (c.legacy.section != nil || !os.IsNotExist(err)) && !c.legacy.defaultConfig(old) {
		failure.note("无法验证旧配置，请手动迁移。")
	}
	step = "网关"
	root := siteRoot(base)
	if root == "" {
		return errors.New("请用 --base-url 或 CODEX_VIDEO_BASE_URL 指定网关地址")
	}
	if err := validateRoot(root); err != nil {
		return errors.New("网关地址无效。请检查地址格式，除本机回环地址外必须使用 HTTPS")
	}
	step = "密钥"
	// sameSite normalizes both inputs once, so pass the original URL here.
	key, source, err := chooseKey(c, *home, base, stdin, opts.yes, opts.noPrompt, in, out)
	if err != nil {
		return err
	}
	if lookup {
		ui.title()
		lookup = false
	}
	ui.step("✓", "网关", strings.ReplaceAll(root, key, "[已隐藏]"))
	ui.step("✓", step, source)
	step = "视频工具"
	cfg := config{root, key}
	clear := ui.checking()
	names, err := checkTools(cfg)
	clear()
	if err != nil {
		return err
	}
	ui.step("✓", step, names+" 可用")
	step = "保存密钥"
	data, err := json.Marshal(cfg)
	if err != nil {
		return errors.New("无法编码配置")
	}
	// Keep the previous private file in place until the Codex write succeeds.
	text := c.installed(exe, path)
	step = "Codex 配置"
	if err := checkConfigDir(path); err != nil {
		return err
	}
	backup, err := c.rewrite(toml, text)
	if err != nil {
		return err
	}
	ui.step("✓", step, codexDetail(c.target, backup))
	step = "保存密钥"
	if err = savePrivate(path, data); err != nil {
		if restoreErr := c.rollback(backup, text); restoreErr != nil {
			return fmt.Errorf("无法保存密钥配置（%s），恢复 Codex 配置失败：%s", installError(err), installError(restoreErr))
		}
		return fmt.Errorf("无法保存密钥配置（%s），已恢复 Codex 配置", installError(err))
	}
	detail := displayPath(path)
	if runtime.GOOS != "windows" {
		detail += "（权限 0600）"
	}
	ui.step("✓", step, detail)
	if c.legacy.cleanup() != nil {
		failure.note("警告：请手动检查旧配置和上传缓存。")
	}
	c.legacy.handleBinary(exe, removeBinary, out)
	ui.ready()
	return nil
}
