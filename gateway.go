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
	toolsOnce    sync.Once
	tools        []object
	replacements sync.Map
	recoveries   sync.Map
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

var unavailable = errors.New("Video reference unavailable. Call get_metadata again with the absolute local video path.")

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

func decodeJSON(data []byte, output any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(output); err != nil {
		return err
	}
	if len(bytes.TrimSpace(data[d.InputOffset():])) != 0 {
		return errors.New("Trailing JSON data")
	}
	return nil
}

func (g *gateway) post(ctx context.Context, path string, input, output any) error {
	status, data, err := g.postJSON(ctx, path, input)
	if err != nil {
		return err
	}
	var envelope struct {
		Error *struct {
			Code    any
			Message string
		}
	}
	if json.Unmarshal(data, &envelope) == nil && envelope.Error != nil {
		switch envelope.Error.Code {
		case "video_file_unavailable", "video_file_channel_unavailable":
			return unavailable
		}
		if path == "/ps/mcp" && envelope.Error.Message != "" {
			return errors.New(envelope.Error.Message)
		}
		return fmt.Errorf("Gateway rejected %s (HTTP %d)", pathStage(path), status)
	}
	if status/100 != 2 || decodeJSON(data, output) != nil {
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

type uploadMeter struct {
	updates          *progress
	message          string
	size, sent, next int64
}

func (m *uploadMeter) Write(b []byte) (int, error) {
	m.sent += int64(len(b))
	for m.next <= 10 && m.sent*10 >= m.next*m.size {
		m.updates.send(m.message, float64(m.next*m.size)/10, m.size)
		m.next++
	}
	return len(b), nil
}

var errChanged = errors.New("The video changed during upload. Try again after it is fully written.")

// unchanged reports whether the open file still has the size and modification
// time it had when the upload started.
func unchanged(f *os.File, info os.FileInfo) error {
	now, err := f.Stat()
	if err != nil || now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()) {
		return errChanged
	}
	return nil
}

// guardedReader stops the upload as soon as the file being read changes.
type guardedReader struct {
	r    io.Reader
	f    *os.File
	info os.FileInfo
	read int64
	next int64
}

func (g *guardedReader) Read(b []byte) (int, error) {
	n, err := g.r.Read(b)
	g.read += int64(n)
	if g.read >= g.next || err == io.EOF {
		g.next = g.read + 4<<20
		if changed := unchanged(g.f, g.info); changed != nil {
			return n, changed
		}
	}
	return n, err
}

func (g *gateway) put(t ticket, file *os.File, info os.FileInfo, updates *progress) error {
	size := info.Size()
	var body io.Reader = &guardedReader{r: io.NewSectionReader(file, 0, size), f: file, info: info}
	if updates != nil && size > 0 {
		message := fmt.Sprintf("Uploading video (%.1f MiB)", float64(size)/(1<<20))
		updates.send(message, 0, size)
		body = io.TeeReader(body, &uploadMeter{updates: updates, message: message, size: size, next: 1})
	}
	req, err := http.NewRequest("PUT", t.URL, body)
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
		if errors.Is(err, errChanged) {
			return errChanged
		}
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

func openVideo(path string, info os.FileInfo) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("Cannot open local video")
	}
	if actual, err := f.Stat(); err != nil || !os.SameFile(info, actual) || actual.Size() != info.Size() || !actual.ModTime().Equal(info.ModTime()) {
		f.Close()
		return nil, errors.New("Video changed before upload")
	}
	var header [189]byte
	n, err := f.ReadAt(header[:], 0)
	if (err != nil && err != io.EOF) || !supportedVideo(header[:n]) {
		f.Close()
		return nil, errors.New("Not a supported video file")
	}
	return f, nil
}

func (g *gateway) upload(f *os.File, info os.FileInfo, updates *progress) (entry, error) {
	var e entry
	path := f.Name()
	var t ticket
	if err := g.post(context.Background(), "/files", object{"file_name": filepath.Base(path), "file_size": info.Size(), "use_case": "codex"}, &t); err != nil {
		return e, err
	}
	if t.ID == "" || t.ID == "." || t.ID == ".." || strings.ContainsAny(t.ID, "/?#") {
		return e, errors.New("Invalid file ID")
	}
	if err := g.put(t, f, info, updates); err != nil {
		return e, err
	}
	if err := unchanged(f, info); err != nil {
		return e, err
	}
	updates.send("Confirming upload", 0, 0)
	e, err := g.confirm(t.ID)
	if err != nil {
		return e, err
	}
	e.Path, e.Size, e.MtimeNS = path, info.Size(), info.ModTime().UnixNano()
	return e, nil
}

// confirm asks the gateway for the file's download URL. It also renews the
// short-lived signed URL of a file uploaded earlier.
func (g *gateway) confirm(id string) (entry, error) {
	var e entry
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		var result struct {
			Status string
			URL    string `json:"download_url"`
		}
		if err := g.post(ctx, "/files/"+url.PathEscape(id)+"/uploaded", object{}, &result); err != nil {
			return e, err
		}
		if result.Status == "success" && result.URL != "" {
			return entry{ID: id, URL: result.URL, Written: time.Now()}, nil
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

// urlExpiring reports whether a signed download URL expires within a minute.
// URLs without a readable expiry are treated as expiring.
func urlExpiring(raw string, now time.Time) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return true
	}
	expiry, err := time.Parse(time.RFC3339, u.Query().Get("se"))
	return err != nil || !now.Add(time.Minute).Before(expiry)
}
