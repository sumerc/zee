.PHONY: build build-linux-amd64 build-linux-arm64 test test-whisper-encoder-attention test-integration benchmark bench-local bench-save clean bump-version release icns app parakeet-lib whisper-lib llama-lib download-models manifest model-release

# --match 'v*' keeps model-release tags (models-vN) out of the app version.
VERSION ?= $(shell git describe --tags --match 'v*' --always --dirty 2>/dev/null || echo "dev")

# Local STT (Parakeet) is a darwin/arm64-only cgo feature. On that host we build
# the static parakeet.cpp + ggml archives first and stamp the macOS deploy
# target; everywhere else the no-cgo stub is compiled and these are no-ops.
MACOS_MIN     := 11.0
PARAKEET_DIR  := third_party/parakeet.cpp
PARAKEET_LIB  := $(PARAKEET_DIR)/build-release/libparakeet.a
# Whisper links the SAME ggml parakeet builds (one ggml in the process: upstream
# GGML_BASE, no patches — see whisper-lib). GGML_PREFIX is where parakeet's build is
# installed so whisper's find_package(ggml) can resolve it; nothing leaves the
# repo, it is a plain copy into the gitignored build dir.
GGML_PREFIX   := $(CURDIR)/$(PARAKEET_DIR)/build-release/ggml-prefix
# ggml is shared: parakeet.cpp builds it from its nested submodule and whisper.cpp
# links that same build (two ggml copies cannot be statically linked together).
# zee pins it here instead of taking parakeet.cpp's own pin, so a ggml bump does
# not wait for a parakeet.cpp release. parakeet-lib moves the nested checkout to
# this commit before configuring. It is tag v1.0.0, the ggml that whisper.cpp
# v1.9.6 (WHISPER_BASE) vendors.
GGML_DIR      := third_party/parakeet.cpp/third_party/ggml
GGML_BASE     := 417a024b4fb6bc3116d41af7c067166a039bdf12
# In-tree patches to parakeet.cpp, applied as one set like the whisper ones.
PARAKEET_PATCHES := patches/parakeet.cpp
# The parakeet.cpp commit zee builds. It must equal the superproject's gitlink
# for the submodule: parakeet-lib stops on a mismatch, so a submodule bump also
# moves this line. It is here, not only in the gitlink, so the cgo cache key
# below and TestCgoPins read every pin from this file.
PARAKEET_BASE := 01abde80dd018570f7590bf59fcb46a495e8c0c2
WHISPER_DIR  := third_party/whisper.cpp
WHISPER_LIB   := $(WHISPER_DIR)/build-release/src/libwhisper.a
# In-tree patches applied to the pinned whisper.cpp checkout before it builds.
# whisper-lib treats them as one set: if the set is not fully applied (a
# `git submodule update` reset the checkout, or a branch switch left a different
# set behind), it restores pristine sources and applies the whole set.
# Applying touches the sources, so the cmake build below recompiles them.
WHISPER_PATCHES := patches/whisper.cpp
# The upstream commit those patches were written and benchmarked against.
# `git apply` only matches context lines, so a patch can still apply cleanly onto
# a restructured encode path and be quietly wrong — a correct-but-slow build that
# no test can distinguish from a fast one. Bumping the submodule therefore has to
# stop the build until a human re-validates and moves this pin.
WHISPER_BASE  := 96ec4d9823e9d0211944172da35f9f29134af990
# llama.cpp runs the local post-transcribe model and links the same ggml too
# (-DLLAMA_USE_SYSTEM_GGML=ON). Its pin must be a llama.cpp commit whose
# vendored ggml has the same version as GGML_BASE, or libllama compiles against
# a ggml API that is not the one it links. Move LLAMA_BASE together with
# GGML_BASE. A version match is not enough: llama.cpp changes its ggml/ between
# ggml version bumps, so later commits with the same version can call ggml API
# that GGML_BASE does not have. This pin is tag v1.0.0, whose ggml/ is identical
# to GGML_BASE.
LLAMA_DIR     := third_party/llama.cpp
LLAMA_BASE    := b1b770d90d94cad9e9ea5b993bdbc383a522fb28
HOST          := $(shell go env GOOS)/$(shell go env GOARCH)
# go's build cache does not see the engines' C headers ("go help cache"), so
# after a pin or patch move it would link cgo objects compiled against the old
# headers. ZEE_PINS puts every pin and a hash of the patch sets into
# CGO_CFLAGS, which is part of the cache key, so every go command this
# Makefile runs recompiles the cgo packages when one moves. The ZEE_*_BASE
# define in each cgo wrapper does the same for a plain go build/test/run
# (TestCgoPins keeps those equal to the pins here).
ifeq ($(HOST),darwin/arm64)
ZEE_PATCHES := $(shell cat $(WHISPER_PATCHES)/*.patch $(PARAKEET_PATCHES)/*.patch | shasum | cut -c1-12)
ZEE_PINS    := $(GGML_BASE)-$(WHISPER_BASE)-$(LLAMA_BASE)-$(PARAKEET_BASE)-$(ZEE_PATCHES)
CGO_ENV := MACOSX_DEPLOYMENT_TARGET=$(MACOS_MIN) CGO_CFLAGS='-mmacosx-version-min=$(MACOS_MIN) -DZEE_PINS=$(ZEE_PINS)' CGO_LDFLAGS=-mmacosx-version-min=$(MACOS_MIN)
endif

# zee-settings is the settings window the tray's Settings… opens; zee looks
# for it next to its own binary.
build: whisper-lib llama-lib download-models
	$(CGO_ENV) go build -ldflags="-X main.version=$(VERSION)" -o zee
	$(CGO_ENV) go build -tags production -ldflags="-X main.version=$(VERSION)" -o zee-settings ./cmd/zee-settings

# The dev model folder `localmodels download` writes to (cmd/localmodels keeps
# the same layout). Test binaries run from a temp dir, so their default lookup
# can't find it — bench-local points ZEE_MODELS_DIR here.
MODELS_VERSION  := $(shell sed -n 's/^const Version = "\(.*\)"/\1/p' localmodel/localmodel.go)
# Absolute: `go test` runs the binary with cwd set to the package dir.
MODELS_DEV_DIR  := $(CURDIR)/models/local/$(MODELS_VERSION)

# Fetch the mandatory (PreFetch) local models into the dev folder from the
# pinned models-<Version> GitHub release. Reuses the localmodel registry +
# downloader (single source of truth) and is a per-file no-op when present.
download-models:
	go run ./cmd/localmodels download

# Regenerate localmodel/manifest.txt (the bash-readable projection of the
# registry that install.sh reads) from localmodel.go. Commit the result;
# TestManifestUpToDate fails if it drifts.
manifest:
	go run ./cmd/localmodels manifest > localmodel/manifest.txt
	@echo "==> localmodel/manifest.txt regenerated — commit it"

# ggml_tree_check,<dir>,<commit>: fail unless the ggml/ that <dir> vendors at
# <commit> has the same src/ and include/ trees as GGML_BASE. whisper.cpp and
# llama.cpp compile against GGML_BASE's headers and link its archives, so a
# vendored ggml that differs means they were written for another ggml API (a
# matching version number is not enough: llama.cpp changes its ggml/ between
# version bumps).
ggml_tree_check = for d in src include; do \
	  if [ "$$(git -C $(1) rev-parse $(2):ggml/$$d 2>/dev/null)" != "$$(git -C $(GGML_DIR) rev-parse $(GGML_BASE):$$d)" ]; then \
	    echo "ERROR: $(1) at $(2) vendors a ggml/$$d that differs from GGML_BASE ($(GGML_BASE))."; \
	    echo "       Pin a commit whose ggml/ is identical to GGML_BASE."; \
	    exit 1; \
	  fi; \
	done

# Configure once (submodule init + cmake), then always `cmake --build` so source
# changes recompile incrementally and relink — a no-op when nothing changed.
# ggml is upstream GGML_BASE with no patches: PARAKEET_PATCHES removes
# parakeet.cpp's own ggml patching. After a submodule bump, delete build-release
# to force a reconfigure.
parakeet-lib:
	@if [ "$(HOST)" != "darwin/arm64" ]; then exit 0; fi; \
	if [ ! -f $(PARAKEET_DIR)/CMakeLists.txt ]; then \
	  echo "==> initializing parakeet.cpp submodule (first checkout)"; \
	  git submodule update --init --recursive $(PARAKEET_DIR); \
	fi; \
	link=$$(git rev-parse :$(PARAKEET_DIR) 2>/dev/null); \
	if [ -n "$$link" ] && [ "$$link" != "$(PARAKEET_BASE)" ]; then \
	  echo "ERROR: the parakeet.cpp submodule is pinned at $$link, but PARAKEET_BASE is $(PARAKEET_BASE)."; \
	  echo "       Move them together: set PARAKEET_BASE in the Makefile to the submodule's commit."; \
	  exit 1; \
	fi; \
	if [ "$$(git -C $(PARAKEET_DIR) rev-parse HEAD)" != "$(PARAKEET_BASE)" ]; then \
	  echo "ERROR: parakeet.cpp is at $$(git -C $(PARAKEET_DIR) rev-parse HEAD), but zee pins $(PARAKEET_BASE)."; \
	  echo "       Run: git submodule update --recursive $(PARAKEET_DIR)"; \
	  exit 1; \
	fi; \
	if [ ! -e $(GGML_DIR)/.git ]; then \
	  echo "ERROR: $(GGML_DIR) is not a checkout (submodule init failed?)"; exit 1; \
	fi; \
	if [ "$$(git -C $(GGML_DIR) rev-parse HEAD)" != "$(GGML_BASE)" ]; then \
	  echo "==> moving ggml to $(GGML_BASE) (zee's pin, not parakeet.cpp's)"; \
	  git -C $(GGML_DIR) cat-file -e $(GGML_BASE)^{commit} 2>/dev/null || \
	    git -C $(GGML_DIR) fetch --depth 1 origin $(GGML_BASE) || exit 1; \
	  git -C $(GGML_DIR) checkout -f -q $(GGML_BASE) || exit 1; \
	  rm -rf $(PARAKEET_DIR)/build-release $(WHISPER_DIR)/build-release $(LLAMA_DIR)/build-release; \
	fi; \
	pats=$$(ls $(CURDIR)/$(PARAKEET_PATCHES)/*.patch 2>/dev/null); \
	if [ -n "$$pats" ]; then \
	  rpats=$$(ls -r $(CURDIR)/$(PARAKEET_PATCHES)/*.patch); \
	  if git -C $(PARAKEET_DIR) apply --reverse --check $$rpats 2>/dev/null; then :; \
	  else \
	    echo "==> applying $(PARAKEET_PATCHES)/*.patch"; \
	    git -C $(PARAKEET_DIR) checkout -q -- . && \
	    git -C $(PARAKEET_DIR) apply $$pats || exit 1; \
	    rm -rf $(PARAKEET_DIR)/build-release; \
	  fi; \
	fi; \
	if [ ! -d $(PARAKEET_DIR)/build-release ]; then \
	  echo "==> configuring parakeet.cpp (one-time)"; \
	  cmake -S $(PARAKEET_DIR) -B $(PARAKEET_DIR)/build-release \
	    -DBUILD_SHARED_LIBS=OFF -DPARAKEET_SHARED=OFF -DPARAKEET_BUILD_CLI=OFF -DPARAKEET_BUILD_SERVER=OFF \
	    -DPARAKEET_WITH_CED=OFF -DPARAKEET_WITH_VOICEDETECT=OFF \
	    -DPARAKEET_GGML_METAL=ON -DGGML_NATIVE=OFF -DGGML_OPENMP=OFF -DGGML_CCACHE=OFF \
	    -DCMAKE_OSX_DEPLOYMENT_TARGET=$(MACOS_MIN) \
	    -DCMAKE_INSTALL_PREFIX=$(GGML_PREFIX) \
	    -DCMAKE_C_FLAGS="-mcpu=apple-m1" -DCMAKE_CXX_FLAGS="-mcpu=apple-m1"; \
	fi && \
	cmake --build $(PARAKEET_DIR)/build-release -j && \
	cmake --install $(PARAKEET_DIR)/build-release >/dev/null

# Build libwhisper.a against the ggml parakeet just installed, instead of the
# copy whisper vendors. Two copies would mean duplicate ggml symbols at the cgo
# link AND — worse — whisper compiling against its own vendored headers while
# linking parakeet's archives, which is silent memory corruption rather than an
# error if the two ggml trees differ. -DWHISPER_USE_SYSTEM_GGML=ON + the prefix is what prevents both.
whisper-lib: parakeet-lib
	@if [ "$(HOST)" != "darwin/arm64" ]; then exit 0; fi; \
	if [ ! -f $(WHISPER_DIR)/CMakeLists.txt ]; then \
	  echo "==> initializing whisper.cpp submodule (first checkout)"; \
	  git submodule update --init --recursive $(WHISPER_DIR); \
	fi; \
	if [ ! -e $(WHISPER_DIR)/.git ]; then \
	  echo "ERROR: $(WHISPER_DIR) is not a checkout (submodule init failed?)"; exit 1; \
	fi; \
	head=$$(git -C $(WHISPER_DIR) rev-parse HEAD); \
	if [ "$$head" != "$(WHISPER_BASE)" ]; then \
	  echo "ERROR: whisper.cpp is at $$head"; \
	  echo "       but $(WHISPER_PATCHES)/*.patch were validated against $(WHISPER_BASE)."; \
	  echo ""; \
	  echo "  git apply checks context lines, not meaning: these patches may still apply"; \
	  echo "  cleanly onto a moved encode path and silently stop working. Re-validate"; \
	  echo "  against the new commit (the WHISPER_BASE override lets the build through):"; \
	  echo "    make whisper-lib WHISPER_BASE=$$head"; \
	  echo "    ZEE_AC_DEBUG=1 ZEE_MODELS_DIR=$(MODELS_DEV_DIR) $(CGO_ENV) go test -count=1 ./internal/whisper -run FaultMatrix -v   # H must PASS, not SKIP"; \
	  echo "    make bench-local WHISPER_BASE=$$head                                    # auto ~= forced"; \
	  echo "  then regenerate the patch and set WHISPER_BASE to $$head here."; \
	  exit 1; \
	fi; \
	$(call ggml_tree_check,$(WHISPER_DIR),$(WHISPER_BASE)); \
	pats=$$(ls $(CURDIR)/$(WHISPER_PATCHES)/*.patch 2>/dev/null); \
	if [ -n "$$pats" ]; then \
	  rpats=$$(ls -r $(CURDIR)/$(WHISPER_PATCHES)/*.patch); \
	  if git -C $(WHISPER_DIR) apply --reverse --check $$rpats 2>/dev/null; then :; \
	  else \
	    echo "==> applying $(WHISPER_PATCHES)/*.patch"; \
	    git -C $(WHISPER_DIR) checkout -q -- . && \
	    git -C $(WHISPER_DIR) apply $$pats || exit 1; \
	  fi; \
	fi; \
	if [ ! -d $(WHISPER_DIR)/build-release ]; then \
	  echo "==> configuring whisper.cpp (one-time)"; \
	  cmake -S $(WHISPER_DIR) -B $(WHISPER_DIR)/build-release \
	    -DWHISPER_USE_SYSTEM_GGML=ON -DCMAKE_PREFIX_PATH=$(GGML_PREFIX) \
	    -DBUILD_SHARED_LIBS=OFF -DGGML_METAL=ON \
	    -DWHISPER_BUILD_TESTS=OFF -DWHISPER_BUILD_EXAMPLES=OFF \
	    -DWHISPER_BUILD_SERVER=OFF \
	    -DCMAKE_OSX_DEPLOYMENT_TARGET=$(MACOS_MIN) \
	    -DCMAKE_C_FLAGS="-mcpu=apple-m1" -DCMAKE_CXX_FLAGS="-mcpu=apple-m1"; \
	fi && \
	cmake --build $(WHISPER_DIR)/build-release -j

# Build libllama.a against the ggml parakeet installed, like whisper-lib: one
# ggml in the process. Only the llama library is built (no tools, server or
# network code).
llama-lib: parakeet-lib
	@if [ "$(HOST)" != "darwin/arm64" ]; then exit 0; fi; \
	if [ ! -f $(LLAMA_DIR)/CMakeLists.txt ]; then \
	  echo "==> initializing llama.cpp submodule (first checkout)"; \
	  git submodule update --init $(LLAMA_DIR); \
	fi; \
	head=$$(git -C $(LLAMA_DIR) rev-parse HEAD); \
	if [ "$$head" != "$(LLAMA_BASE)" ]; then \
	  echo "ERROR: llama.cpp is at $$head, not $(LLAMA_BASE)."; \
	  echo "       Its ggml must match GGML_BASE: move LLAMA_BASE only to a llama.cpp"; \
	  echo "       commit whose ggml/ tree is identical to GGML_BASE, then delete"; \
	  echo "       $(LLAMA_DIR)/build-release and rebuild."; \
	  exit 1; \
	fi; \
	$(call ggml_tree_check,$(LLAMA_DIR),$(LLAMA_BASE)); \
	if [ ! -d $(LLAMA_DIR)/build-release ]; then \
	  echo "==> configuring llama.cpp (one-time)"; \
	  cmake -S $(LLAMA_DIR) -B $(LLAMA_DIR)/build-release \
	    -DLLAMA_USE_SYSTEM_GGML=ON -DCMAKE_PREFIX_PATH=$(GGML_PREFIX) \
	    -DBUILD_SHARED_LIBS=OFF -DGGML_METAL=ON \
	    -DLLAMA_BUILD_COMMON=OFF -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_TOOLS=OFF \
	    -DLLAMA_BUILD_EXAMPLES=OFF -DLLAMA_BUILD_SERVER=OFF -DLLAMA_BUILD_APP=OFF \
	    -DLLAMA_OPENSSL=OFF \
	    -DCMAKE_OSX_DEPLOYMENT_TARGET=$(MACOS_MIN) \
	    -DCMAKE_C_FLAGS="-mcpu=apple-m1" -DCMAKE_CXX_FLAGS="-mcpu=apple-m1"; \
	fi && \
	cmake --build $(LLAMA_DIR)/build-release --target llama -j

build-linux-amd64:
	GOOS=linux GOARCH=amd64 go build -ldflags="-X main.version=$(VERSION) -s -w" -o zee-linux-amd64

build-linux-arm64:
	GOOS=linux GOARCH=arm64 go build -ldflags="-X main.version=$(VERSION) -s -w" -o zee-linux-arm64

test: whisper-lib llama-lib
	$(CGO_ENV) go test -race -v ./...

ifeq ($(HOST),darwin/arm64)
test: test-whisper-encoder-attention

test-whisper-encoder-attention: whisper-lib
	@set -e; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	$(CXX) -std=c++17 -O2 -mmacosx-version-min=$(MACOS_MIN) -DWHISPER_VERSION='"test"' \
		-I"$(WHISPER_DIR)/src" -I"$(WHISPER_DIR)/include" -I"$(GGML_PREFIX)/include" \
		internal/whisper/testdata/encoder-attention.cpp "$(WHISPER_LIB)" \
		-L"$(GGML_PREFIX)/lib" -lggml -lggml-cpu -lggml-blas -lggml-metal -lggml-base \
		-framework Accelerate -framework Metal -framework MetalKit -framework Foundation \
		-o "$$tmp/encoder-attention"; \
	"$$tmp/encoder-attention"
endif

benchmark: build
	@test -n "$(WAV)" || (echo "Usage: make benchmark WAV=file.wav [RUNS=5]" && exit 1)
	@if [ -f .env ]; then export $$(grep -v '^#' .env | xargs); fi; \
	./zee -benchmark $(WAV) -runs $(or $(RUNS),3)

# Isolated local-inference benchmark (no capture/encode/network): each clip x
# each downloaded model, reporting ns/op plus a realtime factor (xRT). WAV is a
# file or a directory of clips (16 kHz mono 16-bit), default test/data/short.wav
# — e.g. WAV="$$HOME/Library/Application Support/zee/samples" to benchmark your
# own saved recordings. Pipe to a file and compare runs with benchstat.
bench-local: whisper-lib download-models
	ZEE_BENCH_WAV="$(WAV)" ZEE_MODELS_DIR="$(MODELS_DEV_DIR)" $(CGO_ENV) go test ./internal/localbench \
		-run '^$$' -bench BenchmarkTranscribe -benchtime $(or $(RUNS),3)x -v

# Append a bench-local run to BENCH_FILE as a labelled per-machine baseline
# block, so results from several machines accumulate in one comparable file.
# Same WAV=/RUNS= options as bench-local; one invocation = one block.
BENCH_FILE ?= benchmark.txt
bench-save: whisper-lib download-models
	@test -f "$(BENCH_FILE)" || { \
	  echo "# zee — local (Parakeet + Whisper) inference baselines"; \
	  echo "#"; \
	  echo "# One block per machine+corpus, appended by: make bench-save [WAV=...] [RUNS=n]"; \
	  echo "# Isolated local inference (model load + Transcribe) — no capture, encode or network."; \
	  echo "#"; \
	  echo "# xRT = realtime factor: audio seconds processed per wall second (higher is faster)."; \
	  echo "# Compare two runs with: benchstat old.txt $(BENCH_FILE)"; \
	} > "$(BENCH_FILE)"
	@{ \
	  echo ""; \
	  echo "################################################################################"; \
	  if [ "$$(uname)" = Darwin ]; then \
	    echo "## MACHINE:  $$(sysctl -n machdep.cpu.brand_string), $$(sysctl -n hw.ncpu) cores, $$(($$(sysctl -n hw.memsize)/1073741824)) GB RAM, macOS $$(sw_vers -productVersion)"; \
	  else \
	    echo "## MACHINE:  $$(uname -sm)"; \
	  fi; \
	  echo "## CORPUS:   $(or $(WAV),test/data/short.wav)"; \
	  echo "## RUNS:     $(or $(RUNS),3)"; \
	  echo "## COMMIT:   $$(git rev-parse --short HEAD 2>/dev/null)$$(git diff --quiet 2>/dev/null || echo ' (dirty)')"; \
	  echo "## MODELS:   $(MODELS_VERSION)"; \
	  echo "## DATE:     $$(date '+%Y-%m-%dT%H:%M:%S%z')"; \
	  echo "################################################################################"; \
	  echo ""; \
	} >> "$(BENCH_FILE)"
	@ZEE_BENCH_WAV="$(WAV)" ZEE_MODELS_DIR="$(MODELS_DEV_DIR)" $(CGO_ENV) go test ./internal/localbench \
		-run '^$$' -bench BenchmarkTranscribe -benchtime $(or $(RUNS),3)x -v 2>&1 \
		| grep -vE 'duplicate librar|Backend using device' >> "$(BENCH_FILE)"
	@echo "appended a baseline block to $(BENCH_FILE)"

test-integration: whisper-lib llama-lib
	ZEE_MODELS_DIR="$${ZEE_MODELS_DIR:-$(MODELS_DEV_DIR)}" $(CGO_ENV) go test -race -v -count=1 -run '^TestTranscribeKnownClips$$' ./internal/whisper
	@tmp=$$(mktemp -d) && \
	$(CGO_ENV) go build -o "$$tmp/zee-test-bin" . && \
	ZEE_TEST_BIN="$$tmp/zee-test-bin" $(CGO_ENV) go test -race -tags integration -v -timeout 600s -count=1 ./test/ ; \
	status=$$? ; rm -rf "$$tmp" ; exit $$status

icns:
	packaging/mkicns.sh packaging/appicon.png

app: build icns
	packaging/mkdmg.sh zee $(VERSION) Zee-$(VERSION).dmg

# Exercise the packaged release in isolation. Use a valid version even from
# an untagged checkout. check-dmg also runs against the release job's own DMG.
.PHONY: dmg-test check-dmg
dmg-test: VERSION = v0.0.1-local
dmg-test: app
	$(MAKE) check-dmg VERSION=$(VERSION)

check-dmg:
	@test -s "Zee-$(VERSION).dmg"
	ZEE_TEST_DMG="$(CURDIR)/Zee-$(VERSION).dmg" ZEE_TEST_VERSION="$(VERSION)" $(CGO_ENV) go test -count=1 -v -run '^Test(StageReleaseDMG|RejectBadDownload|RestartFailureRestoresApp|FailedRollbackSurvivesNextUpdate)$$' ./update

clean:
	rm -f zee zee-settings Zee-*.dmg

bump-version:
	@branch=$$(git rev-parse --abbrev-ref HEAD); \
	if [ "$$branch" != "main" ]; then echo "ERROR: must be on main branch" && exit 1; fi; \
	ver="$(VER)"; \
	if [ -z "$$ver" ]; then echo "usage: make bump-version VER=0.3.7" && exit 1; fi; \
	latest=$$(git tag --sort=-v:refname | head -1); \
	claude -p "Look at the git log from tag $$latest to HEAD. Write a CHANGELOG.md entry for Zee version v$$ver in this exact format: ## v$$ver, blank line, then concise '- ' bullets only. No Added/Changed/Fixed headings. Skip merge commits and CI-only changes. Output ONLY the changelog entry, no code fences." > /tmp/zee-changelog-entry; \
	echo "" >> /tmp/zee-changelog-entry; \
	sed -i '' '/^## Unreleased/r /tmp/zee-changelog-entry' CHANGELOG.md; \
	rm -f /tmp/zee-changelog-entry; \
	echo "CHANGELOG.md updated — review and edit as needed"

# Publish the offline Parakeet GGUF models as an immutable, never-"latest"
# GitHub release. Prereq: each .gguf's entry (Filename + SHA256) already exists
# in localmodel.go. Copy the ggufs into a folder, then:
#   make model-release MODELS_DIR=./out MODELS_TAG=models-v3
# It regenerates the manifest, verifies the local ggufs against the registry's
# SHA256s, and uploads them with --latest=false so the app-release "latest"
# pointer is never hijacked. install.sh reads localmodel/manifest.txt (from main)
# for filenames + hashes + prefetch flags — nothing is hardcoded there. Adopting
# the models is a separate commit: localmodel.go + the regenerated manifest.txt
# (+ Version / install.sh MODELS_TAG if the tag changed).
model-release: manifest
	@test -n "$(MODELS_TAG)" || (echo "usage: make model-release MODELS_DIR=./dir MODELS_TAG=models-vN" && exit 1)
	@test -d "$(MODELS_DIR)" || (echo "ERROR: MODELS_DIR '$(MODELS_DIR)' not found" && exit 1)
	@ls "$(MODELS_DIR)"/*.gguf "$(MODELS_DIR)"/*.bin >/dev/null 2>&1 || (echo "ERROR: no .gguf/.bin files in $(MODELS_DIR)" && exit 1)
	@case "$(MODELS_TAG)" in models-*) ;; *) echo "ERROR: MODELS_TAG must start with 'models-'" && exit 1;; esac
	@echo "==> verifying $(MODELS_DIR) model files against the localmodel registry..."
	@cd "$(MODELS_DIR)" && for f in *.gguf *.bin; do \
	  [ -f "$$f" ] || continue; \
	  want=$$(awk -v f="$$f" '$$1==f {print $$2}' "$(CURDIR)/localmodel/manifest.txt"); \
	  test -n "$$want" || { echo "ERROR: $$f is not in localmodel.go — add its entry first" && exit 1; }; \
	  got=$$(shasum -a 256 "$$f" | awk '{print $$1}'); \
	  test "$$want" = "$$got" || { echo "ERROR: $$f sha mismatch (registry $$want, file $$got)" && exit 1; }; \
	  echo "  ok $$f"; \
	done
	cd "$(MODELS_DIR)" && gh release create "$(MODELS_TAG)" --repo sumerc/zee --latest=false \
	  --title "Local STT $(MODELS_TAG)" \
	  --notes "Model files for zee local STT: NVIDIA NeMo Parakeet GGUF (CC-BY-4.0) and OpenAI Whisper ggml (MIT)." \
	  $$(ls *.gguf *.bin 2>/dev/null)
	@echo "==> published $(MODELS_TAG) (not marked latest)."
	@echo "==> commit: localmodel.go + localmodel/manifest.txt (+ install.sh MODELS_TAG if bumped)."

release:
	@branch=$$(git rev-parse --abbrev-ref HEAD); \
	if [ "$$branch" != "main" ]; then echo "ERROR: must be on main branch" && exit 1; fi; \
	ver="$(VER)"; \
	if [ -z "$$ver" ]; then echo "usage: make release VER=0.3.7" && exit 1; fi; \
	grep -q "^## v$$ver$$" CHANGELOG.md || (echo "ERROR: v$$ver missing from CHANGELOG.md — run make bump-version first" && exit 1); \
	git diff --quiet || (echo "ERROR: working tree has uncommitted changes" && exit 1); \
	git diff --cached --quiet || (echo "ERROR: index has staged changes" && exit 1); \
	notes=$$(awk "/^## v$$ver$$/{found=1; next} /^## /{if(found) exit} found{print}" CHANGELOG.md | sed '/^$$/d'); \
	echo ""; \
	echo "v$$ver Release Notes:"; \
	echo ""; \
	echo "$$notes"; \
	echo ""; \
	read -p "create and push tag v$$ver? [y/N] " confirm; \
	case "$$confirm" in y|Y) ;; *) echo "aborted" && exit 1;; esac; \
	git tag -a "v$$ver" -m "v$$ver"; \
	git push origin "v$$ver"

# Standalone first-run rehearsal. Launch it again from Finder for a fresh run.
.PHONY: setup-test
setup-test: whisper-lib llama-lib icns download-models
	$(CGO_ENV) bash packaging/setup-test.sh

# Same disposable identity, no production downloads, swaps or permission changes.
.PHONY: update-test
update-test: whisper-lib llama-lib icns download-models
	$(CGO_ENV) bash packaging/setup-test.sh --update-preview
