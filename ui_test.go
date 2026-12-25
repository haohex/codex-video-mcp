package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func requireOutput(t *testing.T, output string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(output, part) {
			t.Errorf("missing output fragment %q", part)
		}
	}
}

func TestInstallFailures(t *testing.T) {
	for _, tc := range []struct {
		status     int
		code, hint string
	}{
		{401, "invalid_key", "请核对密钥，或重新运行安装命令并输入密钥。"},
		{403, "video_no_channel", "请联系站点管理员，在 CPR 渠道开启视频理解。"},
		{404, "missing", "请确认 New API 站点提供视频接口，或使用 CPR 3.67 及以上版本。"},
		{0, "network", "请检查网关地址和网络连接。"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			isolatedHome(t)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"error":{"code":%q,"message":"private-fixture"}}`, tc.code)
			}))
			defer s.Close()
			if tc.status == 0 {
				s.Close()
			}
			t.Setenv("CODEX_VIDEO_API_KEY", "private-fixture")
			var log bytes.Buffer
			err := configure("install", []string{"--base-url", s.URL, "--no-prompt"}, nil, &log)
			if err == nil || strings.Contains(log.String(), "private-fixture") || strings.ContainsAny(log.String(), "\x1b\r") {
				t.Fatal("unexpected failure output")
			}
			requireOutput(t, log.String(), "[x] 视频工具", err.Error()+"\n      "+tc.hint)
		})
	}
}

func TestProviderOutput(t *testing.T) {
	dir := isolatedHome(t)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"result":{"tools":[{"name":"video_understanding.video_view"},{"name":"unrelated"}]}}`)
	}))
	defer s.Close()
	t.Setenv("TEST_PROVIDER_KEY", "private-fixture")
	putFixture(t, filepath.Join(dir, "config.toml"), fmt.Sprintf("[model_providers.hex]\nname='display'\nbase_url='%s'\nenv_key='TEST_PROVIDER_KEY'\n", s.URL))
	var log bytes.Buffer
	if configure("install", []string{"--base-url", s.URL, "--yes"}, nil, &log) != nil {
		t.Fatal("provider install failed")
	}
	requireOutput(t, log.String(), `来自 Codex 提供方 "hex"（env_key）`, "video_view 可用")
	for _, bad := range []string{"get_metadata", "unrelated", "private-fixture"} {
		if strings.Contains(log.String(), bad) {
			t.Fatal("unexpected provider or tool details")
		}
	}
}

func TestColorModes(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	t.Setenv("WT_SESSION", "test")
	t.Setenv("TERM", "xterm")
	t.Setenv("NO_COLOR", "1")
	var log bytes.Buffer
	u := newUI(f)
	u.out = &log
	u.title()
	u.checking()()
	u.step("!", "Test", "warning")
	if strings.ContainsAny(log.String(), "\x1b\r") {
		t.Fatal("NO_COLOR ignored")
	}
	requireOutput(t, log.String(), "[!] Test")
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	if newUI(f).color {
		t.Fatal("dumb terminal received color")
	}
	log.Reset()
	u = installUI{out: &log, color: true}
	u.checking()()
	u.step("✓", "视频工具", "可用")
	requireOutput(t, log.String(), "\x1b[36m›", "正在检查网关…\r\x1b[2K  \x1b[32m✓")
}

func TestStepAlignment(t *testing.T) {
	var log bytes.Buffer
	u := newUI(&log)
	for _, label := range []string{"网关", "视频工具", "Codex 配置"} {
		u.step("✓", label, "详情")
	}
	if log.String() != "  [ok] 网关         详情\n  [ok] 视频工具     详情\n  [ok] Codex 配置   详情\n" {
		t.Fatal("step details are not aligned")
	}
}

func TestDisplayPath(t *testing.T) {
	home := isolatedHome(t)
	other := home + "-other"
	if displayPath(home) != "~" || displayPath(other) != other {
		t.Fatal("incorrect home boundary")
	}
}
