package main

import (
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
	u.note("OpenAI video understanding for Codex")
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
	fmt.Fprintf(u.out, "  %s %-12s %s\n", u.mark(symbol), label, detail)
}

func (u installUI) checking() func() {
	if !u.color {
		return func() {}
	}
	fmt.Fprintf(u.out, "  %s Checking gateway…", u.mark("›"))
	return func() { fmt.Fprint(u.out, "\r\x1b[2K") }
}

func (u installUI) ready() {
	fmt.Fprint(u.out, "\n  "+u.paint("1;32", "Ready.")+" Restart Codex, then ask it about a local video:\n\n")
	for _, line := range []string{"Summarize /path/to/clip.mp4", "What happens between 0:10 and 0:20 in ~/Videos/demo.mov? Describe the sound too."} {
		fmt.Fprintf(u.out, "    %s %s\n", u.mark("›"), u.paint("1", line))
	}
	fmt.Fprintln(u.out)
	u.note("Hearing audio needs a model with audio input (for example gpt-6.3-astra).")
	u.note("Uninstall: " + appName + " uninstall")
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
		detail += "  (backup: " + filepath.Base(backup) + ")"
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
