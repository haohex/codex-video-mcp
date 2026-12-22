package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

var version = "dev"

// Codex lists MCP servers by this text before it loads their tools, so it
// must say when to reach for them.
const serverInstructions = "Watch and listen to local videos when the user supplies a path or asks about video content. " +
	"Call get_metadata first, then pass its source_ref to video_view. Do not extract frames with ffmpeg. " +
	"Use MP4, MOV, MKV, WebM or MPEG-TS up to 512 MiB. AVI and FLV cannot be decoded. " +
	"Include audio in modalities to hear sound when the model supports audio input."

func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println(version)
		return
	}
	if len(os.Args) != 1 {
		switch os.Args[1] {
		case "help", "-h", "--help":
			fmt.Println(usage)
		case "install", "uninstall":
			if err := configureCLI(os.Args[1], os.Args[2:], os.Stdin, os.Stdout, os.Stderr); err != nil {
				if errors.Is(err, keyRequired) {
					os.Exit(3)
				}
				os.Exit(1)
			}
		default:
			fmt.Fprintln(os.Stderr, usage)
			os.Exit(2)
		}
		return
	}
	if serve(os.Stdin, os.Stdout, newGateway()) != nil {
		os.Exit(1)
	}
}

type request struct {
	JSONRPC string
	ID      json.RawMessage
	Method  string
	Params  json.RawMessage
}

type progress struct {
	token json.RawMessage
	write func(object)
	mu    sync.Mutex
	last  float64
}

// A transport can finish reading a request body asynchronously after an error.
func (p *progress) finish() {
	p.mu.Lock()
	p.write = nil
	p.mu.Unlock()
}

func (p *progress) send(message string, sent float64, total int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.write == nil {
		return
	}
	value := sent
	if value <= p.last {
		value = p.last + 1
	}
	params := object{"progressToken": p.token, "progress": value, "message": message}
	if total > 0 && value <= float64(total) {
		params["total"] = total
	}
	p.write(object{"jsonrpc": "2.0", "method": "notifications/progress", "params": params})
	p.last = value
}

func (g *gateway) dispatch(req request, write func(object)) any {
	switch req.Method {
	case "initialize":
		var p struct{ ProtocolVersion string }
		_ = json.Unmarshal(req.Params, &p)
		switch p.ProtocolVersion {
		case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		default:
			p.ProtocolVersion = "2025-06-18"
		}
		return object{"protocolVersion": p.ProtocolVersion, "capabilities": object{"tools": object{}}, "serverInfo": object{"name": "newapi-video-mcp", "title": "Video understanding", "version": version}, "instructions": serverInstructions}
	case "ping":
		return object{}
	case "tools/list":
		return object{"tools": g.listTools()}
	case "tools/call":
		var p struct {
			Name      string
			Arguments object
			Meta      struct {
				Token json.RawMessage `json:"progressToken"`
			} `json:"_meta"`
		}
		decoder := json.NewDecoder(bytes.NewReader(req.Params))
		decoder.UseNumber()
		if decoder.Decode(&p) != nil {
			return failure(errors.New("Invalid tool parameters"))
		}
		var updates *progress
		if token := p.Meta.Token; len(token) > 0 && string(token) != "null" {
			updates = &progress{token: token, write: write, last: -1}
			defer updates.finish()
		}
		out, err := g.call(p.Name, p.Arguments, updates)
		if err != nil {
			return failure(err)
		}
		return out
	}
	return nil
}

// The enclosing JSON has already been validated.
func validID(id json.RawMessage) bool {
	return id == nil || id[0] == '"' || ((id[0] == '-' || id[0] >= '0' && id[0] <= '9') && !bytes.ContainsAny(id, ".eE"))
}

const maxLine = 4 << 20

func readLine(r *bufio.Reader) ([]byte, bool, error) {
	var line []byte
	tooLong := false
	for {
		part, more, err := r.ReadLine()
		if err == io.EOF && (tooLong || len(line) > 0) {
			return line, tooLong, nil
		}
		if err != nil {
			return nil, false, err
		}
		if len(line)+len(part) > maxLine {
			tooLong = true
		}
		if !tooLong {
			line = append(line, part...)
		}
		if !more {
			return line, tooLong, nil
		}
	}
}

func serve(in io.Reader, out io.Writer, g *gateway) error {
	r := bufio.NewReader(in)
	enc := json.NewEncoder(out)
	var mu sync.Mutex
	var writeErr error
	write := func(response object) {
		mu.Lock()
		defer mu.Unlock()
		if writeErr == nil {
			writeErr = enc.Encode(response)
		}
	}
	var calls sync.WaitGroup
	slots := make(chan struct{}, 4)
	for {
		line, tooLong, err := readLine(r)
		if err != nil {
			calls.Wait()
			if err == io.EOF {
				return writeErr
			}
			return err
		}
		var req request
		response := object{"jsonrpc": "2.0", "id": nil}
		switch {
		case tooLong:
			response["error"] = object{"code": -32600, "message": "Request exceeds 4 MiB"}
		case !json.Valid(line):
			response["error"] = object{"code": -32700, "message": "Parse error"}
		case json.Unmarshal(line, &req) != nil || req.JSONRPC != "2.0" || req.Method == "" || !validID(req.ID):
			response["error"] = object{"code": -32600, "message": "Invalid Request"}
		case req.ID == nil:
			continue
		case req.Method == "tools/call":
			calls.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				write(object{"jsonrpc": "2.0", "id": req.ID, "result": g.dispatch(req, write)})
			})
			continue
		default:
			response["id"] = req.ID
			if value := g.dispatch(req, write); value != nil {
				response["result"] = value
			} else {
				response["error"] = object{"code": -32601, "message": "Method not found"}
			}
		}
		write(response)
	}
}
