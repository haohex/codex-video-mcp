package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type object = map[string]any
type result struct {
	Content []json.RawMessage `json:"content"`
	// Forwarded as received, including an explicit null.
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           *bool           `json:"isError,omitempty"`
}

func failure(err error) result {
	block, _ := json.Marshal(object{"type": "text", "text": err.Error()})
	return result{Content: []json.RawMessage{block}, IsError: new(true)}
}

//go:embed official_tools.json
var officialTools []byte

type toolDefinitions struct{ Tools []object }

const invoking = "openai/toolInvocation/invoking"
const invoked = "openai/toolInvocation/invoked"
const localPathHint = "This parameter expects an absolute local file path. If you want to upload a file, provide the absolute path to that file here."

func requiredFields(schema object) map[string]bool {
	list, _ := schema["required"].([]any)
	fields := make(map[string]bool, len(list))
	for _, item := range list {
		name, ok := item.(string)
		if !ok || fields[name] {
			return nil
		}
		fields[name] = true
	}
	return fields
}

func validInputs(name string, schema object) bool {
	props, _ := schema["properties"].(object)
	required := requiredFields(schema)
	if name == "video_view" {
		_, conflict := props["path"]
		ref, _ := props["source_ref"].(object)
		pattern, _ := ref["pattern"].(string)
		return !conflict && len(required) == 1 && required["source_ref"] &&
			ref["type"] == "string" && strings.TrimSpace(pattern) != ""
	}
	_, conflict := props["source_ref"]
	path, _ := props["path"].(object)
	fields := requiredFields(path)
	return !conflict && required["path"] && path["type"] == "object" &&
		fields["file_id"] && fields["download_url"]
}

func (d toolDefinitions) localTools() []object {
	selected := make(map[string]object)
	for _, tool := range d.Tools {
		full, _ := tool["name"].(string)
		name, ok := strings.CutPrefix(full, "video_understanding.")
		if !ok || name != "get_metadata" && name != "video_view" {
			continue
		}
		title, _ := tool["title"].(string)
		desc, _ := tool["description"].(string)
		schema, _ := tool["inputSchema"].(object)
		props, _ := schema["properties"].(object)
		meta, _ := tool["_meta"].(object)
		before, _ := meta[invoking].(string)
		after, _ := meta[invoked].(string)
		annotations, _ := tool["annotations"].(object)
		if selected[name] != nil || title == "" || desc == "" || schema["type"] != "object" || annotations == nil || before == "" || after == "" {
			return nil
		}
		if !validInputs(name, schema) {
			return nil
		}
		if name == "get_metadata" {
			path, _ := props["path"].(object)
			description, _ := path["description"].(string)
			if description == "" {
				return nil
			}
			props = maps.Clone(props)
			props["path"] = object{"type": "string", "description": description + " " + localPathHint}
			schema = maps.Clone(schema)
			schema["properties"] = props
		}
		local := object{"name": name, "title": strings.TrimPrefix(title, "Video Understanding_"), "description": desc, "inputSchema": schema, "annotations": annotations, "_meta": object{invoking: before, invoked: after}}
		if output, ok := tool["outputSchema"].(object); ok && output["type"] == "object" {
			local["outputSchema"] = output
		}
		selected[name] = local
	}
	if len(selected) != 2 {
		return nil
	}
	return []object{selected["get_metadata"], selected["video_view"]}
}

func (g *gateway) listTools() []object {
	g.toolsOnce.Do(func() {
		if g.validate() == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var reply struct{ Result toolDefinitions }
			if g.post(ctx, "/ps/mcp", object{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, &reply) == nil {
				if !containsKey(reply.Result.Tools, g.key) {
					g.tools = reply.Result.localTools()
				}
			}
		}
		if g.tools == nil {
			var fallback toolDefinitions
			if decodeJSON(officialTools, &fallback) == nil {
				g.tools = fallback.localTools()
			}
		}
	})
	return g.tools
}

func (g *gateway) invoke(name string, args object, download string, updates *progress) (result, error) {
	if name == "get_metadata" {
		updates.send("Checking video details", 0, 0)
	} else {
		updates.send("Reviewing video", 0, 0)
	}
	var response struct{ Result *result }
	secrets := redactor{key: g.key, download: download}
	err := g.post(context.Background(), "/ps/mcp", object{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": object{"name": "video_understanding." + name, "arguments": args}}, &response)
	if err != nil {
		if clean := secrets.text(err.Error(), 0); clean != err.Error() {
			err = errors.New(clean)
		}
		return result{}, err
	}
	if response.Result == nil || response.Result.Content == nil {
		return result{}, errors.New("Missing video tool content")
	}
	response.Result.redact(secrets)
	return *response.Result, nil
}

func localVideo(path string) (os.FileInfo, error) {
	if !filepath.IsAbs(path) || strings.HasPrefix(filepath.ToSlash(filepath.VolumeName(path)), "//") {
		return nil, errors.New("Expected absolute local video path")
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("Expected an existing regular file")
	}
	if info.Size() > 512<<20 {
		return nil, errors.New("Video exceeds 512 MiB")
	}
	return info, nil
}

func (g *gateway) currentID(id string) string {
	seen := map[string]bool{}
	for !seen[id] {
		next, ok := g.replacements.Load(id)
		if !ok {
			break
		}
		seen[id] = true
		id = next.(entry).ID
	}
	return id
}

func cursorMessage(message string) bool {
	if strings.HasPrefix(message, "This cursor belongs to a different video or window.") {
		return true
	}
	field := strings.TrimPrefix(message, "Parameters failed connector schema validation: ")
	return strings.HasPrefix(field, "cursor [") || strings.HasPrefix(field, "cursor[")
}

func cursorError(out result, err error) bool {
	if err != nil {
		return cursorMessage(err.Error())
	}
	if out.IsError != nil && *out.IsError {
		for _, block := range out.Content {
			var b struct{ Text string }
			if json.Unmarshal(block, &b) == nil && cursorMessage(b.Text) {
				return true
			}
		}
	}
	return false
}

func (g *gateway) call(name string, args object, updates *progress) (result, error) {
	if err := g.validate(); err != nil {
		return result{}, err
	}
	if name != "get_metadata" && name != "video_view" {
		return result{}, errors.New("Unknown video tool")
	}
	if args == nil {
		args = object{}
	}
	args = maps.Clone(args)
	path, local := args["path"].(string)
	_, hasRef := args["source_ref"]
	var info os.FileInfo
	var err error
	var id, download string
	if local && (name == "get_metadata" || !hasRef) {
		info, err = localVideo(path)
		if err != nil {
			return result{}, err
		}
		delete(args, "path")
	} else if name == "get_metadata" {
		obj, _ := args["path"].(object)
		download, _ = obj["download_url"].(string)
		return g.invoke(name, args, download, updates)
	} else if ref, ok := args["source_ref"].(string); ok {
		if original, ok := strings.CutPrefix(ref, "sediment://"); ok {
			id = g.currentID(original)
			args["source_ref"] = "sediment://" + id
		}
	}
	use := func(e entry) {
		id, download = e.ID, e.URL
		if name == "get_metadata" {
			args["path"] = object{"file_id": id, "download_url": download, "file_name": filepath.Base(path)}
		} else {
			args["source_ref"] = "sediment://" + id
		}
	}
	if info != nil {
		e, err := g.cachedUpload(path, info, "", updates)
		if err != nil {
			return result{}, err
		}
		use(e)
	}
	out, err := g.invoke(name, args, download, updates)
	if !errors.Is(err, unavailable) || id == "" {
		return out, err
	}
	e, err := g.recoverUpload(id, func() (entry, error) {
		if info == nil {
			path, info, err = g.localReference(id)
			if err != nil {
				return entry{}, err
			}
		}
		return g.cachedUpload(path, info, id, updates)
	})
	if err != nil {
		return result{}, err
	}
	use(e)
	out, err = g.invoke(name, args, download, updates)
	if _, ok := args["cursor"]; ok && name == "video_view" && cursorError(out, err) {
		delete(args, "cursor")
		return g.invoke(name, args, download, updates)
	}
	return out, err
}

type redactor struct{ key, download string }

func containsKey(tools []object, key string) bool {
	if key == "" {
		return false
	}
	// Compare canonical JSON for field names and ordinary values. A definition
	// may also contain a second layer of escaped JSON in a description.
	encoded, _ := json.Marshal(tools)
	quoted, _ := json.Marshal(key)
	if bytes.Contains(encoded, quoted[1:len(quoted)-1]) {
		return true
	}
	if !bytes.Contains(encoded, []byte(`\\`)) {
		return false
	}
	return !bytes.Equal(encoded, (redactor{key: key}).cleanJSON(encoded, 0))
}

func replaceSecret(text, secret, placeholder string) string {
	if secret == "" {
		return text
	}
	if strings.Contains(text, `\`) {
		quoted, _ := json.Marshal(secret)
		text = strings.ReplaceAll(text, string(quoted[1:len(quoted)-1]), placeholder)
	}
	return strings.ReplaceAll(text, secret, placeholder)
}

func (s redactor) text(text string, depth int) string {
	// Tool text can itself contain a serialized JSON result. Preserve its keys,
	// formatting and number literals while decoding the inner string values.
	if depth < 4 {
		// An error may introduce a JSON payload with a plain-text prefix.
		if start := strings.IndexAny(text, `[{"`); start >= 0 && json.Valid([]byte(text[start:])) {
			return s.plain(text[:start]) + string(s.cleanJSON([]byte(text[start:]), depth+1))
		}
	}
	return s.plain(text)
}

func (s redactor) plain(text string) string {
	if strings.Contains(text, `\`) {
		var decoded string
		if json.Unmarshal([]byte(`"`+text+`"`), &decoded) == nil &&
			(s.key != "" && strings.Contains(decoded, s.key) || s.download != "" && strings.Contains(decoded, s.download)) {
			text = decoded
		}
	}
	text = replaceSecret(text, s.download, "[download_url]")
	return replaceSecret(text, s.key, "[api_key]")
}

func (r *result) redact(s redactor) {
	for i, block := range r.Content {
		hasKey := s.key != "" && bytes.Contains(block, []byte(s.key))
		hasURL := s.download != "" && bytes.Contains(block, []byte(s.download))
		if !hasKey && !hasURL && !bytes.ContainsRune(block, '\\') {
			continue
		}
		r.Content[i] = s.cleanJSON(block, 0)
	}
	if bytes.Contains(r.StructuredContent, []byte(s.key)) && s.key != "" || s.download != "" && bytes.Contains(r.StructuredContent, []byte(s.download)) || bytes.ContainsRune(r.StructuredContent, '\\') {
		r.StructuredContent = s.cleanJSON(r.StructuredContent, 0)
	}
}

// Input is a validated JSON value. Copy untouched segments verbatim so that
// media and the structure of content blocks survive redaction.
func (s redactor) cleanJSON(block []byte, depth int) []byte {
	var clean bytes.Buffer
	var field string
	for pos := 0; pos < len(block); {
		start := bytes.IndexByte(block[pos:], '"')
		if start < 0 {
			clean.Write(block[pos:])
			break
		}
		start += pos
		clean.Write(block[pos:start])
		decoder := json.NewDecoder(bytes.NewReader(block[start:]))
		var value string
		if decoder.Decode(&value) != nil {
			return []byte(`{"type":"text","text":"Invalid video tool content"}`)
		}
		pos = start + int(decoder.InputOffset())
		if bytes.HasPrefix(bytes.TrimLeft(block[pos:], " \t\r\n"), []byte(":")) {
			field = value
			clean.Write(block[start:pos])
			continue
		}
		filter := s
		if depth == 0 && (field == "type" || field == "mimeType" || field == "data") {
			filter.download = ""
		}
		field = ""
		if updated := filter.text(value, depth); updated != value {
			b, _ := json.Marshal(updated)
			clean.Write(b)
		} else {
			clean.Write(block[start:pos])
		}
	}
	return clean.Bytes()
}
