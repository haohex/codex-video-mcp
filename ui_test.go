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
		{401, "invalid_key", "Check the key, or run again and enter it"},
		{403, "video_no_channel", "Ask the site admin to enable Video understanding on a CPR channel"},
		{404, "missing", "This gateway has no video endpoints. New API needs video support; CPR needs 3.67+"},
		{0, "network", "Check the address and your network"},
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
			requireOutput(t, log.String(), "[x] Video tools", err.Error()+"\n      "+tc.hint)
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
	requireOutput(t, log.String(), `from Codex provider "hex" (env_key)`, "video_view available")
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
	u.step("✓", "Video tools", "available")
	requireOutput(t, log.String(), "\x1b[36m›", "Checking gateway…\r\x1b[2K  \x1b[32m✓")
}

func TestDisplayPath(t *testing.T) {
	home := isolatedHome(t)
	other := home + "-other"
	if displayPath(home) != "~" || displayPath(other) != other {
		t.Fatal("incorrect home boundary")
	}
}
