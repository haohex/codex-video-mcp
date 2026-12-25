# AGENTS.md — codex-video-mcp

Local stdio MCP server that lets Codex use OpenAI's official video understanding tools through a video-enabled New API site or Codex Proxy RS (CPR 3.67+). Videos are uploaded straight to OpenAI storage and never pass through the gateway.

- Go 1.26, standard library only (no third-party modules). Toolchain: `export PATH=$HOME/sdk/go1.26.10/bin:$PATH GOTOOLCHAIN=local GOFLAGS=-mod=mod GOPROXY=off GOCACHE=$PWD/.cache/go-build`.
- Acceptance: `gofmt -l .` prints nothing, `go vet ./...` and `go test ./...` pass.
- Never write the API key, signed upload/download URLs or media bytes to logs, stderr or test output. The one exception: the private upload cache (`uploads.json`, mode 0600) keeps `download_url`, because `get_metadata` needs it; never the key or upload URL. Logs go to stderr only; stdout is the MCP channel.
- The gateway exposes `POST /v1/openai/backend-api/files`, `/files/{file_id}/uploaded` and `/ps/mcp` using a Bearer token. The MCP endpoint serves the upstream tools `video_understanding.get_metadata` (`path: {file_id, download_url}`) and `video_understanding.video_view` (`source_ref: "sediment://<file_id>"`). Errors are `{"error":{"message","type","code"}}`. Upload again on `video_file_unavailable` or `video_file_channel_unavailable`.
- Public open-source repository: no personal data, private hosts, local paths or real keys in code, tests, docs or commit metadata. Example host: `https://api.example.com`.

<!-- dispatch:begin -->
## Dispatch

- 后端目录 → be：整个仓库（Go）。无前端。
- 后端验收：见上方 Acceptance。
- 禁区：`.github/`、`LICENSE`（发布流水线由主会话负责）。
- 任务卡：`.dispatch/tasks/`（已加入 .gitignore）。
<!-- dispatch:end -->
