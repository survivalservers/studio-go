#!/usr/bin/env bash
# Builds Nakama from its source at NAKAMA_TAG and this plugin with the same Go toolchain and flags, so the plugin's
# shared packages match the server's exactly (Heroic Labs' own plugin builder image does the same). Linux x64.
#
#   harness/build.sh OUT_DIR        makes OUT_DIR/nakama and OUT_DIR/gameservers.so
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
MOD=$(cd "$HERE/.." && pwd)
OUT=${1:?usage: build.sh OUT_DIR}
NAKAMA_TAG=${NAKAMA_TAG:-v3.42.0}
GO_VERSION=$(sed -n 's/^go \([0-9.]*\)$/\1/p' "$MOD/go.mod")
export GOTOOLCHAIN=go$GO_VERSION+auto CGO_ENABLED=1
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
src=${NAKAMA_SRC:-$OUT/nakama-src}  # a clone kept between runs, outside OUT if you like
[ -d "$src" ] || git clone -q --depth 1 --branch "$NAKAMA_TAG" https://github.com/heroiclabs/nakama "$src"
# Nakama's own go.mod names the versions the plugin must use.
for m in github.com/heroiclabs/nakama-common google.golang.org/protobuf; do
	want=$(awk -v m="$m" '$1 == m {print $2}' "$src/go.mod")
	have=$(awk -v m="$m" '$1 == m {print $2}' "$MOD/go.mod")
	[ "$want" = "$have" ] || { echo "build.sh: Nakama $NAKAMA_TAG uses $m $want, the plugin $have" >&2; exit 1; }
done
# The version stamp Nakama's own release builds carry.
(cd "$src" && go build -trimpath -mod=vendor \
	-ldflags "-X main.version=${NAKAMA_TAG#v} -X main.commitID=$(git -C "$src" rev-parse --short HEAD)" -o "$OUT/nakama" .)
(cd "$MOD" && go build -buildmode=plugin -trimpath -o "$OUT/gameservers.so" .)
"$OUT/nakama" --version
ls -la "$OUT/nakama" "$OUT/gameservers.so"
