#!/usr/bin/env bash
# maps-build-assets.sh
# Builds the two self-hosted map files the cloud serves (internal/maps) and
# uploads them to an environment's private maps bucket:
#
#   uk.pmtiles        UK vector tiles: a bbox extract of the latest Protomaps
#                     daily OpenStreetMap basemap build (ODbL; attribution
#                     "© OpenStreetMap contributors · Protomaps").
#   postcodes-gb.bin  GB postcode → WGS84 index built from OS Code-Point Open
#                     (Open Government Licence; "Contains OS data © Crown
#                     copyright and database right"). No Northern Ireland.
#
# Usage:
#   maps-build-assets.sh --bucket <maps bucket> --profile <aws profile> \
#       [--workdir DIR] [--maxzoom 14] [--build YYYYMMDD] [--no-upload] [--keep]
#
#   e.g. maps-build-assets.sh --bucket avrmm-uat-maps --profile avrmm-uat
#
# Needs: bash (3.2+), curl, unzip, sha256sum (or shasum), md5sum (or md5),
# go (to run av-bridge-cloud/cmd/build-postcodes) and, unless --no-upload,
# the AWS CLI signed in to --profile. Downloads go into their own
# directories under --workdir and are treated as data only.
#
# The work directory is removed on exit unless --keep is given. With
# --no-upload the built files in <workdir>/out are kept (only the downloads
# are removed), so they can be uploaded by hand.
#
# Integrity: the pmtiles CLI is checked against pinned SHA-256s and
# Code-Point Open against the MD5 the OS downloads API publishes. Protomaps
# publishes checksums only for whole planet builds (builds.json md5sum /
# b3sum), which an extract never downloads, so the extract can't be
# checked byte-for-byte: the build is taken only from the official
# builds.json list, fetched over HTTPS, and the result must pass
# `pmtiles verify`.
#
# After uploading, the cloud picks both files up by their new ETags with no
# restart: the tile archive within five minutes (new tile URL version), the
# postcode index within ten.

set -euo pipefail

# ── Pinned tools / sources ────────────────────────────────────────────────────
PMTILES_VERSION="1.31.2"
# SHA-256 of each go-pmtiles v1.31.2 release asset (matches GitHub's digests).
# A function, not an associative array, so macOS's bash 3.2 can run this.
pmtiles_sha256() {
  case "$1" in
    go-pmtiles_1.31.2_Linux_x86_64.tar.gz) echo "3ed7dbf4ec2e6dfe5e25b6f70d1ffc932729f93c86db353bf514dd71010a312f" ;;
    go-pmtiles_1.31.2_Linux_arm64.tar.gz)  echo "f8bd47e7ea866863489cad588fbaf2f31f42e5821f7a03f009b3769f05801cb1" ;;
    go-pmtiles-1.31.2_Darwin_arm64.zip)    echo "40528f7f616fcbf91207cd48c8fc023d213f6d86c0cbf1f748732803d1880f3d" ;;
    go-pmtiles-1.31.2_Darwin_x86_64.zip)   echo "1f0dc02eee6c58312dd6c509faee1b5c32f0596568af1bf51f1b034e7a88a65b" ;;
    go-pmtiles_1.31.2_Windows_x86_64.zip)  echo "a658baa4d7e55020aef6ca17bd9ff9faa1582671266b36f58c52db0ac8e785a1" ;;
    *) echo "" ;;
  esac
}
PMTILES_DL="https://github.com/protomaps/go-pmtiles/releases/download/v${PMTILES_VERSION}"

PROTOMAPS_BUILDS="https://build-metadata.protomaps.dev/builds.json"
PROTOMAPS_DL="https://build.protomaps.com"
# Great Britain and Northern Ireland (west,south,east,north).
UK_BBOX="-8.65,49.8,1.8,60.9"

CODEPOINT_API="https://api.os.uk/downloads/v1/products/CodePointOpen/downloads"
CODEPOINT_URL="${CODEPOINT_API}?area=GB&format=CSV&redirect"

TILES_KEY="uk.pmtiles"
POSTCODES_KEY="postcodes-gb.bin"

# ── Arguments ─────────────────────────────────────────────────────────────────
BUCKET=""
PROFILE=""
WORKDIR=""
MAXZOOM="14"
BUILD=""
UPLOAD=1
KEEP=0

usage() { sed -n '2,38p' "$0" | sed 's/^# \{0,1\}//'; exit "${1:-0}"; }

while [[ $# -gt 0 ]]; do
  case "$1" in
    --bucket)    BUCKET="${2:?}"; shift 2 ;;
    --profile)   PROFILE="${2:?}"; shift 2 ;;
    --workdir)   WORKDIR="${2:?}"; shift 2 ;;
    --maxzoom)   MAXZOOM="${2:?}"; shift 2 ;;
    --build)     BUILD="${2:?}"; shift 2 ;;
    --no-upload) UPLOAD=0; shift ;;
    --keep)      KEEP=1; shift ;;
    -h|--help)   usage 0 ;;
    *) echo "unknown argument: $1" >&2; usage 2 ;;
  esac
done

if [[ $UPLOAD -eq 1 && ( -z "$BUCKET" || -z "$PROFILE" ) ]]; then
  echo "--bucket and --profile are required (or pass --no-upload)" >&2
  exit 2
fi
if ! [[ "$MAXZOOM" =~ ^[0-9]+$ ]] || (( MAXZOOM > 15 )); then
  echo "--maxzoom must be 0-15" >&2
  exit 2
fi

log() { echo "[$(date -u +%H:%M:%S)] $*"; }
die() { echo "[$(date -u +%H:%M:%S)] ERROR: $*" >&2; exit 1; }

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CLOUD_DIR="$(cd "$SCRIPT_DIR/../../av-bridge-cloud" && pwd)"
[[ -f "$CLOUD_DIR/cmd/build-postcodes/main.go" ]] || die "can't find av-bridge-cloud/cmd/build-postcodes"

CREATED_WORKDIR=0
if [[ -z "$WORKDIR" ]]; then
  WORKDIR="$(mktemp -d)"
  CREATED_WORKDIR=1
fi
mkdir -p "$WORKDIR"
WORKDIR="$(cd "$WORKDIR" && pwd)"
OUT="$WORKDIR/out"
mkdir -p "$OUT"
log "working in $WORKDIR"

# Clean up on any exit: downloads always (unless --keep), the built files
# too unless they're the point of the run (--no-upload).
cleanup() {
  [[ $KEEP -eq 1 ]] && { log "--keep: leaving $WORKDIR"; return; }
  rm -rf "$WORKDIR/pmtiles-cli" "$WORKDIR/codepoint"
  if [[ $UPLOAD -eq 1 ]]; then
    rm -rf "$OUT"
    [[ $CREATED_WORKDIR -eq 1 ]] && rm -rf "$WORKDIR"
  fi
  return 0
}
trap cleanup EXIT

sha256() {
  if command -v sha256sum >/dev/null; then sha256sum "$1" | awk '{print $1}'
  else shasum -a 256 "$1" | awk '{print $1}'; fi
}
md5() {
  if command -v md5sum >/dev/null; then md5sum "$1" | awk '{print $1}'
  else md5 -q "$1"; fi
}
size_of() { wc -c < "$1" | tr -d ' '; }
human() { awk -v b="$1" 'BEGIN { split("B KB MB GB TB", u); i = 1; while (b >= 1024 && i < 5) { b /= 1024; i++ } printf "%.1f %s", b, u[i] }'; }

# ── pmtiles CLI (pinned, checksum-verified) ───────────────────────────────────
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64)            ASSET="go-pmtiles_${PMTILES_VERSION}_Linux_x86_64.tar.gz" ;;
  Linux-aarch64|Linux-arm64) ASSET="go-pmtiles_${PMTILES_VERSION}_Linux_arm64.tar.gz" ;;
  Darwin-arm64)            ASSET="go-pmtiles-${PMTILES_VERSION}_Darwin_arm64.zip" ;;
  Darwin-x86_64)           ASSET="go-pmtiles-${PMTILES_VERSION}_Darwin_x86_64.zip" ;;
  MINGW*-x86_64|MSYS*-x86_64|CYGWIN*-x86_64) ASSET="go-pmtiles_${PMTILES_VERSION}_Windows_x86_64.zip" ;;
  *) die "no pinned pmtiles build for $(uname -s)-$(uname -m)" ;;
esac
TOOLS="$WORKDIR/pmtiles-cli"
mkdir -p "$TOOLS"
if [[ ! -f "$TOOLS/$ASSET" ]]; then
  log "downloading $ASSET"
  curl -fsSL -o "$TOOLS/$ASSET" "$PMTILES_DL/$ASSET"
fi
GOT="$(sha256 "$TOOLS/$ASSET")"
WANT="$(pmtiles_sha256 "$ASSET")"
[[ -n "$WANT" && "$GOT" == "$WANT" ]] || die "checksum mismatch for $ASSET: $GOT"
log "pmtiles $PMTILES_VERSION checksum OK"
case "$ASSET" in
  *.tar.gz) tar -xzf "$TOOLS/$ASSET" -C "$TOOLS" pmtiles ;;
  *.zip)    unzip -o -q "$TOOLS/$ASSET" -d "$TOOLS" ;;
esac
PMTILES="$TOOLS/pmtiles"
[[ -x "$PMTILES" ]] || PMTILES="$TOOLS/pmtiles.exe"
[[ -x "$PMTILES" ]] || die "pmtiles binary missing after unpacking $ASSET"

# ── Postcodes: OS Code-Point Open → postcodes-gb.bin ──────────────────────────
CP="$WORKDIR/codepoint"
rm -rf "$CP"
mkdir -p "$CP"
log "downloading OS Code-Point Open (CSV, GB)"
EXPECT_MD5="$(curl -fsSL "$CODEPOINT_API" | tr '{' '\n' | grep '"format":"CSV"' | grep '"area":"GB"' | sed -n 's/.*"md5":"\([0-9a-f]\{32\}\)".*/\1/p' | head -1)"
[[ -n "$EXPECT_MD5" ]] || die "couldn't read the Code-Point Open checksum from the OS downloads API"
curl -fsSL -o "$CP/codepo_gb.zip" "$CODEPOINT_URL"
GOT="$(md5 "$CP/codepo_gb.zip")"
[[ "$GOT" == "$EXPECT_MD5" ]] || die "Code-Point Open checksum mismatch: $GOT, expected $EXPECT_MD5"
unzip -q "$CP/codepo_gb.zip" -d "$CP/extracted"
log "building $POSTCODES_KEY"
( cd "$CLOUD_DIR" && go run ./cmd/build-postcodes -in "$CP/extracted" -out "$OUT/$POSTCODES_KEY" )

# ── Tiles: UK extract of the latest Protomaps daily build ─────────────────────
BUILDS_JSON="$(curl -fsSL "$PROTOMAPS_BUILDS")"
if [[ -z "$BUILD" ]]; then
  BUILD="$(printf '%s' "$BUILDS_JSON" | grep -o '"key":"[0-9]\{8\}\.pmtiles"' | tail -1 | grep -o '[0-9]\{8\}')"
  [[ -n "$BUILD" ]] || die "couldn't find the latest Protomaps build in $PROTOMAPS_BUILDS"
fi
[[ "$BUILD" =~ ^[0-9]{8}$ ]] || die "--build must be YYYYMMDD"
# Only builds Protomaps lists (see Integrity above).
printf '%s' "$BUILDS_JSON" | grep -q "\"key\":\"$BUILD.pmtiles\"" || die "build $BUILD isn't in $PROTOMAPS_BUILDS"
log "extracting UK (bbox $UK_BBOX, maxzoom $MAXZOOM) from Protomaps build $BUILD"
rm -f "$OUT/$TILES_KEY"
"$PMTILES" extract "$PROTOMAPS_DL/$BUILD.pmtiles" "$OUT/$TILES_KEY" \
  --bbox="$UK_BBOX" --maxzoom="$MAXZOOM" --download-threads=8
"$PMTILES" verify "$OUT/$TILES_KEY"

TILES_BYTES="$(size_of "$OUT/$TILES_KEY")"
PC_BYTES="$(size_of "$OUT/$POSTCODES_KEY")"
log "built $OUT/$TILES_KEY: $(human "$TILES_BYTES") ($TILES_BYTES bytes)"
log "built $OUT/$POSTCODES_KEY: $(human "$PC_BYTES") ($PC_BYTES bytes)"

# ── Upload ────────────────────────────────────────────────────────────────────
if [[ $UPLOAD -eq 0 ]]; then
  log "--no-upload: files left in $OUT"
  exit 0
fi
command -v aws >/dev/null || die "aws CLI not found"
log "uploading to s3://$BUCKET (profile $PROFILE)"
aws s3 cp "$OUT/$POSTCODES_KEY" "s3://$BUCKET/$POSTCODES_KEY" \
  --profile "$PROFILE" --content-type application/octet-stream --only-show-errors
aws s3 cp "$OUT/$TILES_KEY" "s3://$BUCKET/$TILES_KEY" \
  --profile "$PROFILE" --content-type application/vnd.pmtiles --only-show-errors
log "done. The cloud picks up the new files within ten minutes."
