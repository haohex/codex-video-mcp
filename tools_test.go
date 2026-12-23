package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func officialFixture(t *testing.T) toolDefinitions {
	t.Helper()
	var d toolDefinitions
	decoder := json.NewDecoder(strings.NewReader(string(officialTools)))
	decoder.UseNumber()
	if decoder.Decode(&d) != nil || len(d.Tools) != 2 {
		t.Fatal("invalid embedded tools")
	}
	return d
}

func TestOfficialTools(t *testing.T) {
	d := officialFixture(t)
	tools := (&gateway{}).listTools()
	encoded, err := json.Marshal(tools)
	if err != nil {
		t.Fatal("cannot encode embedded tools")
	}
	requireOutput(t, string(encoded), `"default":1.0`, `"default":0.0`)
	if len(tools) != 2 || tools[0]["name"] != "get_metadata" || tools[1]["name"] != "video_view" {
		t.Fatal("unexpected local names")
	}
	for _, tool := range tools {
		name := tool["name"].(string)
		var upstream object
		for _, u := range d.Tools {
			if u["name"] == "video_understanding."+name {
				upstream = u
			}
		}
		if upstream == nil || tool["title"] != strings.TrimPrefix(upstream["title"].(string), "Video Understanding_") || tool["description"] != upstream["description"] || !reflect.DeepEqual(tool["annotations"], upstream["annotations"]) {
			t.Fatal("official tool text or annotations changed")
		}
		schema := upstream["inputSchema"].(object)
		if name == "get_metadata" {
			schema["properties"].(object)["path"] = object{"type": "string", "description": "Exact uploaded video path. This parameter expects an absolute local file path. If you want to upload a file, provide the absolute path to that file here."}
		}
		if !reflect.DeepEqual(tool["inputSchema"], schema) {
			t.Fatal("unexpected input schema")
		}
		if !reflect.DeepEqual(tool["outputSchema"], upstream["outputSchema"]) {
			t.Fatal("output schema changed")
		}
		meta := tool["_meta"].(object)
		if len(meta) != 2 || !reflect.DeepEqual(meta, upstream["_meta"]) || meta["openai/toolInvocation/invoking"] == nil || meta["openai/toolInvocation/invoked"] == nil {
			t.Fatal("unexpected invocation metadata")
		}
	}
}

func TestGatewayTools(t *testing.T) {
	for _, mode := range []string{"live", "failure", "incomplete", "key", "view required", "extra required", "view path", "ref type", "ref pattern", "metadata required", "path type", "path fields", "metadata ref"} {
		t.Run(mode, func(t *testing.T) {
			d := officialFixture(t)
			for _, tool := range d.Tools {
				tool["description"] = "gateway version"
				tool["_meta"].(object)["openai/fileParams"] = []string{"path"}
				tool["_meta"].(object)["_codex_apps"] = true
				tool["connector_id"] = "extra"
			}
			d.Tools = append(d.Tools, object{"name": "other"})
			view := d.Tools[0]["inputSchema"].(object)
			metadata := d.Tools[1]["inputSchema"].(object)
			props := view["properties"].(object)
			ref := props["source_ref"].(object)
			fields := metadata["properties"].(object)
			path := fields["path"].(object)
			const key = "fixture&private"
			switch mode {
			case "live":
				props["fps"].(object)["maximum"] = json.Number("9007199254740993")
			case "key":
				d.Tools[1]["description"] = "unexpected " + key
			case "view required":
				view["required"] = "source_ref"
			case "extra required":
				view["required"] = []string{"source_ref", "fps"}
			case "view path":
				props["path"] = object{"type": "string"}
			case "ref type":
				ref["type"] = "integer"
			case "ref pattern":
				delete(ref, "pattern")
			case "metadata required":
				delete(metadata, "required")
			case "path type":
				path["type"] = "string"
			case "path fields":
				path["required"] = []string{"file_id"}
			case "metadata ref":
				fields["source_ref"] = object{}
			}
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var req request
				if json.NewDecoder(r.Body).Decode(&req) != nil || req.Method != "tools/list" {
					t.Error("expected tools/list")
				}
				switch mode {
				case "failure":
					w.WriteHeader(503)
				case "incomplete":
					fmt.Fprint(w, `{"result":{"tools":[]}}`)
				default:
					json.NewEncoder(w).Encode(object{"result": object{"tools": d.Tools}})
				}
			}))
			defer s.Close()
			g := gatewayFor(config{s.URL, key})
			for range 2 {
				tools := g.listTools()
				if mode != "live" {
					if !reflect.DeepEqual(tools, (&gateway{}).listTools()) {
						t.Fatal("missing fallback")
					}
				} else if len(tools) != 2 || tools[0]["description"] != "gateway version" || len(tools[0]["_meta"].(object)) != 2 || tools[0]["connector_id"] != nil {
					t.Fatal("gateway definitions not adapted")
				} else {
					encoded, _ := json.Marshal(tools)
					requireOutput(t, string(encoded), `"maximum":9007199254740993`, `"default":1.0`, `"default":0.0`)
				}
			}
			if calls.Load() != 1 {
				t.Fatal("tool list not cached")
			}
		})
	}
}

func TestPassThrough(t *testing.T) {
	const schemaError = "Parameters failed connector schema validation: resolution [type]: Expected type ['integer'], got str"
	for _, tc := range []struct{ name, args string }{
		{"video_view", `{"unknown":[null,false],"resolution":"low","source_ref":42,"path":"untouched","fps":9007199254740993}`},
		{"video_view", `{"resolution":180.0,"start":-1}`},
		{"get_metadata", `{"path":{"file_id":"file_mock","download_url":"mock-download","mime_type":"video/mp4"},"extra":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var expected object
			dec := json.NewDecoder(strings.NewReader(tc.args))
			dec.UseNumber()
			if dec.Decode(&expected) != nil {
				t.Fatal("invalid fixture")
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var call struct {
					Params struct {
						Name      string
						Arguments object
					}
				}
				decoder := json.NewDecoder(r.Body)
				decoder.UseNumber()
				if decoder.Decode(&call) != nil || call.Params.Name != "video_understanding."+tc.name || !reflect.DeepEqual(call.Params.Arguments, expected) {
					t.Error("arguments changed")
				}
				if tc.name == "get_metadata" {
					fmt.Fprint(w, `{"result":{"content":[{"type":"text","text":"mock-download"}],"isError":false,"structuredContent":{"source_ref":"mock-download","fps":1.0}}}`)
				} else {
					fmt.Fprintf(w, `{"result":{"content":[{"type":"text","text":%q}],"isError":true,"structuredContent":{"error":%q,"error_code":"INVALID_ARGUMENT"}}}`, schemaError, schemaError)
				}
			}))
			defer s.Close()
			g := gatewayFor(config{s.URL, "fixture"})
			replies := rpc(t, g, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tc.name, tc.args))
			if len(replies) != 1 {
				t.Fatal("unexpected notifications without progress token")
			}
			got := replies[0]["result"].(object)
			want := schemaError
			if tc.name == "get_metadata" {
				want = "[download_url]"
			}
			if got["isError"] != (tc.name == "video_view") || got["content"].([]any)[0].(object)["text"] != want {
				t.Fatal("result changed")
			}
			structured := got["structuredContent"].(object)
			if tc.name == "get_metadata" && (structured["source_ref"] != "[download_url]" || structured["fps"] != 1.0) || tc.name == "video_view" && (structured["error"] != schemaError || structured["error_code"] != "INVALID_ARGUMENT") {
				t.Fatal("structured content changed")
			}
		})
	}
}

func TestReferenceRecovery(t *testing.T) {
	for _, mode := range []string{"recover", "cursor", "unrelated", "size", "mtime", "other credential"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t, 1, "video_file_channel_unavailable")
			info, err := os.Stat(f.path)
			if err != nil {
				t.Fatal(err)
			}
			key := f.g.cacheKey(info, f.path)
			if mode == "other credential" {
				key = gatewayFor(config{f.g.root, "other"}).cacheKey(info, f.path)
			}
			e := entry{ID: "file_old", URL: "mock", Written: time.Now(), Path: f.path, Size: info.Size(), MtimeNS: info.ModTime().UnixNano()}
			if updateCache(key, e, false) != nil {
				t.Fatal("cannot seed cache")
			}
			switch mode {
			case "size":
				putFixture(t, f.path, "FLV00")
			case "mtime":
				if os.Chtimes(f.path, info.ModTime(), info.ModTime().Add(time.Hour)) != nil {
					t.Fatal("mtime change failed")
				}
			}
			args := object{"source_ref": "sediment://file_old", "start": 2}
			if mode == "cursor" {
				args["cursor"] = "previous"
			} else if mode == "unrelated" {
				args["cursor"] = "unrelated"
			}
			out, err := f.g.call("video_view", args, nil)
			if mode == "unrelated" {
				if err != nil || out.IsError == nil || !*out.IsError || len(out.Content) != 1 || !strings.Contains(string(out.Content[0]), "resolution [type]") || f.calls.Load() != 2 {
					t.Fatal("unrelated error triggered a cursor retry")
				}
				return
			}
			if mode != "recover" && mode != "cursor" {
				if err == nil || !strings.Contains(err.Error(), "get_metadata") || f.uploads.Load() != 0 || f.calls.Load() != 1 {
					t.Fatal("unsafe reupload")
				}
				return
			}
			calls := int32(2)
			if mode == "cursor" {
				calls++
			}
			if err != nil || len(out.Content) != 4 || f.calls.Load() != calls || f.uploads.Load() != 1 || f.puts.Load() != 1 {
				t.Fatal("recovery failed")
			}
			if args["source_ref"] != "sediment://file_old" {
				t.Fatal("caller arguments changed")
			}
			delete(args, "cursor")
			if _, err := f.g.call("video_view", args, nil); err != nil || f.calls.Load() != calls+1 || f.uploads.Load() != 1 {
				t.Fatal("replacement not reused")
			}
			c, _, err := readCache()
			if err != nil || c[key].Path != f.path || c[key].Size != info.Size() || c[key].MtimeNS != e.MtimeNS || c[key].ID != "file-1" {
				t.Fatal("missing recovery record")
			}
		})
	}
}

func TestLegacyCacheUpgrade(t *testing.T) {
	f := setup(t, 0, "")
	info, err := os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	key := f.g.cacheKey(info, f.path)
	old := entry{ID: "file-1", URL: "mock-download", Written: time.Now()}
	if updateCache(key, old, false) != nil {
		t.Fatal("cannot seed legacy record")
	}
	if _, err = f.g.call("get_metadata", object{"path": f.path}, nil); err != nil || f.uploads.Load() != 0 {
		t.Fatal("legacy cache miss")
	}
	path, _, err := f.g.localReference(old.ID)
	if err != nil || path != f.path {
		t.Fatal("legacy record did not gain reverse lookup")
	}
}

func TestConcurrentRecoveryPublication(t *testing.T) {
	isolatedHome(t)
	g := &gateway{}
	old := entry{ID: "file_old", URL: "mock", Written: time.Now()}
	fresh := entry{ID: "file_new", URL: "mock", Written: time.Now()}
	if updateCache("record", old, false) != nil {
		t.Fatal("cannot seed cache")
	}
	synctest.Test(t, func(t *testing.T) {
		saved, release := make(chan struct{}), make(chan struct{})
		results := make(chan entry, 2)
		run := func(refresh func() (entry, error)) {
			value, err := g.recoverUpload(old.ID, refresh)
			if err != nil || g.currentID(old.ID) != fresh.ID {
				t.Error("recovery returned before mapping publication")
			}
			results <- value
		}
		go run(func() (entry, error) {
			err := updateCache("record", fresh, false)
			close(saved)
			<-release
			return fresh, err
		})
		<-saved
		cache, _, err := readCache()
		if err != nil || cache["record"].ID != fresh.ID || g.currentID(old.ID) != old.ID {
			t.Error("missing publication window")
		}
		go run(func() (entry, error) { t.Error("second refresh started"); return entry{}, unavailable })
		synctest.Wait()
		if len(results) != 0 {
			t.Error("second caller failed to wait")
		}
		close(release)
		for range 2 {
			if (<-results).ID != fresh.ID {
				t.Error("incorrect shared recovery")
			}
		}
	})
}

func TestCursorMessages(t *testing.T) {
	for _, m := range []string{"cursor [type]: expected string", "Parameters failed connector schema validation: cursor [maxLength]: too long", "This cursor belongs to a different video or window. Restart without a cursor."} {
		if !cursorError(result{}, fmt.Errorf("%s", m)) {
			t.Error("missed cursor-specific message")
		}
	}
	for _, m := range []string{"cursor service unavailable", "Parameters failed connector schema validation: cursor_size [type]: expected number", "invalid resolution, keep cursor"} {
		if cursorError(result{}, fmt.Errorf("%s", m)) {
			t.Error("retried unrelated error")
		}
	}
}

func TestEscapedErrorText(t *testing.T) {
	filter := redactor{key: "fixture-private", download: "mock&location"}
	for input, want := range map[string]string{
		`failed: fixture\u002dprivate mock\u0026location`:            "failed: [api_key] [download_url]",
		`failed: {"text":"fixture\u002dprivate mock\u0026location"}`: `failed: {"text":"[api_key] [download_url]"}`,
	} {
		if filter.text(input, 0) != want {
			t.Fatal("escaped error filtering failed")
		}
	}
	if !containsKey([]object{{"description": `echo fixture\u002dprivate`}}, filter.key) {
		t.Fatal("escaped definition accepted")
	}
}

func TestSecretFiltering(t *testing.T) {
	const key = "fixture&private"
	const download = "mock&location"
	for _, mode := range []string{"success", "tool error", "gateway error", "collision"} {
		t.Run(mode, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "gateway error":
					w.WriteHeader(400)
					json.NewEncoder(w).Encode(object{"error": object{"message": `{"reason":"mock\u0026location fixture\u0026private"}`}})
				case "collision":
					fmt.Fprint(w, `{"result":{"content":[{"type":"text","text":"text"},{"type":"audio","data":"text","mimeType":"audio/wav"}]}}`)
				default:
					json.NewEncoder(w).Encode(object{"result": object{"isError": mode == "tool error", "content": []object{
						{"type": "text", "text": "echo " + key},
						{"type": "text", "text": `{"text":"fixture\u0026private mock\u0026location"}`},
						{"type": "image", "mimeType": "image/png", "data": "AQ=="},
					}}})
				}
			}))
			defer s.Close()
			name := "get_metadata"
			args := object{"path": object{"file_id": "file_test", "download_url": download}}
			if mode == "success" {
				name = "video_view"
				args = object{"source_ref": "sediment://file_test"}
			}
			if mode == "collision" {
				args["path"].(object)["download_url"] = "text"
			}
			request, _ := json.Marshal(object{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": object{"name": name, "arguments": args}})
			replies := rpc(t, gatewayFor(config{s.URL, key}), string(request))
			got := replies[0]["result"].(object)
			content := got["content"].([]any)
			block := content[0].(object)
			if block["type"] != "text" {
				t.Fatal("damaged content type")
			}
			switch mode {
			case "gateway error":
				if block["text"] != `{"reason":"[download_url] [api_key]"}` || got["isError"] != true {
					t.Fatal("gateway error filtering failed")
				}
			case "collision":
				if block["text"] != "[download_url]" || content[1].(object)["data"] != "text" {
					t.Fatal("keys or media modified")
				}
			default:
				if len(content) != 3 || block["text"] != "echo [api_key]" || got["isError"] != (mode == "tool error") || content[2].(object)["data"] != "AQ==" {
					t.Fatal("secret filtering changed media or error status")
				}
				var inner object
				expected := "[api_key] [download_url]"
				if mode == "success" {
					expected = "[api_key] " + download
				}
				if json.Unmarshal([]byte(content[1].(object)["text"].(string)), &inner) != nil || inner["text"] != expected {
					t.Fatal("nested JSON filtering failed")
				}
			}
		})
	}
}

func TestProgress(t *testing.T) {
	f := setup(t, 0, "")
	replies := rpc(t, f.g, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_metadata","_meta":{"progressToken":"test"},"arguments":{"path":%q}}}`, f.path))
	if len(replies) != 14 || replies[13]["id"] != float64(1) {
		t.Fatal("missing progress before final result")
	}
	last := -1.0
	for i, r := range replies[:13] {
		p := r["params"].(object)
		n := p["progress"].(float64)
		if r["method"] != "notifications/progress" || p["progressToken"] != "test" || n <= last {
			t.Fatal("bad progress sequence")
		}
		last = n
		switch i {
		case 11:
			if p["message"] != "Confirming upload" {
				t.Fatal("missing confirmation")
			}
		case 12:
			if p["message"] != "Checking video details" {
				t.Fatal("missing metadata stage")
			}
		default:
			if !strings.HasPrefix(p["message"].(string), "Uploading video (") || p["total"] != float64(4) || n != float64(i*4)/10 {
				t.Fatal("bad upload progress")
			}
		}
	}
	replies = rpc(t, f.g, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"video_view","_meta":{"progressToken":0},"arguments":{"source_ref":"sediment://file-1","start":2}}}`)
	if len(replies) != 2 || replies[0]["params"].(object)["message"] != "Reviewing video" || replies[0]["params"].(object)["progressToken"] != float64(0) || replies[1]["id"] != float64(2) {
		t.Fatal("bad review progress")
	}
}

func TestStructuredContentNull(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"result":{"content":[{"type":"text","text":"ok"}],"isError":false,"structuredContent":null}}`)
	}))
	defer s.Close()
	g := gatewayFor(config{s.URL, "fixture"})
	replies := rpc(t, g, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"video_view","arguments":{"source_ref":"sediment://file_a"}}}`)
	got := replies[0]["result"].(object)
	if value, ok := got["structuredContent"]; !ok || value != nil {
		t.Fatal("explicit null structuredContent not forwarded")
	}
}

func TestURLExpiring(t *testing.T) {
	now := time.Date(2026, 12, 22, 7, 0, 0, 0, time.UTC)
	for raw, want := range map[string]bool{
		"https://s.example/f?se=2026-12-22T07%3A05%3A00Z&sp=r": false,
		"https://s.example/f?se=2026-12-22T07%3A00%3A30Z&sp=r": true,
		"https://s.example/f?se=2026-12-22T06%3A59%3A00Z":      true,
		"https://s.example/f":                                  true,
	} {
		if urlExpiring(raw, now) != want {
			t.Fatalf("urlExpiring(%q) != %v", raw, want)
		}
	}
}

func TestCachedURLRenewal(t *testing.T) {
	dir := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData"} {
		t.Setenv(k, dir)
	}
	path := filepath.Join(dir, "clip.mp4")
	putFixture(t, path, "\x00\x00\x00\x18ftypmp42")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fresh := "https://s.example/f?se=" + url.QueryEscape(time.Now().Add(5*time.Minute).UTC().Format(time.RFC3339))
	var created, confirmed int
	var sent object
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/openai/backend-api/files":
			created++
			w.WriteHeader(500)
		case "/v1/openai/backend-api/files/file_old/uploaded":
			confirmed++
			fmt.Fprintf(w, `{"status":"success","download_url":%q}`, fresh)
		case "/v1/openai/backend-api/ps/mcp":
			var call struct{ Params struct{ Arguments object } }
			json.NewDecoder(r.Body).Decode(&call)
			sent = call.Params.Arguments
			fmt.Fprint(w, `{"result":{"content":[{"type":"text","text":"ok"}]}}`)
		}
	}))
	defer s.Close()
	g := gatewayFor(config{s.URL, "fixture"})
	written := time.Now().Add(-time.Hour).Truncate(time.Second)
	expired := "https://s.example/f?se=" + url.QueryEscape(time.Now().Add(-55*time.Minute).UTC().Format(time.RFC3339))
	if updateCache(g.cacheKey(info, path), entry{ID: "file_old", URL: expired, Written: written, Path: path, Size: info.Size(), MtimeNS: info.ModTime().UnixNano()}, false) != nil {
		t.Fatal("cannot seed cache")
	}
	if _, err := g.call("get_metadata", object{"path": path}, nil); err != nil {
		t.Fatal(err)
	}
	if created != 0 || confirmed != 1 || sent["path"].(object)["download_url"] != fresh || sent["path"].(object)["file_id"] != "file_old" {
		t.Fatalf("expired URL not renewed: created=%d confirmed=%d", created, confirmed)
	}
	c, _, _ := readCache()
	if e := c[g.cacheKey(info, path)]; e.URL != fresh || !e.Written.Equal(written) {
		t.Fatal("renewed URL not cached or file lifetime extended")
	}
	if _, err := g.call("get_metadata", object{"path": path}, nil); err != nil || confirmed != 1 {
		t.Fatal("fresh URL should be reused without confirming again")
	}
}

func TestUploadStopsWhenFileChanges(t *testing.T) {
	for _, mode := range []string{"during", "after"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			for _, k := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData"} {
				t.Setenv(k, dir)
			}
			path := filepath.Join(dir, "clip.mp4")
			// Larger than one guard interval so the check runs mid-upload.
			putFixture(t, path, "\x00\x00\x00\x18ftypmp42"+strings.Repeat("x", 9<<20))
			var confirmed, called int
			storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				buf := make([]byte, 5<<20)
				io.ReadFull(r.Body, buf)
				if mode == "during" {
					os.WriteFile(path, []byte("\x00\x00\x00\x18ftypmp42 rewritten"), 0600)
				}
				io.Copy(io.Discard, r.Body)
				if mode == "after" {
					f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
					f.WriteString("more")
					f.Close()
				}
				w.WriteHeader(201)
			}))
			defer storage.Close()
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/openai/backend-api/files":
					fmt.Fprintf(w, `{"file_id":"file_x","upload_url":%q}`, storage.URL)
				case "/v1/openai/backend-api/files/file_x/uploaded":
					confirmed++
					fmt.Fprint(w, `{"status":"success","download_url":"https://s.example/f"}`)
				default:
					called++
					fmt.Fprint(w, `{"result":{"content":[{"type":"text","text":"ok"}]}}`)
				}
			}))
			defer api.Close()
			g := gatewayFor(config{api.URL, "fixture"})
			g.storage.Transport = storage.Client().Transport
			_, err := g.call("get_metadata", object{"path": path}, nil)
			if !errors.Is(err, errChanged) || confirmed != 0 || called != 0 {
				t.Fatalf("changed file was not rejected: err=%v confirmed=%d called=%d", err, confirmed, called)
			}
			if c, _, _ := readCache(); len(c) != 0 {
				t.Fatal("changed upload was cached")
			}
		})
	}
}
