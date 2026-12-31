#!/usr/bin/env sh
# Install mcp-dap-router, dapctl, and the dapctl agent skill on Linux or macOS.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/pngdeity/mcp-dap-router/main/scripts/install.sh | sh
#   sh scripts/install.sh [--version v0.1.0] [--bin-dir DIR] [--data-dir DIR] [--no-skill]
#
# Environment overrides:
#   MCP_DAP_ROUTER_VERSION  Release tag to install (default: latest release)
#   INSTALL_DIR             Binary install directory (default: ~/.local/bin)
#   DATA_DIR                Shared data/skill directory (default: $XDG_DATA_HOME/mcp-dap-router)
#   SKIP_SKILL              Set to 1 to skip installing/linking the dapctl skill

set -eu

REPO="pngdeity/mcp-dap-router"
TAG="${MCP_DAP_ROUTER_VERSION:-}"
INSTALL_DIR="${INSTALL_DIR:-${HOME}/.local/bin}"
DATA_DIR="${DATA_DIR:-${XDG_DATA_HOME:-${HOME}/.local/share}/mcp-dap-router}"
SKIP_SKILL="${SKIP_SKILL:-0}"

usage() {
	cat <<'EOF'
Install mcp-dap-router, dapctl, and the dapctl skill on Linux or macOS.

Options:
  --version <tag>   Release tag to install (e.g. v0.1.0; default: latest)
  --bin-dir <dir>   Directory for binaries (default: ~/.local/bin)
  --data-dir <dir>  Directory for skill files (default: $XDG_DATA_HOME/mcp-dap-router)
  --no-skill        Skip installing and linking the dapctl skill
  -h, --help        Show this help message
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
	--version)
		[ $# -ge 2 ] || { echo "error: --version requires a value" >&2; exit 2; }
		TAG="$2"
		shift 2
		;;
	--bin-dir)
		[ $# -ge 2 ] || { echo "error: --bin-dir requires a value" >&2; exit 2; }
		INSTALL_DIR="$2"
		shift 2
		;;
	--data-dir)
		[ $# -ge 2 ] || { echo "error: --data-dir requires a value" >&2; exit 2; }
		DATA_DIR="$2"
		shift 2
		;;
	--no-skill)
		SKIP_SKILL=1
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		echo "error: unknown option: $1" >&2
		usage >&2
		exit 2
		;;
	esac
done

command -v curl >/dev/null 2>&1 || { echo "error: curl is required" >&2; exit 1; }
command -v tar >/dev/null 2>&1 || { echo "error: tar is required" >&2; exit 1; }

UNAME_S="$(uname -s)"
case "$UNAME_S" in
Linux) OS="linux" ;;
Darwin) OS="darwin" ;;
*)
	echo "error: unsupported OS: $UNAME_S (supported: Linux, Darwin)" >&2
	exit 1
	;;
esac

UNAME_M="$(uname -m)"
case "$UNAME_M" in
x86_64 | amd64) ARCH="amd64" ;;
aarch64 | arm64) ARCH="arm64" ;;
*)
	echo "error: unsupported architecture: $UNAME_M (supported: amd64, arm64)" >&2
	exit 1
	;;
esac

if [ -z "$TAG" ]; then
	RESOLVED_URL="$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")"
	TAG="${RESOLVED_URL##*/}"
	case "$TAG" in
	v*) ;;
	*)
		echo "error: could not resolve latest release tag from ${RESOLVED_URL}" >&2
		exit 1
		;;
	esac
fi

VERSION="${TAG#v}"
ARCHIVE="mcp-dap-router_${VERSION}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT INT TERM

echo "Downloading ${ARCHIVE} (${TAG})..."
curl -fsSL -o "${TMPDIR}/${ARCHIVE}" "${BASE_URL}/${ARCHIVE}"
curl -fsSL -o "${TMPDIR}/SHA256SUMS" "${BASE_URL}/SHA256SUMS"

EXPECTED_SHA="$(awk -v f="${ARCHIVE}" '$2 == f { print $1 }' "${TMPDIR}/SHA256SUMS")"
if [ -z "$EXPECTED_SHA" ]; then
	echo "error: checksum entry for ${ARCHIVE} not found in SHA256SUMS" >&2
	exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
	ACTUAL_SHA="$(sha256sum "${TMPDIR}/${ARCHIVE}" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
	ACTUAL_SHA="$(shasum -a 256 "${TMPDIR}/${ARCHIVE}" | awk '{ print $1 }')"
else
	echo "error: sha256sum or shasum is required to verify the download" >&2
	exit 1
fi

if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
	echo "error: checksum mismatch for ${ARCHIVE}" >&2
	echo "  expected: ${EXPECTED_SHA}" >&2
	echo "  actual:   ${ACTUAL_SHA}" >&2
	exit 1
fi
echo "Checksum verified (${ACTUAL_SHA})."

tar -xzf "${TMPDIR}/${ARCHIVE}" -C "${TMPDIR}"
STAGE="${TMPDIR}/mcp-dap-router_${VERSION}_${OS}_${ARCH}"

mkdir -p "$INSTALL_DIR"
install -m 0755 "${STAGE}/mcp-dap-router" "${INSTALL_DIR}/mcp-dap-router"
install -m 0755 "${STAGE}/dapctl" "${INSTALL_DIR}/dapctl"
echo "Installed binaries to ${INSTALL_DIR}:"
echo "  $("${INSTALL_DIR}/mcp-dap-router" --version)"
echo "  $("${INSTALL_DIR}/dapctl" version)"

OPENCODE_DIR="${XDG_CONFIG_HOME:-${HOME}/.config}/opencode"

link_skill_dir() {
	parent="$1"
	label="$2"
	[ -d "$parent" ] || return 0
	mkdir -p "${parent}/skills"
	target="${parent}/skills/dapctl"
	if [ -e "$target" ] && [ ! -L "$target" ]; then
		echo "warning: ${target} exists and is not a symlink; leaving it untouched" >&2
		return 0
	fi
	ln -sfn "${DATA_DIR}/skills/dapctl" "$target"
	echo "Linked dapctl skill for ${label}: ${target}"
}

if [ "$SKIP_SKILL" != "1" ]; then
	mkdir -p "${DATA_DIR}/skills/dapctl"
	install -m 0644 "${STAGE}/skills/dapctl/SKILL.md" "${DATA_DIR}/skills/dapctl/SKILL.md"
	echo "Installed dapctl skill to ${DATA_DIR}/skills/dapctl/SKILL.md"
	link_skill_dir "$OPENCODE_DIR" "OpenCode"
	link_skill_dir "${HOME}/.gemini" "Gemini"
	link_skill_dir "${HOME}/.agents" "Agent Skills"
fi

case ":${PATH}:" in
*":${INSTALL_DIR}:"*) ;;
*)
	echo "note: ${INSTALL_DIR} is not on PATH; add it to your shell profile." >&2
	;;
esac

echo
echo "Next steps:"
echo "  dapctl adapters   # check which local debug adapters are installed"
if [ -d "$OPENCODE_DIR" ]; then
	echo "  # Optional native MCP mode for OpenCode:"
	echo "  opencode mcp add mcp-dap-router -- \"${INSTALL_DIR}/mcp-dap-router\""
fi
