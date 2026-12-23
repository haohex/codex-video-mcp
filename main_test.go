package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fixture struct {
	g                    *gateway
	path                 string
	uploads, calls, puts atomic.Int32
}

const media = `[{"type":"text","text":"Frame at 2 seconds."},{"type":"image","mimeType":"image/png","data":"AQ=="},{"type":"text","text":"Audio"},{"type":"audio","mimeType":"audio/wav","data":"Ag=="}]`

func setup(t *testing.T, failures int32, code string) *fixture {
	t.Helper()
	dir := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(k, dir)
	}
	f := &fixture{path: filepath.Join(dir, "clip")}
	if os.WriteFile(f.path, []byte("FLV0"), 0600) != nil {
		t.Fatal("fixture creation failed")
	}
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.puts.Add(1)
		for _, k := range []string{"Authorization", "Cookie", "X-API-Key", "Proxy-Authorization"} {
			if r.Header.Get(k) != "" {
				t.Error("credential header on storage request")
			}
		}
		b, err := io.ReadAll(r.Body)
		if err != nil || string(b) != "FLV0" || r.Method != "PUT" || r.ContentLength != 4 || r.Header.Get("x-ms-blob-type") != "BlockBlob" || r.Header.Get("X-Extra") != "ok" {
			t.Error("invalid storage PUT")
		}
		w.WriteHeader(201)
	}))
	t.Cleanup(storage.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer dummy-secret" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("invalid gateway request")
		}
		const prefix = "/v1/openai/backend-api"
		switch r.URL.Path {
		case prefix + "/files":
			var input object
			if json.NewDecoder(r.Body).Decode(&input) != nil || input["file_size"] != float64(4) || input["file_name"] != "clip" || input["use_case"] != "codex" {
				t.Error("invalid file creation")
			}
			f.uploads.Add(1)
			fmt.Fprintf(w, `{"file_id":"file-1","upload_url":%q,"upload_headers":{"authorization":"bad","Cookie":"bad","X-Api-Key":"bad","X-Extra":"ok"}}`, storage.URL)
		case prefix + "/files/file-1/uploaded":
			fmt.Fprint(w, `{"status":"success","download_url":"mock-download"}`)
		case prefix + "/ps/mcp":
			var call struct {
				Method string
				Params struct {
					Name      string
					Arguments object
				}
			}
			if json.NewDecoder(r.Body).Decode(&call) != nil {
				t.Error("invalid upstream JSON")
				return
			}
			if call.Method == "tools/list" {
				fmt.Fprintf(w, `{"result":%s}`, officialTools)
				return
			}
			if call.Method != "tools/call" {
				t.Error("invalid upstream call")
			}
			args := call.Params.Arguments
			if f.calls.Add(1) <= failures {
				if code == "echo" {
					fmt.Fprint(w, `{"result":{"isError":true,"content":[{"type":"text","text":"failed mock-download"}]}}`)
					return
				}
				w.WriteHeader(400)
				fmt.Fprintf(w, `{"error":{"code":%q}}`, code)
				return
			}
			switch call.Params.Name {
			case "video_understanding.get_metadata":
				if !reflect.DeepEqual(args["path"], map[string]any{"file_id": "file-1", "download_url": "mock-download", "file_name": "clip"}) {
					t.Error("invalid metadata reference")
				}
				fmt.Fprint(w, `{"result":{"content":[{"type":"text","text":"metadata"}]}}`)
			case "video_understanding.video_view":
				if args["cursor"] == "unrelated" {
					fmt.Fprint(w, `{"result":{"isError":true,"content":[{"type":"text","text":"Parameters failed connector schema validation: resolution [type]: cursor is not an integer"}]}}`)
					return
				}
				if args["cursor"] == "previous" {
					fmt.Fprint(w, `{"result":{"isError":true,"content":[{"type":"text","text":"This cursor belongs to a different video or window. Restart without a cursor."}]}}`)
					return
				}
				if args["source_ref"] != "sediment://file-1" || args["path"] != nil || args["start"] != float64(2) {
					t.Error("invalid view arguments")
				}
				fmt.Fprintf(w, `{"result":{"structuredContent":{"ignored":true},"content":%s}}`, media)
			default:
				t.Error("wrong tool")
			}
		default:
			t.Error("unexpected route")
		}
	}))
	t.Cleanup(api.Close)
	t.Setenv("NEWAPI_BASE_URL", "")
	t.Setenv("NEWAPI_VIDEO_MCP_CONFIG", "")
	t.Setenv("NEWAPI_API_KEY", "")
	t.Setenv("OPENAI_BASE_URL", api.URL+"/v1/")
	t.Setenv("OPENAI_API_KEY", "dummy-secret")
	f.g = newGateway()
	f.g.storage.Transport = storage.Client().Transport
	return f
}

func rpc(t *testing.T, g *gateway, input string) []object {
	t.Helper()
	var output bytes.Buffer
	if serve(strings.NewReader(input), &output, g) != nil {
		t.Fatal("stdio failed")
	}
	var replies []object
	scan := json.NewDecoder(&output)
	for scan.More() {
		var reply object
		if scan.Decode(&reply) != nil {
			t.Fatal("malformed output")
		}
		replies = append(replies, reply)
	}
	return replies
}

func TestStdio(t *testing.T) {
	f := setup(t, 0, "")
	input := fmt.Sprintf(`{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"2025-03-26"}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_metadata","arguments":{"path":%q}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"video_view","arguments":{"path":%q,"start":2}}}
{"jsonrpc":"2.0","id":5,"method":"ping"}
{"jsonrpc":"2.0","id":6,"method":"other"}`, f.path, f.path)
	replies := rpc(t, f.g, input)
	sort.Slice(replies[2:], func(i, j int) bool { return replies[i+2]["id"].(float64) < replies[j+2]["id"].(float64) })
	if len(replies) != 6 || replies[0]["id"] != "a" || replies[0]["result"].(map[string]any)["protocolVersion"] != "2025-03-26" {
		t.Fatal("initialize or notification failed")
	}
	if len(replies[1]["result"].(map[string]any)["tools"].([]any)) != 2 {
		t.Fatal("missing tools")
	}
	if replies[2]["result"].(map[string]any)["isError"] != nil {
		t.Fatal("metadata failed")
	}
	var expected any
	json.Unmarshal([]byte(media), &expected)
	if !reflect.DeepEqual(replies[3]["result"], map[string]any{"content": expected, "structuredContent": map[string]any{"ignored": true}}) {
		t.Fatal("unexpected media result")
	}
	if replies[4]["result"] == nil || replies[5]["error"].(map[string]any)["code"] != float64(-32601) {
		t.Fatal("ping or unknown method failed")
	}
	if f.uploads.Load() != 1 || f.calls.Load() != 2 || f.puts.Load() != 1 {
		t.Fatal("cache miss")
	}
	_, path, err := readCache()
	info, statErr := os.Stat(path)
	if err != nil || statErr != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatal("cache permissions")
	}
}

func TestUnavailable(t *testing.T) {
	for _, tc := range []struct {
		code     string
		failures int32
	}{
		{"video_file_unavailable", 1}, {"video_file_channel_unavailable", 2},
	} {
		t.Run(tc.code, func(t *testing.T) {
			f := setup(t, tc.failures, tc.code)
			replies := rpc(t, f.g, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"video_view","arguments":{"path":%q,"start":2}}}`, f.path))
			if len(replies) != 1 || replies[0]["result"] == nil || (replies[0]["result"].(map[string]any)["isError"] == true) != (tc.failures == 2) || f.uploads.Load() != 2 || f.calls.Load() != 2 || f.puts.Load() != 2 {
				t.Fatal("expected exactly one reupload")
			}
		})
	}
}
func TestReferenceAndValidation(t *testing.T) {
	f := setup(t, 1, "video_file_unavailable")
	g := newGateway()
	for _, a := range []object{{"path": "relative"}, {"path": filepath.Dir(f.path)}, {"source_ref": "sediment://file-1"}} {
		if _, err := g.call("video_view", a, nil); err == nil {
			t.Fatal("expected error")
		}
	}
	if f.uploads.Load() != 0 || f.calls.Load() != 1 {
		t.Fatal("unexpected retry")
	}
}

func TestConfiguration(t *testing.T) {
	f := setup(t, 0, "")
	for _, tc := range []struct{ base, key, missing string }{
		{f.g.root, "", "NEWAPI_API_KEY"}, {"", "dummy-secret", "NEWAPI_BASE_URL"},
	} {
		t.Setenv("NEWAPI_BASE_URL", tc.base)
		t.Setenv("NEWAPI_API_KEY", tc.key)
		if _, err := newGateway().call("get_metadata", object{"path": f.path}, nil); err == nil || !strings.Contains(err.Error(), tc.missing) {
			t.Fatal("missing configuration not identified")
		}
	}
	if f.uploads.Load() != 0 {
		t.Fatal("mixed configuration used")
	}
	for _, host := range []string{"localhost", "127.9.2.1:80", "[::1]", "localhost.example", "192.0.2.1", "[::ffff:127.0.0.1]"} {
		f.g.root = "http://" + host
		want := host == "localhost" || host == "127.9.2.1:80" || host == "[::1]"
		if (f.g.validate() == nil) != want {
			t.Error("incorrect HTTP policy", host)
		}
	}
	info, _ := os.Stat(f.path)
	if err := f.g.put(ticket{URL: "http://localhost"}, nil, info, nil); err == nil || err.Error() != "Invalid storage URL" {
		t.Fatal("HTTP storage accepted")
	}
}

func TestVideoHeader(t *testing.T) {
	for _, b := range [][]byte{[]byte("0000ftyp"), {0x1a, 0x45, 0xdf, 0xa3}, []byte("RIFF0000AVI "), []byte("FLV"), {0: 0x47, 188: 0x47}} {
		if !supportedVideo(b) {
			t.Error("video signature rejected")
		}
	}
	f := setup(t, 0, "")
	if os.WriteFile(f.path, []byte("RIFF0000WAVE"), 0600) != nil {
		t.Fatal("fixture creation failed")
	}
	_, err := f.g.call("get_metadata", object{"path": f.path}, nil)
	if err == nil || err.Error() != "Not a supported video file" || f.uploads.Load()+f.calls.Load()+f.puts.Load() != 0 {
		t.Fatal("invalid video was not rejected locally")
	}
}

func TestRedaction(t *testing.T) {
	f := setup(t, 1, "echo")
	out, err := f.g.call("get_metadata", object{"path": f.path}, nil)
	if err != nil || out.IsError == nil || !*out.IsError || len(out.Content) != 1 || string(out.Content[0]) != `{"type":"text","text":"failed [download_url]"}` {
		t.Fatal("tool error redaction failed")
	}
	out = result{Content: []json.RawMessage{json.RawMessage(`{"text":"a\u0026b a&b"}`)}}
	out.redact(redactor{download: "a&b"})
	if out.IsError != nil || string(out.Content[0]) != `{"text":"[download_url] [download_url]"}` {
		t.Fatal("escaped URL redaction failed")
	}
}

func TestMergeCache(t *testing.T) {
	setup(t, 0, "")
	a, _, err := readCache()
	b, _, err2 := readCache()
	if err != nil || err2 != nil {
		t.Fatal("cache setup failed")
	}
	a["a"] = entry{ID: "one", URL: "mock", Written: time.Now()}
	b["b"] = entry{ID: "two", URL: "mock", Written: time.Now()}
	if updateCache("a", a["a"], false) != nil || updateCache("b", b["b"], false) != nil || updateCache("a", b["b"], true) != nil {
		t.Fatal("cache save failed")
	}
	c, _, err := readCache()
	if err != nil || c["a"].ID != "one" || c["b"].ID != "two" {
		t.Fatal("lost cached upload")
	}
}

func TestRequestIDsAndLineLimit(t *testing.T) {
	f := setup(t, 0, "")
	var input strings.Builder
	ids := []string{"null", "false", "true", "{}", "[]", "1.5", "1.0"}
	for _, id := range ids {
		fmt.Fprintf(&input, `{"jsonrpc":"2.0","id":%s,"method":"tools/call","params":{"name":"video_view","arguments":{"source_ref":"sediment://file-1","start":2}}}`+"\n", id)
	}
	input.WriteString(strings.Repeat("x", maxLine+1) + "\n")
	input.WriteString(`{"jsonrpc":"2.0","id":0,"method":"ping"}
{"jsonrpc":"2.0","id":"","method":"ping"}`)
	replies := rpc(t, f.g, input.String())
	n := len(ids) + 1
	if f.calls.Load() != 0 || len(replies) != n+2 {
		t.Fatal("invalid requests dispatched or service stopped")
	}
	for _, r := range replies[:n] {
		if r["id"] != nil || r["error"].(map[string]any)["code"] != float64(-32600) {
			t.Fatal("expected invalid request")
		}
	}
	if replies[n]["id"] != float64(0) || replies[n+1]["id"] != "" || replies[n]["result"] == nil || replies[n+1]["result"] == nil {
		t.Fatal("ping failed")
	}
}

func TestConcurrentStdio(t *testing.T) {
	started := make(chan struct{}, 6)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		fmt.Fprint(w, `{"result":{"content":[]}}`)
	}))
	defer server.Close()
	t.Setenv("NEWAPI_BASE_URL", server.URL)
	t.Setenv("NEWAPI_API_KEY", "dummy-secret")
	var input strings.Builder
	for id := 1; id <= 6; id++ {
		fmt.Fprintf(&input, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"video_view","arguments":{"source_ref":"sediment://file-1"}}}`+"\n", id)
	}
	input.WriteString(`{"jsonrpc":"2.0","id":0,"method":"ping"}`)
	reader, writer := io.Pipe()
	defer reader.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	g := newGateway()
	go func() { writer.CloseWithError(serve(strings.NewReader(input.String()), writer, g)) }()
	replies := make(chan int, 7)
	go func() {
		defer close(replies)
		dec := json.NewDecoder(reader)
		for {
			var response struct {
				ID     int
				Result json.RawMessage
			}
			if dec.Decode(&response) != nil || response.Result == nil {
				return
			}
			replies <- response.ID
		}
	}()
	timeout := time.After(5 * time.Second)
	select {
	case id, ok := <-replies:
		if !ok || id != 0 {
			t.Fatal("ping blocked behind calls")
		}
	case <-timeout:
		t.Fatal("ping timed out")
	}
	for range 4 {
		select {
		case <-started:
		case <-timeout:
			t.Fatal("fewer than four concurrent calls")
		}
	}
	select {
	case <-started:
		t.Fatal("too many concurrent calls")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	seen := map[int]bool{}
	for range 6 {
		select {
		case id, ok := <-replies:
			if !ok || id < 1 || id > 6 || seen[id] {
				t.Fatal("invalid or missing response after EOF")
			}
			seen[id] = true
		case <-timeout:
			t.Fatal("queued calls timed out")
		}
	}
}
