package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type gateway struct {
	root, key    string
	api, storage *http.Client
	prefix       string
	configErr    error
	uploads      sync.Map
}

func newGateway() *gateway {
	cfg, prefix, err := runtimeConfig()
	g := gatewayFor(cfg)
	g.prefix, g.configErr = prefix, err
	return g
}

func siteRoot(raw string) string {
	return strings.TrimSuffix(strings.TrimRight(raw, "/"), "/v1")
}

func gatewayFor(cfg config) *gateway {
	client := func(timeout time.Duration) *http.Client {
		return &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &gateway{root: siteRoot(cfg.BaseURL), key: cfg.APIKey, api: client(6 * time.Minute), storage: client(30 * time.Minute)}
}

func (g *gateway) validate() error {
	if g.configErr != nil {
		return g.configErr
	}
	if g.root == "" {
		return errors.New("Missing " + g.prefix + "BASE_URL")
	}
	if g.key == "" {
		return errors.New("Missing " + g.prefix + "API_KEY")
	}
	return validateRoot(g.root)
}

func validateRoot(root string) error {
	u, err := url.Parse(root)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(root, "#") {
		return errors.New("Invalid gateway URL")
	}
	host := u.Hostname()
	ip, _ := netip.ParseAddr(host)
	local := strings.EqualFold(host, "localhost") || ip == netip.IPv6Loopback() || ip.Is4() && ip.IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return errors.New("Gateway requires HTTPS except on loopback")
	}
	return nil
}

var unavailable = errors.New("Video reference unavailable. Retry with the local path to upload again.")

func (g *gateway) postJSON(ctx context.Context, path string, input any) (int, []byte, error) {
	b, err := json.Marshal(input)
	if err != nil {
		return 0, nil, errors.New("Invalid gateway parameters")
	}
	req, err := http.NewRequestWithContext(ctx, "POST", g.root+"/v1/openai/backend-api"+path, bytes.NewReader(b))
	if err != nil {
		return 0, nil, errors.New("Invalid gateway URL")
	}
	req.Header.Set("Authorization", "Bearer "+g.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.api.Do(req)
	if err != nil {
		return 0, nil, errors.New("Gateway request failed or timed out")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, (64<<20)+1))
	if err != nil || len(data) > 64<<20 {
		return resp.StatusCode, nil, fmt.Errorf("Cannot read gateway response or response exceeds 64 MiB (HTTP %d)", resp.StatusCode)
	}
	return resp.StatusCode, data, nil
}

func (g *gateway) post(ctx context.Context, path string, input, output any) error {
	status, data, err := g.postJSON(ctx, path, input)
	if err != nil {
		return err
	}
	var envelope struct{ Error *struct{ Code any } }
	if json.Unmarshal(data, &envelope) == nil && envelope.Error != nil {
		switch envelope.Error.Code {
		case "video_file_unavailable", "video_file_channel_unavailable":
			return unavailable
		}
		return fmt.Errorf("Gateway rejected %s (HTTP %d)", pathStage(path), status)
	}
	if status/100 != 2 || json.Unmarshal(data, output) != nil {
		return fmt.Errorf("Unexpected %s response (HTTP %d)", pathStage(path), status)
	}
	return nil
}

func pathStage(path string) string {
	switch path {
	case "/files":
		return "file creation"
	case "/ps/mcp":
		return "video tool"
	default:
		return "upload confirmation"
	}
}

type ticket struct {
	ID      string            `json:"file_id"`
	URL     string            `json:"upload_url"`
	Headers map[string]string `json:"upload_headers"`
}

func (g *gateway) put(t ticket, file *os.File, size int64) error {
	req, err := http.NewRequest("PUT", t.URL, io.NewSectionReader(file, 0, size))
	if err != nil || req.URL.User != nil || req.URL.Hostname() == "" || req.URL.Scheme != "https" {
		return errors.New("Invalid storage URL")
	}
	for k, v := range t.Headers {
		name := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(k))
		if strings.Contains(name, "authorization") || strings.Contains(name, "cookie") || strings.Contains(name, "apikey") || strings.Contains(name, "token") || strings.Contains(v, g.key) {
			continue
		}
		req.Header.Set(k, v)
	}
	req.Header.Set("x-ms-blob-type", "BlockBlob")
	req.ContentLength = size
	if size == 0 {
		req.Body = http.NoBody
	}
	resp, err := g.storage.Do(req)
	if err != nil {
		return errors.New("Storage upload failed or timed out")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("Storage upload failed (HTTP %d)", resp.StatusCode)
	}
	return nil
}

func supportedVideo(b []byte) bool {
	return len(b) >= 8 && string(b[4:8]) == "ftyp" ||
		bytes.HasPrefix(b, []byte{0x1a, 0x45, 0xdf, 0xa3}) ||
		len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "AVI " ||
		bytes.HasPrefix(b, []byte("FLV")) ||
		len(b) >= 189 && b[0] == 0x47 && b[188] == 0x47
}

func (g *gateway) upload(path string, info os.FileInfo) (entry, error) {
	var e entry
	f, err := os.Open(path)
	if err != nil {
		return e, errors.New("Cannot open local video")
	}
	defer f.Close()
	if actual, err := f.Stat(); err != nil || !os.SameFile(info, actual) || actual.Size() != info.Size() || !actual.ModTime().Equal(info.ModTime()) {
		return e, errors.New("Video changed before upload")
	}
	var header [189]byte
	n, err := f.ReadAt(header[:], 0)
	if (err != nil && err != io.EOF) || !supportedVideo(header[:n]) {
		return e, errors.New("Not a supported video file")
	}
	var t ticket
	if err := g.post(context.Background(), "/files", object{"file_name": filepath.Base(path), "file_size": info.Size(), "use_case": "codex"}, &t); err != nil {
		return e, err
	}
	if t.ID == "" || t.ID == "." || t.ID == ".." || strings.ContainsAny(t.ID, "/?#") {
		return e, errors.New("Invalid file ID")
	}
	if err := g.put(t, f, info.Size()); err != nil {
		return e, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		var result struct {
			Status string
			URL    string `json:"download_url"`
		}
		if err := g.post(ctx, "/files/"+url.PathEscape(t.ID)+"/uploaded", object{}, &result); err != nil {
			return e, err
		}
		if result.Status == "success" && result.URL != "" {
			return entry{t.ID, result.URL, time.Now()}, nil
		}
		if result.Status != "retry" {
			return e, errors.New("Upload confirmation failed")
		}
		select {
		case <-ctx.Done():
			return e, errors.New("Upload confirmation timed out")
		case <-time.After(2 * time.Second):
		}
	}
}
