package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type installUI struct {
	out   io.Writer
	color bool
}

func newUI(out io.Writer) installUI {
	u := installUI{out: out}
	f, ok := out.(*os.File)
	if !ok || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return u
	}
	if runtime.GOOS == "windows" && os.Getenv("WT_SESSION") == "" && os.Getenv("TERM_PROGRAM") == "" {
		return u
	}
	info, err := f.Stat()
	u.color = err == nil && info.Mode()&os.ModeCharDevice != 0
	return u
}

func (u installUI) paint(code, text string) string {
	if !u.color {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (u installUI) title() {
	fmt.Fprintln(u.out, "  "+u.paint("1;36", appName+" "+version))
	u.note("在 Codex 中使用 OpenAI 官方视频理解")
	fmt.Fprintln(u.out)
}

func (u installUI) note(text string) {
	fmt.Fprintln(u.out, "  "+u.paint("90", text))
}

func (u installUI) mark(symbol string) string {
	if !u.color {
		return map[string]string{"✓": "[ok]", "✗": "[x]", "›": "[..]", "!": "[!]"}[symbol]
	}
	return u.paint(map[string]string{"✓": "32", "✗": "31", "›": "36", "!": "33"}[symbol], symbol)
}

func (u installUI) step(symbol, label, detail string) {
	// Step labels contain only ASCII and Chinese characters.
	width := 12
	for _, r := range label {
		if r > 127 {
			width--
		}
	}
	fmt.Fprintf(u.out, "  %s %-*s %s\n", u.mark(symbol), width, label, detail)
}

func installError(err error) string {
	switch e := err.(type) {
	case *os.PathError:
		if errors.Is(e, os.ErrPermission) {
			return "权限不足，请检查文件或目录权限：" + displayPath(e.Path)
		}
		return "文件操作失败，请检查路径和可用空间：" + displayPath(e.Path)
	case *os.LinkError:
		return "无法替换文件，请检查权限和文件占用情况：" + displayPath(e.New)
	default:
		return err.Error()
	}
}

func (u installUI) checking() func() {
	if !u.color {
		return func() {}
	}
	fmt.Fprintf(u.out, "  %s 正在检查网关…", u.mark("›"))
	return func() { fmt.Fprint(u.out, "\r\x1b[2K") }
}

func (u installUI) ready() {
	fmt.Fprint(u.out, "\n  "+u.paint("1;32", "安装完成。")+"重启 Codex 后，直接问它本地视频的问题：\n\n")
	for _, line := range []string{"总结 /path/to/clip.mp4", "~/Videos/demo.mov 第 10 到 20 秒发生了什么？声音是什么？"} {
		fmt.Fprintf(u.out, "    %s %s\n", u.mark("›"), u.paint("1", line))
	}
	fmt.Fprintln(u.out)
	u.note("听声音需要支持音频输入的模型（例如 gpt-6.3-astra）。")
	u.note("卸载：" + appName + " uninstall")
}

func displayPath(path string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	// Config paths are resolved through symlinks; match either form of home.
	homes := []string{home}
	if real, err := filepath.EvalSymlinks(home); err == nil && real != home {
		homes = append(homes, real)
	}
	for _, h := range homes {
		if rel, err := filepath.Rel(h, path); err == nil && filepath.IsLocal(rel) {
			return filepath.Join("~", rel)
		}
	}
	return path
}

func codexDetail(path, backup string) string {
	detail := displayPath(path)
	if backup != "" {
		detail += "（已备份：" + filepath.Base(backup) + "）"
	}
	return detail
}

func removeCommand(exe string) string {
	path := displayPath(exe)
	if runtime.GOOS == "windows" {
		return "Remove-Item -LiteralPath '" + strings.ReplaceAll(path, "'", "''") + "'"
	}
	prefix := ""
	if strings.HasPrefix(path, "~/") {
		prefix, path = "~/", path[2:]
	}
	if strings.ContainsAny(path, " \t\n'\"\\$&;|<>*?[]()`!{}") {
		path = "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
	}
	return "rm " + prefix + path
}
