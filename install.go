package main

import (
	"bufio"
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

const usage = `Usage: newapi-video-mcp [version | help]
       newapi-video-mcp install [--base-url URL] [--api-key-stdin] [--codex-home DIR] [--yes] [--no-prompt]
       newapi-video-mcp uninstall [--codex-home DIR]
Without arguments, run the stdio MCP server.
Use NEWAPI_BASE_URL if --base-url is omitted. --no-prompt exits 3 when a key is needed.`

const appName = "newapi-video-mcp"

var keyRequired = errors.New("API key required")

type config struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
}

func configPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", errors.New("Cannot locate user configuration directory")
	}
	return filepath.Abs(filepath.Join(dir, appName, "config.json"))
}

func runtimeConfig() (config, string, error) {
	env := func(prefix string) config {
		return config{os.Getenv(prefix + "BASE_URL"), os.Getenv(prefix + "API_KEY")}
	}
	if c := env("NEWAPI_"); c != (config{}) {
		return c, "NEWAPI_", nil
	}
	path := os.Getenv("NEWAPI_VIDEO_MCP_CONFIG")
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
			return config{}, "", errors.New("NEWAPI_VIDEO_MCP_CONFIG file missing. Run newapi-video-mcp install again.")
		}
		return env("OPENAI_"), "OPENAI_", nil
	}
	var c config
	switch {
	case err != nil || json.Unmarshal(data, &c) != nil:
		return c, "", errors.New("Cannot read newapi-video-mcp/config.json")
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

func probeError(status int, code any, key string) error {
	detail := ""
	if s, ok := code.(string); ok && safeCode.MatchString(s) && !strings.Contains(s, key) {
		detail = ", " + s
	} else if n, ok := code.(float64); ok {
		detail = fmt.Sprintf(", %g", n)
	}
	reason := "Gateway rejected tools/list"
	if status == 401 {
		reason = "Invalid API key"
	} else if code == "video_no_channel" {
		reason = "Video channel is not enabled on this site"
	} else if status == 404 {
		reason = "This gateway has no video endpoints (needs New API with video understanding, or Codex Proxy RS 3.67 or later)"
	}
	return fmt.Errorf("%s (HTTP %d%s)", reason, status, detail)
}

func checkTools(cfg config) error {
	g := gatewayFor(cfg)
	var list toolList
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	status, data, err := g.postJSON(ctx, "/ps/mcp", object{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if err != nil {
		return err
	}
	err = json.Unmarshal(data, &list)
	if list.Error != nil {
		return probeError(status, list.Error.Code, cfg.APIKey)
	}
	if status/100 != 2 {
		return probeError(status, nil, cfg.APIKey)
	}
	if err != nil {
		return fmt.Errorf("Invalid tools/list response (HTTP %d)", status)
	}
	for _, tool := range list.Result.Tools {
		if tool.Name == "video_understanding.video_view" {
			return nil
		}
	}
	return fmt.Errorf("Gateway tools/list did not include video_understanding.video_view (HTTP %d)", status)
}

// Only interpret simple TOML tables and string assignments. Keep the original
// lines for rewriting so comments, line endings and unrelated values survive.
type codexFile struct {
	original, kept string
	target         string
	blockOffset    int
	mode           os.FileMode
	exists         bool
	providers      []map[string]string
	topURL         string
}

const tomlKey = `(?:[\w-]+|"(?:[^"\\]|\\.)*"|'[^']*')`

var headerRE = regexp.MustCompile(`^\[\[?\s*(` + tomlKey + `(?:\s*\.\s*` + tomlKey + `)*)\s*\]\]?\s*(?:#.*)?$`)
var keyRE = regexp.MustCompile(tomlKey)
var assignmentRE = regexp.MustCompile(`^(\s*` + tomlKey + `(?:\s*\.\s*` + tomlKey + `)*)\s*=`)
var stringRE = regexp.MustCompile(`^\s*([\w-]+)\s*=\s*("(?:[^"\\]|\\.)*"|'[^']*')\s*(?:#.*)?$`)

const (
	blockStart = "# >>> newapi-video-mcp (managed) >>>"
	blockEnd   = "# <<< newapi-video-mcp (managed) <<<"
	bom        = "\uFEFF"
)

var conflict = errors.New("Unmanaged newapi_video or conflicting mcp_servers configuration. Resolve it manually in config.toml and retry.")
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
	inside := false
	var multiline string
	for line := range strings.SplitAfterSeq(body, "\n") {
		raw := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if multiline == "" {
			switch raw {
			case blockStart:
				if c.blockOffset >= 0 {
					return c, badMarkers
				}
				c.blockOffset = kept.Len()
				inside = true
				continue
			case blockEnd:
				if !inside {
					return c, badMarkers
				}
				inside = false
				continue
			}
		}
		if inside {
			continue
		}
		kept.WriteString(line)
		text := strings.TrimSpace(raw)
		continuation := multiline != ""
		if !credentials {
			multiline = multilineAfter(raw, multiline)
		}
		if continuation {
			continue
		}
		if m := headerRE.FindStringSubmatch(text); m != nil {
			section = tomlParts(m[1])
			provider = nil
			if len(section) >= 2 && section[0] == "mcp_servers" && section[1] == "newapi_video" {
				return c, conflict
			}
			if credentials && len(section) == 2 && section[0] == "model_providers" {
				provider = map[string]string{}
				c.providers = append(c.providers, provider)
			}
			continue
		}
		if m := assignmentRE.FindStringSubmatch(text); m != nil {
			keys := append(section[:len(section):len(section)], tomlParts(m[1])...)
			if keys[0] == "mcp_servers" && (len(keys) == 1 || keys[1] == "newapi_video") {
				return c, conflict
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
	if inside {
		return c, badMarkers
	}
	c.kept = kept.String()
	return c, nil
}

func sameSite(a, b string) bool {
	first, err := url.Parse(siteRoot(a))
	if err != nil || first.Host == "" || first.User != nil {
		return false
	}
	second, err := url.Parse(siteRoot(b))
	return err == nil && strings.EqualFold(first.Scheme, second.Scheme) && strings.EqualFold(first.Host, second.Host)
}

func (c codexFile) existingKey(root, home string) (string, string) {
	base := os.Getenv("NEWAPI_BASE_URL")
	allowEnv := base == "" || sameSite(base, root)
	if key := os.Getenv("NEWAPI_API_KEY"); allowEnv && key != "" {
		return key, "NEWAPI_API_KEY"
	}
	for _, p := range c.providers {
		if !sameSite(p["base_url"], root) {
			continue
		}
		if key := p["experimental_bearer_token"]; key != "" {
			return key, "Codex model provider (experimental_bearer_token)"
		}
		if !allowEnv && strings.EqualFold(p["env_key"], "NEWAPI_API_KEY") {
			continue
		}
		if key := os.Getenv(p["env_key"]); key != "" {
			return key, "Codex model provider (env_key)"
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
	fmt.Fprint(tty, "API key (New API token or CPR Client Key): ")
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

func chooseKey(c codexFile, home, root string, stdin, yes, noPrompt bool, in io.Reader, out io.Writer) (string, error) {
	if stdin {
		return readKey(in)
	}
	key, source := c.existingKey(root, home)
	if key != "" {
		fmt.Fprintln(out, "Using the API key from "+source)
	}
	if noPrompt || yes && key != "" {
		if key == "" {
			return "", keyRequired
		}
		return key, nil
	}
	terminal := "/dev/tty"
	if runtime.GOOS == "windows" {
		terminal = "CONIN$"
	}
	tty, err := os.OpenFile(terminal, os.O_RDWR, 0)
	if err != nil {
		if key != "" {
			return key, nil
		}
		return "", keyRequired
	}
	defer tty.Close()
	if key != "" {
		fmt.Fprintf(out, "Use this key for %s? [Y/n] ", root)
		answer, err := bufio.NewReader(tty).ReadString('\n')
		if err != nil {
			return "", errors.New("Confirmation cancelled")
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "", "y", "yes":
			return key, nil
		case "n", "no":
		default:
			return "", errors.New("Confirmation cancelled")
		}
	}
	if runtime.GOOS == "windows" {
		return "", keyRequired
	}
	return promptKey(tty)
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".newapi-video-*")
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
		name := path + ".bak-newapi-video-" + stamp.Format("20060102-150405")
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
	return blockStart + "\n[mcp_servers.newapi_video]\ncommand = " + string(quoted) + "\ntool_timeout_sec = 900\nenv = { NEWAPI_VIDEO_MCP_CONFIG = " + string(cfg) + " }\n" + blockEnd + "\n"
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

func (c codexFile) rewrite(path, text string, out io.Writer) (string, error) {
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
		fmt.Fprintln(out, "Codex backup:", backup)
	} else {
		fmt.Fprintln(out, "Creating Codex configuration:", path)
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

func savePrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0700); err != nil {
			return err
		}
	}
	return atomicWrite(path, data, 0600)
}

func configure(action string, args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	home := fs.String("codex-home", os.Getenv("CODEX_HOME"), "")
	var base string
	var stdin, yes, noPrompt bool
	if action == "install" {
		fs.StringVar(&base, "base-url", os.Getenv("NEWAPI_BASE_URL"), "")
		fs.BoolVar(&stdin, "api-key-stdin", false, "")
		fs.BoolVar(&yes, "yes", false, "")
		fs.BoolVar(&noPrompt, "no-prompt", false, "")
	}
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(out, usage)
			return nil
		}
		return errors.New(usage)
	}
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
			if _, err = c.rewrite(toml, c.kept, out); err != nil {
				return err
			}
		}
		if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		dir, err := cacheDir()
		if err != nil {
			return err
		}
		if err = os.RemoveAll(filepath.Join(dir, appName)); err != nil {
			return err
		}
		fmt.Fprintln(out, "Uninstalled. Remove the binary manually:", exe)
		return nil
	}
	root := siteRoot(base)
	if root == "" {
		return errors.New("Provide --base-url or NEWAPI_BASE_URL")
	}
	if err := validateRoot(root); err != nil {
		return err
	}
	key, err := chooseKey(c, *home, root, stdin, yes, noPrompt, in, out)
	if err != nil {
		return err
	}
	cfg := config{root, key}
	if err = checkTools(cfg); err != nil {
		return err
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return errors.New("Cannot encode configuration")
	}
	// Keep the previous private file in place until the Codex write succeeds.
	text := c.installed(exe, path)
	backup, err := c.rewrite(toml, text, out)
	if err != nil {
		return err
	}
	if err = savePrivate(path, data); err != nil {
		if restoreErr := c.rollback(backup, text); restoreErr != nil {
			return fmt.Errorf("Cannot save private configuration (%w). Codex rollback failed: %v", err, restoreErr)
		}
		return fmt.Errorf("Cannot save private configuration (%w). Codex configuration restored.", err)
	}
	fmt.Fprintln(out, "Binary:", exe)
	fmt.Fprintln(out, "Configuration:", path)
	fmt.Fprintln(out, "Restart Codex to load the video tools.")
	return nil
}
