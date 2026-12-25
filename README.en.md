# codex-video-mcp

[中文](README.md)

Use OpenAI's official video understanding in Codex with a video-enabled New API site or CPR (Codex Proxy RS 3.67 or later). This local stdio MCP server returns metadata, sampled frames and audio clips.

Two kinds of gateway work with the same installer; only the address and key differ:

| Gateway | `--base-url` | Key | Gateway requirement |
| --- | --- | --- | --- |
| [New API](https://github.com/QuantumNous/new-api) and compatible forks | Site address, e.g. `https://api.example.com` | New API token | The admin turns on "Video understanding" on a CPR channel |
| [Codex Proxy RS](https://github.com/zyycn/codex-proxy-rs) (CPR), direct | CPR address, e.g. `https://cpr.example.com` | CPR Client Key | CPR 3.67 or later with a usable OpenAI OAuth account |

Both expose the same three endpoints (`/v1/openai/backend-api/files`, `/files/{id}/uploaded`, `/ps/mcp`). CPR only provides these endpoints and leaves stock Codex tool discovery unchanged, so a client has to call the video tools; this tool is that client.

## Requirements

New API: ask your administrator to enable video understanding and confirm your token has access. CPR: any Client Key that can use an OpenAI OAuth account works; video access is decided upstream. Choose a Codex model with image input and, for sound, audio input.

Replace `<your API URL>`, including the brackets, with your trusted gateway URL. A trailing `/v1` is optional. HTTPS is required except on loopback.

## One-command installation

**Linux or macOS** (amd64 or arm64)

```sh
curl -fsSL https://github.com/haohex/codex-video-mcp/releases/latest/download/install.sh | sh -s -- --base-url <your API URL>
```

**Windows PowerShell 5.1 or PowerShell 7** (AMD64 or ARM64)

```powershell
$env:CODEX_VIDEO_BASE_URL='<your API URL>'; irm https://github.com/haohex/codex-video-mcp/releases/latest/download/install.ps1 | iex
```

Before starting Codex from the same PowerShell window, run `Remove-Item Env:CODEX_VIDEO_BASE_URL` so the URL alone does not override the saved configuration.

The scripts verify the binary's SHA-256 checksum and install it in `~/.local/bin` or `%LOCALAPPDATA%\Programs\codex-video-mcp`. Set `CODEX_VIDEO_MCP_VERSION` to select a release tag. On Unix, pass `--bin-dir` to choose another directory.

The installer reuses `CODEX_VIDEO_API_KEY` only if `CODEX_VIDEO_BASE_URL` is empty or matches the target site. It then checks a matching Codex provider's own bearer token or the variable named by `env_key`. It reads `auth.json` only when the top-level `openai_base_url` matches. Triple quotes in the configuration disable Codex credential lookup. If necessary, the script prompts for a hidden key.

After verifying the video tools, the installer backs up any existing Codex configuration, writes a managed block and saves the private configuration. Install and uninstall manage only the marked block. If an older or manual entry defines `codex_video` outside the block or uses an inline top-level `mcp_servers` table, back up your configuration and resolve the conflict manually. **Restart Codex** to load the tools.

### After installation

On Linux, a successful install with an existing Codex configuration looks like this in plain text.

```text
  codex-video-mcp v0.1.2
  OpenAI video understanding for Codex

  [ok] Gateway      https://api.example.com
  [ok] API key      from Codex provider "hex" (env_key)
  [ok] Video tools  get_metadata, video_view available
  [ok] Codex        ~/.codex/config.toml  (backup: config.toml.bak-codex-video-20261222-120000)
  [ok] Key stored   ~/.config/codex-video-mcp/config.json (0600)

  Ready. Restart Codex, then ask it about a local video:

    [..] Summarize /path/to/clip.mp4
    [..] What happens between 0:10 and 0:20 in ~/Videos/demo.mov? Describe the sound too.

  Hearing audio needs a model with audio input (for example gpt-6.3-astra).
  Uninstall: codex-video-mcp uninstall
```

Restart Codex and ask a question in plain language. Replace the example paths with absolute paths to your local videos. To analyze sound, select a model that supports audio input.

- Summarize the main steps in `/path/to/tutorial.mp4`.
- What changes on screen between 0:10 and 0:20 in `/path/to/demo.mov`? Describe the sound too.
- When does the first slide appear in `/path/to/talk.webm`?

### WSL and Windows

The Codex CLI in WSL and the Codex app on Windows read separate configurations. Run the installer on the side you use: the Linux command inside WSL, the PowerShell command on Windows. Use paths for that system, such as `C:\Users\Example\Videos\clip.mp4` on Windows or `/mnt/c/Users/Example/Videos/clip.mp4` in WSL.

## Upgrading from newapi-video-mcp

Run the installation command above again and restart Codex. The installer replaces a managed block containing only `newapi_video` and its subtables with `codex_video`. Resolve any other services inside that block or manual entries with the same name outside it first.

If no new configuration exists, the installer can reuse the old key for the same site. The scheme, host, port and path must match after removing trailing slashes and an optional `/v1`. The legacy `NEWAPI_*` address and key are used only when both new variables are empty. The two pairs are never mixed.

Automatic reuse and cleanup require the old managed block to point to the default locations without links or redirects. After installation, eligible old configuration and upload cache files are removed. The scripts also try to remove the old binary. Custom Unix installations keep old binaries. Follow any prompts to review remaining files manually.

## Manual installation

Download the binary for your OS and architecture and `checksums.txt` from [Releases](https://github.com/haohex/codex-video-mcp/releases). Verify the SHA-256 checksum, rename the binary to `codex-video-mcp` (add `.exe` on Windows), and put it in a permanent directory. On Unix, run `chmod +x codex-video-mcp`. From that directory, run the command below. On Windows use `.\codex-video-mcp.exe` and set `CODEX_VIDEO_API_KEY` first if needed.

```sh
./codex-video-mcp install --base-url <your API URL>
```

Use `--api-key-stdin` only when running the binary directly. It reads one line before checking other sources. With `curl | sh`, use the default hidden prompt. Use `--yes` to skip confirmation or `--no-prompt` to exit with code 3 if a key is needed. Both install and uninstall accept `--codex-home`, defaulting to `CODEX_HOME` or `~/.codex`. Codex stores the absolute executable path, so PATH changes are optional.

## Usage and configuration

Give Codex an absolute local video path and ask it to describe what happens between seconds 2 and 5. Codex first calls `get_metadata` for duration, dimensions, frame rate, audio availability and a `source_ref`. It passes that reference to `video_view`. Set `start` and `end` in seconds and use `fps` to control sampling. For sound, use a model that supports audio input and include `audio` in `modalities`. To continue, pass `next_cursor` as `cursor` and keep the other arguments unchanged.

Local files can be up to 512 MiB. Tests confirmed decoding for MP4, MOV, MKV, WebM and MPEG-TS. AVI and FLV pass the local header check, but the official service cannot decode them.

Common errors: `Invalid API key` means the key is wrong; `Video channel is not enabled on this site` means the New API site has no video channel; `This gateway has no video endpoints` means the gateway is too old (CPR needs 3.67 or later).

At runtime the server selects the first applicable pair. An incomplete pair produces an error.

1. `CODEX_VIDEO_BASE_URL` and `CODEX_VIDEO_API_KEY` if either is nonempty.
2. The file named by `CODEX_VIDEO_MCP_CONFIG` if nonempty. The installer passes its absolute path through the managed Codex block. Run `install` again if the file is missing.
3. The default `codex-video-mcp/config.json` containing `base_url` and `api_key`. Its configuration root is `$XDG_CONFIG_HOME` or `~/.config` on Linux, `~/Library/Application Support` on macOS and `%APPDATA%` on Windows.
4. `OPENAI_BASE_URL` and `OPENAI_API_KEY` if no explicit path is set and the default file is absent.

## Differences from built-in Codex video tools

The two tools use the same names, descriptions and parameter rules as the official Codex tools. Each server process fetches definitions from the gateway on the first tool listing and falls back to a bundled copy. The official service validates tool arguments.

- This MCP server requires separate installation and handles local file checks and uploads.
- Results forward `content`, `structuredContent` and `isError` as received (signed download URLs and keys are masked); `get_metadata` carries the official `outputSchema`.
- The installer sets `omit_tools_from = ["deferred", "code_mode"]` for this server, so Codex declares both tools on every turn and the model calls them directly instead of searching for them first. Existing users can rerun the install command to update the entry.
- If the video is rewritten during upload (size or modification time changes), the upload stops and is neither confirmed nor cached.
- When the client supplies a `progressToken`, the server reports upload and review progress. Codex 0.179 does not display these messages.

## Privacy

The installer saves a plaintext key in its own configuration (Unix directory mode `0700`, file mode `0600`). It keeps the key out of the Codex entry and storage requests. Protect configuration files and backups. Videos go directly over HTTPS to the OpenAI storage URL supplied by your gateway. The gateway handles filenames, sizes, signed download URLs, tool calls and extracted media. Only upload videos you have permission to share.

Upload records are reused for 20 hours. Keep `codex-video-mcp/uploads.json` in your user cache private. It contains local paths, sizes, modification times and temporary signed download URLs. If a reference expires, the server retries the upload once when the original file's size and modification time still match. If the file changed or the record is missing, call `get_metadata` again with the local path.

## Uninstall

Run `~/.local/bin/codex-video-mcp uninstall` or, in PowerShell, `& "$env:LOCALAPPDATA\Programs\codex-video-mcp\codex-video-mcp.exe" uninstall`. This backs up the Codex configuration, removes the server table and deletes the tool's configuration and upload cache. Delete the binary at the printed path and restart Codex.

## Build from source

Run `go build -o codex-video-mcp .` with Go 1.26 in the repository root. Add `.exe` to the output name on Windows. Only the standard library is required. Follow the manual installation steps above.
