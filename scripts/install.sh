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
            [ "$remaining" -gt 0 ] || fail "Missing value for $arg"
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
[ -n "$url" ] || fail "Set CODEX_VIDEO_BASE_URL or supply --base-url URL"
[ -n "$bin_dir" ] || fail "Empty --bin-dir"
case "$bin_dir" in /*) ;; *) bin_dir=$PWD/$bin_dir ;; esac
case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) fail "Unsupported operating system" ;;
esac
case "$(uname -m)" in
    x86_64|amd64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) fail "Unsupported architecture" ;;
esac

base=https://github.com/haohex/codex-video-mcp/releases
version=${CODEX_VIDEO_MCP_VERSION:-${NEWAPI_VIDEO_MCP_VERSION:-}}
case "$version" in
    '') base=$base/latest/download ;;
    *[!A-Za-z0-9._-]*|.|..) fail "Invalid release version" ;;
    *) base=$base/download/$version ;;
esac
asset=codex-video-mcp_${os}_$arch
download() {
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL --proto '=https' "$base/$1" -o "$tmp/$1"
    elif command -v wget >/dev/null 2>&1; then
        wget -q -O "$tmp/$1" "$base/$1"
    else
        fail "Install curl or wget"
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
printf '  %s Downloading codex-video-mcp (%s/%s)\n' "$pending" "$os" "$arch"
download "$asset"
download checksums.txt
expected=$(awk -v file="$asset" '$2 == file {print $1}' "$tmp/checksums.txt")
if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum "$tmp/$asset")
elif command -v shasum >/dev/null 2>&1; then
    actual=$(shasum -a 256 "$tmp/$asset")
else
    fail "Install sha256sum or shasum"
fi
[ -n "$expected" ] && [ "${actual%% *}" = "$expected" ] || fail "SHA256 verification failed"
printf '  %s Downloaded and verified (sha256)\n' "$done_mark"

mkdir -p "$bin_dir"
bin=$bin_dir/codex-video-mcp
[ ! -d "$bin" ] || fail "Destination is a directory"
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
        printf '  %sTip: add %s to PATH to run codex-video-mcp directly%s\n' "$gray" "$display" "$reset"
        ;;
esac
old=$bin_dir/newapi-video-mcp
if [ "$bin_dir" = "$HOME/.local/bin" ] && [ ! -L "$bin_dir" ] && [ ! -L "$old" ]; then
    # The installer also checks the command from the previous managed block.
    set -- "$@" --remove-legacy-binary
elif [ -f "$old" ]; then
    printf 'Check the previous binary manually: %s\n' "$old" >&2
fi
if [ "$key_stdin" = no ] && [ ! -t 0 ] && ( : </dev/tty ) 2>/dev/null; then
    "$bin" install --base-url "$url" "$@" </dev/tty
else
    "$bin" install --base-url "$url" "$@"
fi
