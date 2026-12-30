#!/bin/bash
# Build the optional Apple Silicon engine. A clean build needs rustc (edition 2024).
set -euo pipefail
[[ $(uname -sm) == "Darwin arm64" ]] || { echo "TinyASR requires Apple Silicon" >&2; exit 1; }
mkdir -p models/tinyasr
cd models/tinyasr
revision=$(awk '$1 == "TINYASR_BASE" {print $3}' ../../Makefile)
[[ $revision =~ ^[0-9a-f]{40}$ ]] || { echo "Invalid TINYASR_BASE" >&2; exit 1; }
source_url=https://github.com/dkaraush/tinyasr.git
if [[ ! -f libtinyasr.a || ! -f tinyasr.h || ! -f tinylid.h || ! -f TinyASR-LICENSE || $(cat revision.built 2>/dev/null || true) != "$revision" ]]; then
    command -v rustc >/dev/null || { echo "Install rustc with edition 2024 support" >&2; exit 1; }
    # Skip the other language packs, which account for most of the repository.
    if [[ ! -d upstream/.git ]]; then
        git clone --filter=blob:none --no-checkout "$source_url" upstream
    fi
    git -C upstream sparse-checkout set src include
    git -C upstream checkout --detach "$revision"
    MACOSX_DEPLOYMENT_TARGET=11.0 rustc --crate-name tinyasr --edition 2024 --crate-type staticlib \
        --cfg 'feature="std"' --cfg 'feature="c-api"' -C opt-level=3 \
        -C panic=abort -C codegen-units=1 upstream/src/lib.rs -o libtinyasr.a.part
    mv libtinyasr.a.part libtinyasr.a
    cp upstream/include/{tinyasr,tinylid}.h .
    cp upstream/LICENSE TinyASR-LICENSE
    printf '%s\n' "$revision" > revision.built
fi

silero_sum='2e63e9a38b6e8fc0c7bc37ce174caca1862870856c6daf5697cfb785e925520b'
if ! echo "$silero_sum  Silero-LICENSE" | shasum -a 256 -c - >/dev/null 2>&1; then
    curl --retry 2 -fsSL https://raw.githubusercontent.com/snakers4/silero-vad/caddb3b7ce1dee88a14d5621a0e9a8fdeb2c2c48/LICENSE -o Silero-LICENSE.part
    echo "$silero_sum  Silero-LICENSE.part" | shasum -a 256 -c -
    mv Silero-LICENSE.part Silero-LICENSE
fi
shasum -a 256 -c <<'SUMS'
ec9f63396528f6cdd334b81620dc48c1bb9c0f6d0d1329cf3667b066a64d719b  tinylid.h
56637eb7785bbe79e38f97dc445ff47773f4f24ae1aa18bf379d1aec177962d5  tinyasr.h
cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30  TinyASR-LICENSE
SUMS
