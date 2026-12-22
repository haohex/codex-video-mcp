package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

type object map[string]any
type result struct {
	Content []json.RawMessage `json:"content"`
	IsError bool              `json:"isError,omitempty"`
}

func failure(err error) result {
	block, _ := json.Marshal(object{"type": "text", "text": err.Error()})
	return result{[]json.RawMessage{block}, true}
}

func listTools() []object {
	path := object{"type": "string", "description": "Absolute path to a local video (up to 512 MiB)."}
	return []object{
		{"name": "video_get_metadata", "description": "Read a local video file: duration, dimensions, frame rate, whether it has audio, and a source_ref for video_view. Call this first when the user asks about a video file on disk (what it shows, what happens, what is said).",
			"inputSchema": object{"type": "object", "properties": object{"path": path}, "required": []string{"path"}, "additionalProperties": false}},
		{"name": "video_view", "description": "Watch and listen to a time range of a local video: returns sampled frames and the audio clip so you can describe scenes, actions, on-screen text, speech and sounds. Use instead of ffmpeg frame extraction. Supply exactly one of a local path or the source_ref from video_get_metadata. If next_cursor is returned, pass it as cursor to continue.",
			"inputSchema": object{"type": "object", "additionalProperties": false,
				"properties": object{
					"path": path, "source_ref": object{"type": "string", "description": "sediment:// reference returned by video_get_metadata."},
					"start":      object{"type": "number", "description": "Start time in seconds."},
					"end":        object{"type": "number", "description": "End time in seconds."},
					"fps":        object{"type": "number", "description": "Frames per second to sample."},
					"modalities": object{"type": "array", "items": object{"type": "string", "enum": []string{"frames", "audio"}}},
					"resolution": object{"type": "string", "description": "Requested frame resolution."},
					"cursor":     object{"type": "string", "description": "Pagination cursor from the previous window."},
				}}},
	}
}

func (g *gateway) invoke(name string, args object) (result, error) {
	var response struct{ Result *result }
	err := g.post(context.Background(), "/ps/mcp", object{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": object{"name": "video_understanding." + name, "arguments": args}}, &response)
	if err != nil {
		return result{}, err
	}
	if response.Result == nil || response.Result.Content == nil {
		return result{}, errors.New("Missing video tool content")
	}
	return *response.Result, nil
}

func (g *gateway) call(name string, args object) (result, error) {
	if err := g.validate(); err != nil {
		return result{}, err
	}
	_, hasPath := args["path"]
	_, hasRef := args["source_ref"]
	if name != "video_get_metadata" && name != "video_view" {
		return result{}, errors.New("Unknown video tool")
	}
	if hasPath == hasRef || name == "video_get_metadata" && !hasPath {
		return result{}, errors.New("Provide only path for metadata, or exactly one of path and source_ref for video_view")
	}
	for k := range args {
		if k == "path" {
			continue
		}
		if name == "video_view" {
			switch k {
			case "source_ref", "start", "end", "fps", "modalities", "resolution", "cursor":
				continue
			}
		}
		return result{}, errors.New("Unknown video argument")
	}
	if hasRef {
		ref, _ := args["source_ref"].(string)
		if id, ok := strings.CutPrefix(ref, "sediment://"); !ok || id == "" {
			return result{}, errors.New("Expected sediment:// file reference")
		}
		return g.invoke(name, args)
	}
	path, _ := args["path"].(string)
	if !filepath.IsAbs(path) || strings.HasPrefix(filepath.ToSlash(filepath.VolumeName(path)), "//") {
		return result{}, errors.New("Expected absolute local video path")
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return result{}, errors.New("Expected an existing regular file")
	}
	if info.Size() > 512<<20 {
		return result{}, errors.New("Video exceeds 512 MiB")
	}
	key := g.cacheKey(info, path)
	args = maps.Clone(args)
	delete(args, "path")
	for attempt := 0; ; attempt++ {
		e, err := g.cachedUpload(key, path, info)
		if err != nil {
			return result{}, err
		}
		var out result
		if name == "video_get_metadata" {
			out, err = g.invoke("get_metadata", object{"path": object{"file_id": e.ID, "download_url": e.URL}})
		} else {
			args["source_ref"] = "sediment://" + e.ID
			out, err = g.invoke(name, args)
		}
		if !errors.Is(err, unavailable) {
			out.redact(e.URL)
			return out, err
		}
		if saveErr := updateCache(key, e, true); saveErr != nil {
			return result{}, saveErr
		}
		if attempt == 1 {
			return result{}, err
		}
	}
}

func (r *result) redact(url string) {
	// Decode escaped JSON strings (including \u0026) without re-encoding media.
	for i, block := range r.Content {
		if !bytes.Contains(block, []byte(url)) && !bytes.ContainsRune(block, '\\') {
			continue
		}
		var clean bytes.Buffer
		for pos := 0; pos < len(block); {
			start := bytes.IndexByte(block[pos:], '"')
			if start < 0 {
				clean.Write(block[pos:])
				break
			}
			start += pos
			clean.Write(block[pos:start])
			decoder := json.NewDecoder(bytes.NewReader(block[start:]))
			var s string
			if decoder.Decode(&s) != nil {
				*r = failure(errors.New("Invalid video tool content"))
				return
			}
			pos = start + int(decoder.InputOffset())
			if strings.Contains(s, url) {
				b, _ := json.Marshal(strings.ReplaceAll(s, url, "[download_url]"))
				clean.Write(b)
			} else {
				clean.Write(block[start:pos])
			}
		}
		r.Content[i] = clean.Bytes()
	}
}
