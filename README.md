# codex-video-mcp

[English](README.en.md)

在 Codex 中使用 OpenAI 官方视频理解，适用于提供视频接口的 New API 站点和 CPR（Codex Proxy RS ≥ 3.67）。这个本地 stdio MCP 服务能读取视频元数据，并将指定时间段的画面和音频返回给 Codex。

支持两种网关，安装命令相同，只是地址和密钥不同：

| 网关 | `--base-url` | 密钥 | 网关侧需要 |
| --- | --- | --- | --- |
| [New API](https://github.com/QuantumNous/new-api) 及兼容分支 | 站点地址，如 `https://api.example.com` | New API 令牌 | 管理员给 CPR 渠道打开「视频理解」开关 |
| [Codex Proxy RS](https://github.com/zyycn/codex-proxy-rs)（CPR）直连 | CPR 地址，如 `https://cpr.example.com` | CPR Client Key | CPR 3.67 及以上，账号池里有可用的 OpenAI OAuth 账号 |

两种网关提供同样的三个接口（`/v1/openai/backend-api/files`、`/files/{id}/uploaded`、`/ps/mcp`），本工具不区分。CPR 本身只提供这三个接口，不改动原版 Codex 的工具发现；视频工具需要客户端自行调用，本工具就是这个客户端。

## 使用前

- New API：请确认站点管理员已开启视频理解，你的令牌可以使用该功能。CPR：Client Key 能使用 OpenAI OAuth 账号即可，视频权限由上游账号决定。
- Codex 需要使用支持图像输入的模型。分析声音还需要模型支持音频输入。
- 仅使用可信网关。请将下方命令中的 `<你的API地址>`（含尖括号）替换为你的站点地址。支持末尾带 `/v1` 的地址。除本机回环地址外，网关必须使用 HTTPS。

## 一条命令安装

**Linux / macOS**（amd64 或 arm64）

```sh
curl -fsSL https://github.com/haohex/codex-video-mcp/releases/latest/download/install.sh | sh -s -- --base-url <你的API地址>
```

**Windows PowerShell 5.1 / PowerShell 7**（AMD64 或 ARM64）

```powershell
$env:CODEX_VIDEO_BASE_URL='<你的API地址>'; irm https://github.com/haohex/codex-video-mcp/releases/latest/download/install.ps1 | iex
```

若要从同一 PowerShell 窗口启动 Codex，请先运行 `Remove-Item Env:CODEX_VIDEO_BASE_URL`，以免单独设置的地址覆盖已保存的配置。

脚本下载发布文件并校验 SHA-256。默认安装目录为 `~/.local/bin` 或 `%LOCALAPPDATA%\Programs\codex-video-mcp`。可预先设置 `CODEX_VIDEO_MCP_VERSION` 指定发布标签。Unix 脚本接受 `--bin-dir` 指定目录。

仅当 `CODEX_VIDEO_BASE_URL` 为空或与目标站点相同时，安装程序才复用 `CODEX_VIDEO_API_KEY`。随后检查同站点 Codex 提供方自己的令牌或 `env_key` 指定的环境变量。只有顶层 `openai_base_url` 匹配时才读取 `auth.json`。配置含三引号时跳过 Codex 凭据查找。找不到可复用的密钥时，脚本会提示隐藏输入。

安装程序验证网关提供视频工具后，先备份已有的 Codex 配置并写入托管标记块，再保存独立配置。安装和卸载只管理标记块。若旧版或手动配置已在块外定义 `codex_video`，或顶层使用 `mcp_servers` 内联表，请先备份并手动解决冲突。**重启 Codex** 后即可使用。

### 安装后

以 Linux 上已有 Codex 配置为例，安装成功时的纯文本输出如下。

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

重启 Codex 后，直接用自然语言提问，把示例路径换成本地视频的绝对路径。要分析声音，请选择支持音频输入的模型。

- 请总结 `/path/to/tutorial.mp4` 中的主要操作步骤。
- `/path/to/demo.mov` 在 0:10 到 0:20 之间有哪些画面变化？也请描述声音。
- `/path/to/talk.webm` 中第一张幻灯片在什么时间出现？

### WSL 与 Windows

WSL 里的 Codex CLI 和 Windows 上的 Codex 桌面应用读取各自的配置。在哪一端使用，就在哪一端运行安装命令：WSL 里用上面的 Linux 命令，Windows 上用 PowerShell 命令。视频路径也按各自系统写，例如 Windows 用 `C:\Users\Example\Videos\clip.mp4`，WSL 用 `/mnt/c/Users/Example/Videos/clip.mp4`。

## 从 newapi-video-mcp 升级

重新运行上面的安装命令，完成后重启 Codex。安装程序会将只包含 `newapi_video` 及其子表的旧托管块替换为 `codex_video`。若块内还含其他服务，或块外有同名配置，请按提示手动处理。

新配置尚不存在时，安装程序可复用同站点的旧密钥。去掉末尾斜杠和可选的 `/v1` 后，协议、主机、端口和路径都须一致。新地址和密钥均为空时才回退到旧版 `NEWAPI_*` 变量，两组不会混用。

自动复用和清理仅适用于旧托管块明确指向默认位置且未通过链接重定向的文件。安装成功后会清理符合条件的旧配置和上传缓存。安装脚本还会尝试清理旧程序。Unix 使用自定义安装目录时会保留旧程序。请按提示检查未自动迁移的文件。

## 手动安装

从 [Releases](https://github.com/haohex/codex-video-mcp/releases) 下载对应系统和架构的二进制及 `checksums.txt`。核对 SHA-256 后重命名为 `codex-video-mcp`（Windows 加 `.exe`），放在固定目录。Unix 上运行 `chmod +x codex-video-mcp`。在该目录执行以下命令，Windows 请使用 `.\codex-video-mcp.exe`。Windows 手动安装时可预先设置 `CODEX_VIDEO_API_KEY`。

```sh
./codex-video-mcp install --base-url <你的API地址>
```

仅在直接运行二进制时使用 `--api-key-stdin`，它优先从标准输入读取一行。通过 `curl | sh` 安装时请使用默认的隐藏输入提示。`--yes` 跳过复用确认，`--no-prompt` 在缺少密钥时退出并返回 3。安装与卸载均可传 `--codex-home`，默认使用 `CODEX_HOME` 或 `~/.codex`。Codex 通过绝对路径启动程序，无需修改 PATH。

## 使用和配置

给 Codex 本地视频的绝对路径，例如让它分析第 2 至 5 秒的画面和声音。Codex 先用 `get_metadata` 读取时长、尺寸、帧率、音轨信息和 `source_ref`，再把这个引用传给 `video_view`。可用 `start`、`end` 指定秒数，用 `fps` 控制采样率。要听声音，请使用支持音频输入的模型，并在 `modalities` 中包含 `audio`。翻页时把 `next_cursor` 传给 `cursor`，其他参数保持不变。

本地文件上限为 512 MiB。实测可解码 MP4、MOV、MKV、WebM 和 MPEG-TS。AVI 和 FLV 可通过本地文件头检查，但官方服务无法解码。

常见错误：`Invalid API key` 是密钥无效；`Video channel is not enabled on this site` 是 New API 站点没有开启视频渠道；`This gateway has no video endpoints` 是网关版本不支持（CPR 需 3.67 以上）。

服务运行时按下列顺序选择一组地址与密钥，缺项会报错。

1. `CODEX_VIDEO_BASE_URL` 和 `CODEX_VIDEO_API_KEY`，任一非空即选用该组。
2. `CODEX_VIDEO_MCP_CONFIG` 非空时读取指定文件。安装程序通过 Codex 托管块传入配置文件的绝对路径。若文件缺失，请重新运行 `install`。
3. 默认位置的 `codex-video-mcp/config.json`，字段为 `base_url` 和 `api_key`。其父级配置根目录在 Linux 为 `$XDG_CONFIG_HOME` 或 `~/.config`，macOS 为 `~/Library/Application Support`，Windows 为 `%APPDATA%`。
4. 未指定路径且默认文件不存在时使用 `OPENAI_BASE_URL` 和 `OPENAI_API_KEY`。

## 与官方原版的差异

两个工具的名称、说明和参数规则与官方 Codex 一致。服务进程首次列出工具时从网关读取定义，失败时使用内置副本。官方服务负责参数校验。

- 本工具需要单独安装，由本地 MCP 服务校验和上传视频。
- 结果原样转发 `content`、`structuredContent`、`isError`（签名下载地址和密钥会被遮蔽）；`get_metadata` 带官方 `outputSchema`。
- 安装时为本服务写入 `omit_tools_from = ["deferred", "code_mode"]`：Codex 每轮直接把两个工具交给模型，模型第一步就调用它们，不必先搜索工具。已安装用户重新运行安装命令即可更新配置。
- 上传过程中若视频被改写（大小或修改时间变化），立即中止，不确认、不缓存。
- 客户端提供 `progressToken` 时，服务会报告上传和读取进度。Codex 0.179 不显示这些进度文案。

## 隐私

密钥以明文保存在独立配置中（Unix 目录 `0700`、文件 `0600`），不会写入 Codex 配置或发往存储。请保护配置和备份。原始视频通过 HTTPS 直传网关指定的 OpenAI 存储，不经过网关。网关会处理文件名、大小、签名下载地址、工具请求和返回的媒体。仅上传获准分享的视频。

上传记录可复用 20 小时。用户缓存目录下的 `codex-video-mcp/uploads.json` 含本地路径、文件大小、修改时间和临时签名下载地址，请勿分享。引用失效时，若缓存中的原文件大小和修改时间均未变，服务会自动重传一次。若原文件已变更或记录缺失，请重新用 `get_metadata` 读取本地路径。

## 卸载

运行 `~/.local/bin/codex-video-mcp uninstall` 或在 PowerShell 中运行 `& "$env:LOCALAPPDATA\Programs\codex-video-mcp\codex-video-mcp.exe" uninstall`。卸载会备份 Codex 配置、移除工具表、删除独立配置和本地上传缓存。按提示手动删除二进制并重启 Codex。

## 从源码构建

使用 Go 1.26 标准库。在仓库根目录运行 `go build -o codex-video-mcp .`（Windows 输出名加 `.exe`），然后按手动安装步骤配置。
