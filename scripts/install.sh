#!/bin/sh
set -eu

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

url=${CODEX_VIDEO_BASE_URL:-}
if [ -z "$url" ] && [ -z "${CODEX_VIDEO_API_KEY:-}" ]; then
    url=${NEWAPI_BASE_URL:-}
fi
bin_dir=$HOME/.local/bin
key_stdin=no
remaining=$#
while [ "$remaining" -gt 0 ]; do
    arg=$1
    shift
    remaining=$((remaining - 1))
    case "$arg" in
        --base-url|--bin-dir)
            [ "$remaining" -gt 0 ] || fail "请为 $arg 指定参数值"
            if [ "$arg" = --base-url ]; then url=$1; else bin_dir=$1; fi
            shift
            remaining=$((remaining - 1))
            ;;
        *)
            if [ "$arg" = --api-key-stdin ]; then key_stdin=yes; fi
            set -- "$@" "$arg"
            ;;
    esac
done
[ -n "$url" ] || fail "请设置 CODEX_VIDEO_BASE_URL 或用 --base-url 指定网关地址"
[ -n "$bin_dir" ] || fail "--bin-dir 不能为空"
case "$bin_dir" in /*) ;; *) bin_dir=$PWD/$bin_dir ;; esac
case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) fail "不支持当前操作系统" ;;
esac
case "$(uname -m)" in
    x86_64|amd64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) fail "不支持当前处理器架构" ;;
esac

base=https://github.com/haohex/codex-video-mcp/releases
version=${CODEX_VIDEO_MCP_VERSION:-${NEWAPI_VIDEO_MCP_VERSION:-}}
case "$version" in
    '') base=$base/latest/download ;;
    *[!A-Za-z0-9._-]*|.|..) fail "发布版本号无效" ;;
    *) base=$base/download/$version ;;
esac
asset=codex-video-mcp_${os}_$arch
download() {
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL --proto '=https' "$base/$1" -o "$tmp/$1" || fail "下载 $1 失败，请检查网络和版本号"
    elif command -v wget >/dev/null 2>&1; then
        wget -q -O "$tmp/$1" "$base/$1" || fail "下载 $1 失败，请检查网络和版本号"
    else
        fail "请先安装 curl 或 wget"
    fi
}

tmp=$(mktemp -d "${TMPDIR:-/tmp}/.codex-video-mcp.XXXXXXXX")
stage=
cleanup() {
    rm -rf "$tmp"
    if [ -n "$stage" ]; then rm -f "$stage"; fi
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
pending='[..]'
done_mark='[ok]'
gray=''
reset=''
if [ -t 1 ] && [ -z "${NO_COLOR:-}" ] && [ "${TERM:-}" != dumb ]; then
    pending=$(printf '\033[36m›\033[0m')
    done_mark=$(printf '\033[32m✓\033[0m')
    gray=$(printf '\033[90m')
    reset=$(printf '\033[0m')
fi
printf '  %s 正在下载 codex-video-mcp（%s/%s）\n' "$pending" "$os" "$arch"
download "$asset"
download checksums.txt
expected=$(awk -v file="$asset" '$2 == file {print $1}' "$tmp/checksums.txt")
if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum "$tmp/$asset")
elif command -v shasum >/dev/null 2>&1; then
    actual=$(shasum -a 256 "$tmp/$asset")
else
    fail "请先安装 sha256sum 或 shasum"
fi
[ -n "$expected" ] && [ "${actual%% *}" = "$expected" ] || fail "SHA-256 校验失败，已停止安装"
printf '  %s 下载完成，SHA-256 校验通过\n' "$done_mark"

mkdir -p "$bin_dir"
bin=$bin_dir/codex-video-mcp
[ ! -d "$bin" ] || fail "目标路径是目录：$bin"
stage=$(mktemp "$bin_dir/.codex-video-mcp.XXXXXXXX")
cp "$tmp/$asset" "$stage"
chmod 0755 "$stage"
mv -f "$stage" "$bin"
stage=
case ":${PATH:-}:" in
    *:"$bin_dir":*) ;;
    *)
        display=$bin_dir
        case "$bin_dir" in "$HOME"/*) display="~${bin_dir#"$HOME"}" ;; esac
        printf '  %s提示：将 %s 加入 PATH 后，可直接运行 codex-video-mcp%s\n' "$gray" "$display" "$reset"
        ;;
esac
old=$bin_dir/newapi-video-mcp
if [ "$bin_dir" = "$HOME/.local/bin" ] && [ ! -L "$bin_dir" ] && [ ! -L "$old" ]; then
    # The installer also checks the command from the previous managed block.
    set -- "$@" --remove-legacy-binary
elif [ -f "$old" ]; then
    printf '请手动检查旧程序：%s\n' "$old" >&2
fi
if [ "$key_stdin" = no ] && [ ! -t 0 ] && ( : </dev/tty ) 2>/dev/null; then
    "$bin" install --base-url "$url" "$@" </dev/tty
else
    "$bin" install --base-url "$url" "$@"
fi
