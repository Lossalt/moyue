#!/bin/bash
#
# Build 墨阅 (moyue) for fnOS (x86) and pack it as an unsigned FPK.
#
# Usage: ./build_fpk.sh
# Output: ../dist/MoYue-fnos-1.0.0-x86.fpk (+ printed sha256)
#
# Requirements: Go (defaults to the workspace toolchain, override with GO_BIN),
# curl (only when fnpack has not been downloaded yet), tar, md5sum.

set -euo pipefail

PKG_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${PKG_DIR}/.." && pwd)"
WEB_DIR="${REPO_DIR}/web"
DIST_DIR="${REPO_DIR}/dist"

APPNAME="moyue"
VERSION="1.0.0"
ARCH="x86"
OUT_NAME="MoYue-fnos-${VERSION}-${ARCH}.fpk"

FNPACK_VERSION="1.2.1"
FNPACK_URL="https://static2.fnnas.com/fnpack/fnpack-${FNPACK_VERSION}-linux-amd64"
TOOLS_DIR="${PKG_DIR}/.tools"
FNPACK="${TOOLS_DIR}/fnpack"

GO_BIN="${GO_BIN:-}"
if [ -z "${GO_BIN}" ]; then
    if [ -x "${REPO_DIR}/../.gotool/go/bin/go" ]; then
        GO_BIN="${REPO_DIR}/../.gotool/go/bin/go"
    elif [ -x "/vol1/@appshare/fn-deepseek-harness/Github/.gotool/go/bin/go" ]; then
        GO_BIN="/vol1/@appshare/fn-deepseek-harness/Github/.gotool/go/bin/go"
    else
        GO_BIN="$(command -v go || true)"
    fi
fi
if [ -z "${GO_BIN}" ] || [ ! -x "${GO_BIN}" ]; then
    echo "error: Go toolchain not found; set GO_BIN=/path/to/go" >&2
    exit 1
fi
if [ ! -d "${WEB_DIR}" ]; then
    echo "error: web source directory not found: ${WEB_DIR}" >&2
    exit 1
fi
for required in manifest config/privilege config/resource cmd/main app/ui/config \
    app/ui/images/icon_64.png app/ui/images/icon_256.png ICON.PNG ICON_256.PNG; do
    if [ ! -e "${PKG_DIR}/${required}" ]; then
        echo "error: FPK skeleton is missing ${required}" >&2
        exit 1
    fi
done

# fnpack 1.2.1 is the pinned tool. It is unsigned-only in practice: its build
# command has no --nosign flag and always produces an unsigned package. Newer
# fnpack versions require --nosign explicitly, so detect and pass it if present.
if [ ! -x "${FNPACK}" ]; then
    echo "==> downloading fnpack ${FNPACK_VERSION}"
    mkdir -p "${TOOLS_DIR}"
    tmp="$(mktemp "${TOOLS_DIR}/fnpack.download.XXXXXX")"
    if ! curl -fL --retry 3 --connect-timeout 20 -o "${tmp}" "${FNPACK_URL}"; then
        rm -f "${tmp}"
        echo "error: failed to download ${FNPACK_URL}" >&2
        exit 1
    fi
    chmod 0755 "${tmp}"
    mv -f "${tmp}" "${FNPACK}"
fi
if ! "${FNPACK}" --help >/dev/null 2>&1; then
    echo "error: fnpack is not executable: ${FNPACK}" >&2
    exit 1
fi

echo "==> building ${APPNAME} ${VERSION} (${ARCH}) from ${WEB_DIR}"
mkdir -p "${PKG_DIR}/app/bin"
(
    cd "${WEB_DIR}"
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
        "${GO_BIN}" build -trimpath -ldflags "-s -w" \
        -o "${PKG_DIR}/app/bin/moyue" .
)
chmod 0755 "${PKG_DIR}/app/bin/moyue"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/${APPNAME}-fpk.XXXXXX")"
cleanup() {
    rm -rf "${WORK}"
}
trap cleanup EXIT

build_args=(--directory "${PKG_DIR}")
if "${FNPACK}" build --help 2>&1 | grep -q -- '--nosign'; then
    build_args+=(--nosign)
fi

echo "==> packing with ${FNPACK}"
if ! (cd "${WORK}" && "${FNPACK}" build "${build_args[@]}"); then
    echo "error: fnpack build failed" >&2
    exit 1
fi

shopt -s nullglob
fpks=("${WORK}"/*.fpk)
shopt -u nullglob
if [ "${#fpks[@]}" -ne 1 ]; then
    echo "error: expected exactly one .fpk from fnpack, found ${#fpks[@]}" >&2
    exit 1
fi
package="${fpks[0]}"

# Basic archive sanity checks before publishing the artifact.
outer_entries="$(tar -tzf "${package}")"
for required in manifest app.tgz config/privilege config/resource cmd/main \
    ICON.PNG ICON_256.PNG; do
    if ! printf '%s\n' "${outer_entries}" | grep -qxF -- "${required}"; then
        echo "error: packaged FPK is missing ${required}" >&2
        exit 1
    fi
done

mkdir -p "${WORK}/verify"
tar -xzf "${package}" -C "${WORK}/verify" manifest app.tgz
manifest_md5="$(sed -n 's/^[[:space:]]*checksum[[:space:]]*=[[:space:]]*//p' \
    "${WORK}/verify/manifest" | tail -n 1 | tr -d ' "\r\n\t')"
app_md5="$(md5sum "${WORK}/verify/app.tgz" | awk '{print $1}')"
if [ -z "${manifest_md5}" ] || [ "${manifest_md5}" != "${app_md5}" ]; then
    echo "error: manifest checksum does not match app.tgz (${manifest_md5:-missing} != ${app_md5})" >&2
    exit 1
fi

inner_entries="$(tar -tzf "${WORK}/verify/app.tgz")"
for required in bin/moyue ui/config ui/images/icon_64.png ui/images/icon_256.png; do
    if ! printf '%s\n' "${inner_entries}" | grep -qxF -- "${required}"; then
        echo "error: app.tgz is missing ${required}" >&2
        exit 1
    fi
done
echo "==> checks OK (manifest.checksum = md5(app.tgz) = ${app_md5})"

mkdir -p "${DIST_DIR}"
install -m 0644 "${package}" "${DIST_DIR}/${OUT_NAME}"

echo "==> built ${DIST_DIR}/${OUT_NAME}"
ls -lh "${DIST_DIR}/${OUT_NAME}"
sha256sum "${DIST_DIR}/${OUT_NAME}"
