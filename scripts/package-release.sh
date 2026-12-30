#!/usr/bin/env bash
set -euo pipefail

if [[ $# -lt 1 || $# -gt 2 ]]; then
  echo "usage: $0 <tag> [out-dir]" >&2
  exit 2
fi

TAG="$1"
VERSION="${TAG#v}"
OUT_DIR="${2:-dist}"
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [[ -z "${VERSION}" ]]; then
  echo "error: empty version from tag '${TAG}'" >&2
  exit 2
fi

COMMIT="$(git -C "${ROOT_DIR}" rev-parse --short HEAD 2>/dev/null || echo "unknown")"
SOURCE_DATE_EPOCH="$(git -C "${ROOT_DIR}" log -1 --format=%ct 2>/dev/null || date -u +%s)"
DATE="$(date -u -d "@${SOURCE_DATE_EPOCH}" +"%Y-%m-%dT%H:%M:%SZ" 2>/dev/null || date -u -r "${SOURCE_DATE_EPOCH}" +"%Y-%m-%dT%H:%M:%SZ")"
LDFLAGS="-s -w -X github.com/pngdeity/mcp-dap-router/internal/version.Version=${VERSION} -X github.com/pngdeity/mcp-dap-router/internal/version.Commit=${COMMIT} -X github.com/pngdeity/mcp-dap-router/internal/version.Date=${DATE}"

rm -rf "${OUT_DIR}"
mkdir -p "${OUT_DIR}"
OUT_DIR="$(cd "${OUT_DIR}" && pwd)"

STAGE_ROOT="$(mktemp -d)"
trap 'rm -rf "${STAGE_ROOT}"' EXIT

HOST_OS="$(go env GOOS)"
HOST_ARCH="$(go env GOARCH)"

TARGETS=(
  "linux/amd64"
  "linux/arm64"
  "darwin/amd64"
  "darwin/arm64"
)

for target in "${TARGETS[@]}"; do
  GOOS="${target%/*}"
  GOARCH="${target#*/}"
  ARCHIVE_BASE="mcp-dap-router_${VERSION}_${GOOS}_${GOARCH}"
  STAGE="${STAGE_ROOT}/${ARCHIVE_BASE}"
  mkdir -p "${STAGE}/skills/dapctl"

  echo "building ${GOOS}/${GOARCH}..."
  (
    cd "${ROOT_DIR}"
    CGO_ENABLED=0 GOOS="${GOOS}" GOARCH="${GOARCH}" \
      go build -trimpath -ldflags="${LDFLAGS}" -o "${STAGE}/mcp-dap-router" ./cmd/mcp-dap-router
    CGO_ENABLED=0 GOOS="${GOOS}" GOARCH="${GOARCH}" \
      go build -trimpath -ldflags="${LDFLAGS}" -o "${STAGE}/dapctl" ./cmd/dapctl
  )

  if [[ "${GOOS}" == "${HOST_OS}" && "${GOARCH}" == "${HOST_ARCH}" ]]; then
    echo "smoke-testing host binaries (${GOOS}/${GOARCH})..."
    "${STAGE}/dapctl" version | grep -Fq "${VERSION}"
    "${STAGE}/mcp-dap-router" --version | grep -Fq "${VERSION}"
  fi

  cp "${ROOT_DIR}/skills/dapctl/SKILL.md" "${STAGE}/skills/dapctl/SKILL.md"
  cp "${ROOT_DIR}/LICENSE" "${STAGE}/LICENSE"
  cp "${ROOT_DIR}/README.md" "${STAGE}/README.md"

  if tar --version 2>/dev/null | grep -q 'GNU tar'; then
    tar -C "${STAGE_ROOT}" --sort=name --mtime="@${SOURCE_DATE_EPOCH}" --owner=0 --group=0 --numeric-owner -cf - "${ARCHIVE_BASE}" | gzip -n > "${OUT_DIR}/${ARCHIVE_BASE}.tar.gz"
  else
    tar -C "${STAGE_ROOT}" -cf - "${ARCHIVE_BASE}" | gzip -n > "${OUT_DIR}/${ARCHIVE_BASE}.tar.gz"
  fi
done

(
  cd "${OUT_DIR}"
  sha256sum mcp-dap-router_"${VERSION}"_*.tar.gz > SHA256SUMS
  sha256sum -c SHA256SUMS
)

sha_for() {
  local os="$1" arch="$2"
  local file="mcp-dap-router_${VERSION}_${os}_${arch}.tar.gz"
  awk -v f="${file}" '$2 == f { print $1 }' "${OUT_DIR}/SHA256SUMS"
}

DARWIN_ARM64_SHA="$(sha_for darwin arm64)"
DARWIN_AMD64_SHA="$(sha_for darwin amd64)"
LINUX_ARM64_SHA="$(sha_for linux arm64)"
LINUX_AMD64_SHA="$(sha_for linux amd64)"

sed \
  -e "s/version \"[^\"]*\"/version \"${VERSION}\"/" \
  -e "s/PLACEHOLDER_DARWIN_ARM64_SHA256/${DARWIN_ARM64_SHA}/" \
  -e "s/PLACEHOLDER_DARWIN_AMD64_SHA256/${DARWIN_AMD64_SHA}/" \
  -e "s/PLACEHOLDER_LINUX_ARM64_SHA256/${LINUX_ARM64_SHA}/" \
  -e "s/PLACEHOLDER_LINUX_AMD64_SHA256/${LINUX_AMD64_SHA}/" \
  "${ROOT_DIR}/packaging/homebrew/mcp-dap-router.rb" > "${OUT_DIR}/mcp-dap-router.rb"

if command -v ruby >/dev/null 2>&1; then
  ruby -c "${OUT_DIR}/mcp-dap-router.rb" >/dev/null
fi

echo "packaged release ${TAG} into ${OUT_DIR}:"
ls -lh "${OUT_DIR}"
