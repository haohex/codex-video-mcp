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
const serverInstructions = "Watch and listen to local video files (mp4, mov, mkv, webm, avi, flv, ts; up to 512 MiB) with OpenAI's video understanding. " +
	"Use these tools whenever the user gives a local video path or asks what a video shows, says or sounds like. " +
	"Prefer them over extracting frames with ffmpeg: video_view returns sampled frames and the audio track together. " +
	"Call video_get_metadata for duration and audio availability, then video_view on the time ranges you need."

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

func (g *gateway) dispatch(req request) any {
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
		return object{"tools": listTools()}
	case "tools/call":
		var p struct {
			Name      string
			Arguments object
		}
		if json.Unmarshal(req.Params, &p) != nil {
			return failure(errors.New("Invalid tool parameters"))
		}
		out, err := g.call(p.Name, p.Arguments)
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
				write(object{"jsonrpc": "2.0", "id": req.ID, "result": g.dispatch(req)})
			})
			continue
		default:
			response["id"] = req.ID
			if value := g.dispatch(req); value != nil {
				response["result"] = value
			} else {
				response["error"] = object{"code": -32601, "message": "Method not found"}
			}
		}
		write(response)
	}
}
