#!/bin/sh
# ovnfs installer for Linux and macOS
# Usage: curl -fsSL https://stencil.so/ovnfs.sh | sh
#        curl -fsSL https://stencil.so/ovnfs.sh | sh -s -- --version v0.2.3
#
# Options:
#   --version <tag>  install this release instead of the latest
#
# Downloads the release binary from Stencil's build service ($OVNFS_BUILD_URL,
# default https://build.stencil.so), checks it against the SHA-256 of the
# release's build manifest, whose signature by Stencil Labs' release key it
# checks with openssl, and installs it as $OVNFS_INSTALL_DIR/ovnfs (default
# ~/.local/bin/ovnfs). The latest install refuses a release older than
# MIN_VERSION.
# `ovnfs update` later replaces it with the latest release.
set -e

# The oldest release a latest install accepts, so a build service replaying an
# older signed release cannot hand it out. Before each release is tagged,
# `go run ./internal/release/floor <tag>` sets it to the newest release of an
# earlier minor version.
MIN_VERSION="0.12.0"

INSTALL_DIR="${OVNFS_INSTALL_DIR:-$HOME/.local/bin}"
BUILD_URL="${OVNFS_BUILD_URL:-https://build.stencil.so}"
while [ "${BUILD_URL%/}" != "$BUILD_URL" ]; do
    BUILD_URL="${BUILD_URL%/}"
done

VERSION=""
while [ $# -gt 0 ]; do
    case "$1" in
        --version)
            if [ -z "$2" ]; then
                echo "Missing value for --version"
                exit 1
            fi
            VERSION="$2"
            shift 2
            ;;
        --version=*)
            VERSION="${1#*=}"
            shift
            ;;
        *)
            echo "Unknown option: $1"
            exit 1
            ;;
    esac
done

case "$(uname -s)" in
    Linux)  PLATFORM="linux" ;;
    Darwin) PLATFORM="macos" ;;
    *)      echo "Unsupported OS: $(uname -s); on Windows, use https://stencil.so/ovnfs.ps1"; exit 1 ;;
esac

# On macOS, hw.optional.arm64 stays correct inside a Rosetta shell, where
# uname -m reports the translated x86_64.
if [ "$PLATFORM" = "macos" ] && [ "$(sysctl -in hw.optional.arm64 2>/dev/null || /usr/sbin/sysctl -in hw.optional.arm64 2>/dev/null)" = "1" ]; then
    ARCH="arm64"
else
    case "$(uname -m)" in
        x86_64|amd64)  ARCH="x86_64" ;;
        aarch64|arm64) ARCH="arm64" ;;
        *)             echo "Unsupported architecture: $(uname -m)"; exit 1 ;;
    esac
fi
TARGET="$PLATFORM-$ARCH"
# The release binary for this host, named by the Go platform (release.Targets).
case "$PLATFORM-$ARCH" in
    macos-x86_64) BINARY="ovnfs-darwin-amd64" ;;
    macos-arm64)  BINARY="ovnfs-darwin-arm64" ;;
    linux-x86_64) BINARY="ovnfs-linux-amd64" ;;
    linux-arm64)  BINARY="ovnfs-linux-arm64" ;;
esac

# Hex sha256 of file "$1".
sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | cut -d ' ' -f 1
    else
        shasum -a 256 "$1" | cut -d ' ' -f 1
    fi
}
if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
    echo "sha256sum or shasum is required to verify the download"
    exit 1
fi
if ! command -v openssl >/dev/null 2>&1; then
    echo "openssl is required to verify the release signature; install it and re-run the installer"
    exit 1
fi

# Stencil Labs, Inc.'s release signing key; the same key ovnfs pins
# (internal/release/signed/stencil-release.pem).
STENCIL_RELEASE_KEY='-----BEGIN PUBLIC KEY-----
MIIBojANBgkqhkiG9w0BAQEFAAOCAY8AMIIBigKCAYEA2TicY6aI2WCeyXRkWzQi
GpiMU4R7kFR0bF2oj1zlZaG8zlftHHxmlAuJix+AUsalrkBKrJhmsjI3nr1c9aWb
vVhDJsiSh7z9u3BEoiGjgqFOp9XwkcCjKeG8MkkoMlWXLEsAk0XqeI3U+7j1CU+0
nKabtTHUM1yF/gh2MAOW1p/4Gi1JH+GaB+RR6u0WfxRDxvdNNlgeZ6GW/xGDn/9N
eEzFcf6ZH40E4NYrlxDsQrxJvX3Q6pwA47MH1k0cbzOMWp5JK/UC6wDDPtZoCgkS
KM3+qMdfOJS5J0CoALTRm4caW5iecqPB/CA+aTY+MM9iRGvcWbWndcUZnMr9Ux+1
K94E5/tVkTnCsPUwaYHEpB2tsXjfqLldV4XTeEzI1RXt0xf7cgdmDOyvze49ub6Q
DpC9u9oPwOa+sAeydeYpBuFPC9PL53xMtmrsfYCTo0OgJJaDdNxM1tLPf4BPxGoQ
c6riTAkyoC9llu8ohDNiAp5oZsvM+cAk/3QK/ZsLUD97AgMBAAE=
-----END PUBLIC KEY-----'

# Downloads URL $1 into file $3, failing unless it succeeds with at most $2
# bytes. head stops reading past the cap, whatever length the server announces
# (curl's --max-filesize misses chunked bodies on older versions); curl's own
# failure, a SIGPIPE from head included, is noted beside the file since a
# pipeline's status is head's.
fetch_capped() {
    rm -f "$3.failed"
    { curl -fsSL --connect-timeout 10 --max-time 60 --max-filesize "$2" "$1" || echo "$?" > "$3.failed"; } |
        head -c "$(($2 + 1))" > "$3"
    [ ! -e "$3.failed" ] && [ "$(wc -c < "$3" | tr -d ' ')" -le "$2" ]
}

# The sha256 the signed manifest of ovnfs $1 lists for file $2 on target $3,
# with channel $4 required when non-empty. Downloads the manifest and its
# signature into directory $5 and checks the signature with openssl against
# STENCIL_RELEASE_KEY; prints nothing (and fails) when anything does not match.
# The manifest is lines of a key and space-separated values: product, version,
# channel and source exactly once each, then `file <sha256> <size> <target>
# <name>` for every file; lines with other keys are later additions, ignored.
signed_sha256() {
    base="$BUILD_URL/web/ovnfs/$1"
    fetch_capped "$base/ovnfs-build-manifest.txt" 65536 "$5/manifest" || return 1
    fetch_capped "$base/ovnfs-build-manifest.txt.sig" 1024 "$5/signature" || return 1
    printf '%s\n' "$STENCIL_RELEASE_KEY" > "$5/key.pem"
    { printf 'stencil.build-manifest.v1\n'; cat "$5/manifest"; } > "$5/message"
    openssl dgst -sha256 -verify "$5/key.pem" -signature "$5/signature" "$5/message" >/dev/null 2>&1 || return 1
    m_product="" m_version="" m_channel="" m_source="" m_sha256="" names=" " singles=""
    # `|| [ -n "$key" ]` reads a last line without its line feed too.
    while IFS=' ' read -r key a b c d || [ -n "$key" ]; do
        case "$key" in
            product|version|channel|source)
                # One value each, and each key once.
                [ -n "$a" ] && [ -z "$b" ] || return 1
                case "$singles" in *" $key "*) return 1 ;; esac
                singles="$singles $key "
                case "$key" in
                    product) m_product="$a" ;;
                    version) m_version="$a" ;;
                    channel) m_channel="$a" ;;
                    source)  m_source="$a" ;;
                esac
                ;;
            file)
                printf '%s %s %s %s\n' "$a" "$b" "$c" "$d" |
                    grep -Eq '^[0-9a-f]{64} [1-9][0-9]{0,15} [a-z0-9]+(-[a-z0-9_]+)+ [A-Za-z0-9][A-Za-z0-9._-]*$' || return 1
                # 2^53-1, the largest size every reader holds exactly.
                [ "$b" -le 9007199254740991 ] || return 1
                case "$names" in *" $d "*) return 1 ;; esac
                names="$names$d "
                if [ "$d" = "$2" ] && [ "$c" = "$3" ]; then m_sha256="$a"; fi
                ;;
        esac
    done < "$5/manifest"
    [ "$m_product" = "ovnfs" ] && [ "$m_version" = "$1" ] || return 1
    case "$m_channel" in stable|canary) ;; *) return 1 ;; esac
    [ -z "$4" ] || [ "$m_channel" = "$4" ] || return 1
    printf '%s\n' "$m_source" | grep -Eq '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+@[0-9a-f]{40}$' || return 1
    [ -n "$m_sha256" ] || return 1
    printf '%s\n' "$m_sha256"
}

# Whether release version $1 (X.Y.Z) is older than $2.
version_lt() {
    old_ifs=$IFS
    IFS=.
    # shellcheck disable=SC2086 # split on the dots
    set -- $1 $2
    IFS=$old_ifs
    [ "$1" -lt "$4" ] || { [ "$1" -eq "$4" ] && { [ "$2" -lt "$5" ] || { [ "$2" -eq "$5" ] && [ "$3" -lt "$6" ]; }; }; }
}

# The string value of field "$1" in the one-line JSON on stdin (last
# occurrence). Escaped quotes inside JSON strings never end in `"<key>"`, so
# string contents cannot fake a key.
json_string() {
    sed -n "s/.*\"$1\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p"
}

# The members of the answer's top-level `file` object (the requested target's
# file). `build.files[]` lists every target's file under the `files` key, so
# its sha256s never match here.
json_file_object() {
    sed -n 's/.*"file"[[:space:]]*:[[:space:]]*{\([^}]*\)}.*/\1/p'
}

REQUESTED="${VERSION#v}"
if [ -n "$VERSION" ]; then
    if ! printf '%s\n' "$VERSION" | grep -Eq '^v?[0-9]+\.[0-9]+\.[0-9]+$'; then
        echo "Not a release tag: $VERSION"
        exit 1
    fi
    echo "Fetching ovnfs v${VERSION#v}..."
    API_URL="$BUILD_URL/api/products/ovnfs/versions/${VERSION#v}/$TARGET"
else
    echo "Fetching the latest release..."
    API_URL="$BUILD_URL/api/products/ovnfs/latest/$TARGET?channel=stable"
fi
if ! ANSWER="$(curl -fsSL --connect-timeout 10 --max-time 60 --retry 3 "$API_URL")"; then
    echo "Failed to find an ovnfs build for $TARGET at $API_URL"
    exit 1
fi
ANSWER="$(printf '%s' "$ANSWER" | tr -d '\r\n')"

# build.version is the answer's only "version".
VERSION="$(printf '%s\n' "$ANSWER" | json_string version)"
ANSWERED_BINARY="$(printf '%s\n' "$ANSWER" | json_file_object | json_string name)"
# Go's JSON encoder writes `&` in the presigned URL as \u0026.
DOWNLOAD_URL="$(printf '%s\n' "$ANSWER" | json_string download | sed 's/\\u0026/\&/g')"
if ! printf '%s\n' "$VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || [ "$ANSWERED_BINARY" != "$BINARY" ] || [ -z "$DOWNLOAD_URL" ]; then
    echo "Unexpected answer from $API_URL"
    exit 1
fi
if [ -n "$REQUESTED" ] && [ "$VERSION" != "$REQUESTED" ]; then
    echo "$API_URL answered version $VERSION, not $REQUESTED"
    exit 1
fi

# The build service is not trusted with the checksum: it comes from the
# release's signed manifest. Latest installs only accept a stable build.
VERIFY_DIR="$(mktemp -d)"
STAGED=""
trap 'rm -rf "$VERIFY_DIR"; [ -z "$STAGED" ] || rm -f "$STAGED"' EXIT
REQUIRED_CHANNEL=""
[ -n "$REQUESTED" ] || REQUIRED_CHANNEL="stable"
EXPECTED="$(signed_sha256 "$VERSION" "$BINARY" "$TARGET" "$REQUIRED_CHANNEL" "$VERIFY_DIR" || true)"
if ! printf '%s\n' "$EXPECTED" | grep -Eq '^[0-9a-f]{64}$'; then
    echo "ovnfs v$VERSION has no valid release signature for $BINARY ($TARGET); refusing to install it"
    exit 1
fi
echo "ovnfs v$VERSION: release signature verified"
if [ -z "$REQUESTED" ] && version_lt "$VERSION" "$MIN_VERSION"; then
    echo "The build service offered ovnfs v$VERSION as the latest release, older than v$MIN_VERSION; refusing to install it (--version installs an older release on purpose)"
    exit 1
fi

mkdir -p "$INSTALL_DIR"
# Download beside the destination and rename it into place only once it
# checks out, so a bad download never replaces a working ovnfs, nor does a
# half-written one replace the binary a daemon runs.
STAGED="$INSTALL_DIR/.ovnfs.download.$$"
echo "Downloading ovnfs v$VERSION ($TARGET)..."
curl -fsSL --connect-timeout 10 --speed-limit 1024 --speed-time 30 --retry 3 "$DOWNLOAD_URL" -o "$STAGED"
ACTUAL="$(sha256_of "$STAGED")"
if [ "$ACTUAL" != "$EXPECTED" ]; then
    echo "Checksum mismatch for ovnfs v$VERSION: expected $EXPECTED, got $ACTUAL"
    exit 1
fi
chmod 755 "$STAGED"
if ! OUTPUT="$("$STAGED" version 2>&1)"; then
    echo "ovnfs v$VERSION does not run here:"
    echo "$OUTPUT" | sed 's/^/    /'
    exit 1
fi
UPGRADE=""
[ -e "$INSTALL_DIR/ovnfs" ] && UPGRADE=1
mv -f "$STAGED" "$INSTALL_DIR/ovnfs"

echo ""
echo "✓ Installed ovnfs v$VERSION to $INSTALL_DIR/ovnfs"
case ":$PATH:" in
    *":$INSTALL_DIR:"*) ;;
    *) echo "Add $INSTALL_DIR to your PATH to run ovnfs" ;;
esac
if [ -n "$UPGRADE" ]; then
    echo "A running ovnfs daemon keeps the old version until 'ovnfs restart'"
fi
if [ "$PLATFORM" = "linux" ] && ! command -v fusermount3 >/dev/null 2>&1; then
    echo "ovnfs mounts with FUSE on Linux and needs fusermount3 (the fuse3 package)"
fi
