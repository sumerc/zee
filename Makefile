.PHONY: build build-linux-amd64 build-linux-arm64 test test-whisper-encoder-attention test-integration benchmark bench-local bench-save clean bump-version release icns app libs parakeet-lib whisper-lib llama-lib download-models manifest model-release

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
TINYASR_BASE := c2e03f26442ab2e4b9e14c3919a85eede2f86d84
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
# uname, not `go env` (which takes a noticeable fraction of a second per call,
# and every make runs this); a GOOS/GOARCH set in the environment still wins.
# Under Rosetta uname reports x86_64 for an arm64 Mac, so ask go there.
HOST          := $(or $(GOOS),$(shell uname -s | tr A-Z a-z))/$(or $(GOARCH),$(shell \
  if [ "$$(sysctl -in sysctl.proc_translated 2>/dev/null)" = 1 ]; then go env GOARCH; \
  else uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/'; fi))
# go's build cache does not see the engines' C headers or the static archives a
# cgo package links ("go help cache"). So each *-lib target writes a one-line
# pin_gen.h into its own cgo package (internal/<engine>/), keyed on the
# engine's cache key below and the SHA-256 of the archives that package links.
# go hashes every header in a package directory, so a pin, patch or source
# change recompiles and relinks exactly the packages that link that engine,
# and leaves every other cgo package (Wails, malgo, systray, …) cached. The
# ZEE_*_BASE define in each cgo wrapper still keys a plain go build to the pin
# (TestCgoPins keeps those equal to the pins here).
ifeq ($(HOST),darwin/arm64)
CGO_ENV := MACOSX_DEPLOYMENT_TARGET=$(MACOS_MIN) CGO_CFLAGS=-mmacosx-version-min=$(MACOS_MIN) CGO_LDFLAGS=-mmacosx-version-min=$(MACOS_MIN)
endif

# Built engine archives are cached by content, so a new worktree, a branch
# switch back, or a CI run restores them instead of compiling C++. An entry's
# key hashes everything its archives are built from: the pins, the full
# `git diff` of each checkout (patches and hand edits alike), the cmake flags
# and the toolchain. A checkout with untracked source files bypasses the cache
# (git diff does not show them). Override the location with ZEE_LIB_CACHE=;
# an empty ZEE_LIB_CACHE= turns the cache off.
ifeq ($(shell uname),Darwin)
ZEE_LIB_CACHE ?= $(HOME)/Library/Caches/zee-libs
else
ZEE_LIB_CACHE ?= $(or $(XDG_CACHE_HOME),$(HOME)/.cache)/zee-libs
endif
# Ninja and ccache speed up a C++ rebuild when installed (brew install ninja
# ccache). They do not change what is compiled, so they stay out of the key.
CMAKE_TOOLS := $(if $(shell command -v ninja 2>/dev/null),-G Ninja) \
  $(if $(shell command -v ccache 2>/dev/null),-DCMAKE_C_COMPILER_LAUNCHER=ccache -DCMAKE_CXX_COMPILER_LAUNCHER=ccache)
CMAKE_ARCH := -DCMAKE_BUILD_TYPE=Release -DCMAKE_OSX_ARCHITECTURES=arm64 -DCMAKE_OSX_DEPLOYMENT_TARGET=$(MACOS_MIN) -DCMAKE_C_FLAGS=-mcpu=apple-m1 -DCMAKE_CXX_FLAGS=-mcpu=apple-m1
# The flags each engine is configured with, which go into its key. Absolute
# paths (the install and prefix paths below) stay out of it, so every checkout
# shares one entry: they change only the source paths in assert messages.
PARAKEET_CMAKE := -DBUILD_SHARED_LIBS=OFF -DPARAKEET_SHARED=OFF -DPARAKEET_BUILD_CLI=OFF -DPARAKEET_BUILD_SERVER=OFF \
  -DPARAKEET_WITH_CED=OFF -DPARAKEET_WITH_VOICEDETECT=OFF \
  -DPARAKEET_GGML_METAL=ON -DGGML_NATIVE=OFF -DGGML_OPENMP=OFF $(CMAKE_ARCH)
WHISPER_CMAKE := -DWHISPER_USE_SYSTEM_GGML=ON -DBUILD_SHARED_LIBS=OFF -DGGML_METAL=ON \
  -DWHISPER_BUILD_TESTS=OFF -DWHISPER_BUILD_EXAMPLES=OFF -DWHISPER_BUILD_SERVER=OFF $(CMAKE_ARCH)
LLAMA_CMAKE := -DLLAMA_USE_SYSTEM_GGML=ON -DBUILD_SHARED_LIBS=OFF -DGGML_METAL=ON \
  -DLLAMA_BUILD_COMMON=OFF -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_TOOLS=OFF \
  -DLLAMA_BUILD_EXAMPLES=OFF -DLLAMA_BUILD_SERVER=OFF -DLLAMA_BUILD_APP=OFF \
  -DLLAMA_OPENSSL=OFF $(CMAKE_ARCH)
# The ggml archives every engine links, relative to parakeet's build dir.
GGML_ARCHIVES := third_party/ggml/src/libggml.a third_party/ggml/src/libggml-cpu.a \
  third_party/ggml/src/ggml-blas/libggml-blas.a third_party/ggml/src/ggml-metal/libggml-metal.a \
  third_party/ggml/src/libggml-base.a
PARAKEET_BUILD := $(PARAKEET_DIR)/build-release
PARAKEET_OUT  := libparakeet.a $(GGML_ARCHIVES) ggml-prefix
# What each engine is configured with (lib_cached runs `cmake <these>`).
PARAKEET_CFG := -S $(PARAKEET_DIR) -B $(PARAKEET_BUILD) $(CMAKE_TOOLS) $(PARAKEET_CMAKE) -DCMAKE_INSTALL_PREFIX=$(GGML_PREFIX)
WHISPER_CFG  := -S $(WHISPER_DIR) -B $(WHISPER_DIR)/build-release $(CMAKE_TOOLS) $(WHISPER_CMAKE) -DCMAKE_PREFIX_PATH=$(GGML_PREFIX)
LLAMA_CFG    := -S $(LLAMA_DIR) -B $(LLAMA_DIR)/build-release $(CMAKE_TOOLS) $(LLAMA_CMAKE) -DCMAKE_PREFIX_PATH=$(GGML_PREFIX)
# Refresh ggml-prefix (what whisper and llama compile against) only when a
# parakeet or ggml archive was rebuilt: cmake --install re-runs ranlib on every
# installed archive, which would make whisper and llama recompile for nothing.
PARAKEET_INSTALL = if [ ! -f $$b/.zee-installed ] || [ ! -d $$b/ggml-prefix ] || [ -n "$$(cd $$b && find libparakeet.a $(GGML_ARCHIVES) -newer .zee-installed)" ]; then \
	  rm -f $$b/.zee-installed; cmake --install $$b >/dev/null && touch $$b/.zee-installed || exit 1; \
	fi;
GGML_LINKED   := $(addprefix $(PARAKEET_BUILD)/,$(GGML_ARCHIVES))
# The toolchain and the installed ggml headers + cmake package, hashed by
# parakeet-lib: what whisper and llama compile against, beyond their own tree.
GGML_ID       := $(PARAKEET_BUILD)/.zee-ggml-id
LLAMA_LIB     := $(LLAMA_DIR)/build-release/src/libllama.a

# Shell: print the inputs every engine shares (toolchain + deploy target).
# The environment is keyed by pattern, so whole classes are covered rather than
# a list that misses one: cmake's own variables (CMAKE_*, <pkg>_ROOT), the
# compiler each cmake language takes from the environment (CC, CXX, OBJC,
# OBJCXX, ASM*, FC, CUDACXX, HIPCXX, RC, SWIFTC), every *FLAGS, the compilers'
# search paths (CPATH, *INCLUDE_PATH, LIBRARY_PATH), pkg-config, and the SDK
# selection. make's and go's own flags are left out: they change with how
# make is called. The compilers are asked for arm64, the arch CMAKE_ARCH
# builds, so a Rosetta shell gets the same key as a native one.
toolchain_id = echo "$(MACOS_MIN) $$(xcrun --show-sdk-version)"; \
	env | grep -E '^(CMAKE_[A-Z_]*|[A-Za-z0-9_]*_ROOT|CC|CXX|OBJC|OBJCXX|ASM[A-Z_]*|FC|CUDACXX|CUDAHOSTCXX|HIPCXX|RC|SWIFTC|[A-Z]*FLAGS|CPATH|[A-Z_]*INCLUDE_PATH|LIBRARY_PATH|PKG_CONFIG_[A-Z_]*|SDKROOT|DEVELOPER_DIR|MACOSX_DEPLOYMENT_TARGET)=' \
	  | grep -vE '^(MAKEFLAGS|MFLAGS|GOFLAGS|CMAKE_BUILD_PARALLEL_LEVEL)=' | LC_ALL=C sort; \
	cat "$$CMAKE_TOOLCHAIN_FILE" 2>/dev/null; \
	"$${CC:-cc}" -arch arm64 --version; "$${CXX:-c++}" -arch arm64 --version; cmake --version | head -1

# Recheck the sources before publishing a build. A file saved while cmake
# runs must not put the edited archive under the original checkout's key.
# The index refresh keeps git diff fast on a fresh checkout.
source_key = for d in $(1); do \
	  git -C $$d update-index -q --refresh >/dev/null 2>&1; \
	  git -C $$d rev-parse HEAD || exit 1; \
	  git -C $$d diff --no-ext-diff --no-color --no-textconv --binary --submodule=short HEAD || exit 1; \
	done

# Shell: lib_cached,<name>,<src dirs>,<build dir>,<outputs>,<configure args>,<build cmd>,<after build>
# Expects $$key (the content key; empty bypasses the cache) and $$pin (what
# must reconfigure the build dir when it moves: the engine's pins, the
# toolchain, and for whisper and llama the ggml they compile against, since a
# restored ggml-prefix keeps old mtimes an incremental build would not notice).
# The outputs and build command join the key. Leaves <build dir> holding
# <outputs> built from exactly that key: a no-op when its .zee-cache-key stamp
# already matches, else a restore from ZEE_LIB_CACHE (an entry that does not
# restore is deleted and rebuilt), else a cmake build stored back into the cache. Entries are single tar files
# written to a temp name and renamed into place, so parallel builds never see
# half an entry. A build dir whose .zee-configure differs from the configure
# args (new flags, generator or pin) is wiped first, so a cached entry never
# holds archives built with stale flags.
lib_cached = \
	b=$(3); \
	[ -n "$(ZEE_LIB_CACHE)" ] || key=; \
	if [ -n "$$key" ]; then \
	  cache_key() { (set -o pipefail; \
	    untracked=$$(for d in $(2); do git -C $$d ls-files --others --exclude-standard || exit 1; done) || exit 1; \
	    if [ -n "$$untracked" ]; then echo "==> $(1): untracked files in the checkout, archive cache bypassed" >&2; exit 1; fi; \
	    { printf '%s\n' "$$inputs" '$(4)' '$(6)' '$(7)'; $(call source_key,$(2)); } | shasum -a 256 | cut -c1-64); }; \
	  inputs=$$key; key=$$(cache_key) || key=; \
	fi; \
	e="$(ZEE_LIB_CACHE)/$(1)-$$key.tar"; hit=; \
	if [ -n "$$key" ] && [ "$$(cat $$b/.zee-cache-key 2>/dev/null)" = "$$key" ] && (cd $$b && ls $(4) >/dev/null 2>&1); then hit=1; \
	elif [ -n "$$key" ] && [ -f "$$e" ]; then \
	  echo "==> $(1): restoring cached archives ($$(echo $$key | cut -c1-12))"; \
	  if rm -rf $$b && mkdir -p $$b && tar -xf "$$e" -C $$b && (cd $$b && ls $(4) >/dev/null); then \
	    touch -c "$$e"; echo "$$key" > $$b/.zee-cache-key; hit=1; \
	  else \
	    echo "==> $(1): $$e does not restore; deleting it and rebuilding"; rm -f "$$e"; rm -rf $$b; \
	  fi; \
	fi; \
	if [ -z "$$hit" ]; then \
	  rm -f $$b/.zee-cache-key; \
	  cfg='$(5)'; \
	  if [ "$$(cat $$b/.zee-configure 2>/dev/null)" != "$$cfg $$pin" ]; then rm -rf $$b; fi; \
	  if [ ! -f $$b/CMakeCache.txt ]; then \
	    echo "==> configuring $(1)"; \
	    eval cmake $$cfg && echo "$$cfg $$pin" > $$b/.zee-configure || exit 1; \
	  fi; \
	  env -u MAKEFLAGS -u MFLAGS $(6) -j "$${CMAKE_BUILD_PARALLEL_LEVEL:-$$(sysctl -n hw.ncpu)}" || exit 1; \
	  $(7) \
	  (cd $$b && ls $(4) >/dev/null) || { echo "==> $(1): the build did not produce $(4)"; exit 1; }; \
	  if [ -n "$$key" ]; then \
	    current=$$(cache_key) || current=; \
	    if [ "$$key" != "$$current" ]; then echo "==> $(1): sources changed during build, retry"; rm -f $$b/.zee-configure; exit 1; fi; \
	    if mkdir -p "$(ZEE_LIB_CACHE)" && t=$$(mktemp "$(ZEE_LIB_CACHE)/.zee-tmp.XXXXXX") && \
	      (cd $$b && tar -cf - $(4)) > "$$t" && mv -f "$$t" "$$e"; then echo "$$key" > $$b/.zee-cache-key; \
	    else echo "==> $(1): warning: could not store the archives in $(ZEE_LIB_CACHE)"; rm -f "$$t"; fi; \
	    /usr/bin/find -E "$(ZEE_LIB_CACHE)" -maxdepth 1 -type f -regex '.*/(parakeet|whisper|llama)-[0-9a-f]{64}\.tar' -mtime +30 -delete; \
	    find "$(ZEE_LIB_CACHE)" -maxdepth 1 -type f -name '.zee-tmp.??????' -mmin +60 -delete; \
	  fi; \
	fi

# Shell: pin_header,<cgo package dir>,<archives>. Writes <dir>/pin_gen.h from
# $$key (the engine's cache key: pins, patches, flags) and the archives' SHA-256,
# only when its content changes, so go recompiles that one package exactly
# when what it compiles against or links has changed. Go's linker hashes
# compiled objects. An unused macro rebuilds the wrapper but can skip the link.
pin_header = \
	h="static const char zee_pin_gen[] __attribute__((used)) = \"$$key-$$(cat $(2) | shasum -a 256 | cut -c1-64)\";"; \
	[ "$$(cat $(1)/pin_gen.h 2>/dev/null)" = "$$h" ] || echo "$$h" > $(1)/pin_gen.h

# zee-settings is the settings window the tray's Settings… opens; zee looks
# for it next to its own binary. Both link in parallel. Dev builds are stripped
# like release builds (-s -w); DEBUG=1 keeps the DWARF a debugger needs.
GO_LDFLAGS := -X main.version=$(VERSION)$(if $(DEBUG),, -s -w)
# Only the packaged app needs the optional Rust runtime.
.PHONY: app-build tinyasr-lib
tinyasr-lib:
	packaging/tinyasr.sh
	@key=$(TINYASR_BASE); $(call pin_header,transcriber,models/tinyasr/libtinyasr.a models/tinyasr/*.h)

app-build: tinyasr-lib
app-build: GO_LDFLAGS = -s -w -extldflags=-Wl,-dead_strip -X main.version=$(VERSION)
app-build: APP_TAGS = tinyasr
build app-build: libs download-models
	$(CGO_ENV) go build -tags "$(APP_TAGS)" -ldflags="$(GO_LDFLAGS)" -o zee & zee=$$!; \
	$(CGO_ENV) go build -tags "production $(APP_TAGS)" -ldflags="$(GO_LDFLAGS)" -o zee-settings ./cmd/zee-settings; s=$$?; \
	wait $$zee && exit $$s

# The engine archives every cgo build links. whisper-lib and llama-lib each
# need only parakeet-lib, so they build side by side. A first checkout inits
# their submodules here, one at a time: parallel inits race on .git/config.
libs:
	@if [ "$(HOST)" = darwin/arm64 ]; then \
	  for d in $(WHISPER_DIR) $(LLAMA_DIR); do \
	    [ -f $$d/CMakeLists.txt ] || git submodule update --init $$d || exit 1; \
	  done; \
	fi; \
	$(MAKE) --no-print-directory -j2 whisper-lib llama-lib

# The dev model folder `localmodels download` writes to (cmd/localmodels keeps
# the same layout). Test binaries run from a temp dir, so their default lookup
# can't find it — bench-local points ZEE_MODELS_DIR here.
MODELS_VERSION  := $(shell sed -n 's/^const Version = "\(.*\)"/\1/p' localmodel/localmodel.go)
# Absolute: `go test` runs the binary with cwd set to the package dir.
MODELS_DEV_DIR  := $(CURDIR)/models/local/$(MODELS_VERSION)

# Fetch the mandatory (PreFetch) local models into the dev folder from the
# pinned models-<Version> GitHub release. Reuses the localmodel registry +
# downloader (single source of truth) and is a per-file no-op when present.
# `localmodels download` leaves a .prefetch-stamp once every prefetch model is
# present: the SHA-256 of localmodel.go, then each model's name and size. While
# that still matches, the shell check below skips compiling the downloader.
download-models:
	@s="$(MODELS_DEV_DIR)/.prefetch-stamp"; \
	if [ -f "$$s" ] && [ "$$(head -1 "$$s")" = "$$(shasum -a 256 localmodel/localmodel.go | cut -c1-64)" ] && \
	  tail -n +2 "$$s" | { while read -r f n; do \
	    [ "$$(wc -c < "$(MODELS_DEV_DIR)/$$f" 2>/dev/null | tr -d ' ')" = "$$n" ] || exit 1; done; }; then \
	  echo "==> prefetch models present"; \
	else \
	  echo "go run ./cmd/localmodels download"; go run ./cmd/localmodels download; \
	fi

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

# Configure once (submodule init + cmake), then `cmake --build` so source
# changes recompile incrementally and relink. ggml is upstream GGML_BASE with no
# patches: PARAKEET_PATCHES removes parakeet.cpp's own ggml patching. The
# archives come from ZEE_LIB_CACHE when their key is there (see lib_cached).
# cmake --install refreshes ggml-prefix only when an archive was rebuilt.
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
	  rm -rf $(PARAKEET_BUILD) $(WHISPER_DIR)/build-release $(LLAMA_DIR)/build-release; \
	fi; \
	pats=$$(ls $(CURDIR)/$(PARAKEET_PATCHES)/*.patch 2>/dev/null); \
	if [ -n "$$pats" ]; then \
	  rpats=$$(ls -r $(CURDIR)/$(PARAKEET_PATCHES)/*.patch); \
	  if git -C $(PARAKEET_DIR) apply --reverse --check $$rpats 2>/dev/null; then :; \
	  else \
	    echo "==> applying $(PARAKEET_PATCHES)/*.patch"; \
	    git -C $(PARAKEET_DIR) checkout -q -- . && \
	    git -C $(PARAKEET_DIR) apply $$pats || exit 1; \
	    rm -rf $(PARAKEET_BUILD); \
	  fi; \
	fi; \
	tc=$$({ $(toolchain_id); } | shasum -a 256 | cut -c1-64); \
	key="parakeet $$tc $(PARAKEET_CMAKE)"; \
	pin="$(PARAKEET_BASE) $(GGML_BASE) $$tc"; \
	$(call lib_cached,parakeet,$(PARAKEET_DIR) $(GGML_DIR),$(PARAKEET_BUILD),$(PARAKEET_OUT),$(PARAKEET_CFG),cmake --build $(PARAKEET_BUILD),$(PARAKEET_INSTALL)); \
	(set -o pipefail; cd "$(GGML_PREFIX)" && \
	  { echo "$$tc"; shasum -a 256 include/*.h lib/cmake/ggml/*.cmake; } | shasum -a 256 | cut -c1-64) > $(GGML_ID) || \
	  { echo "==> cannot fingerprint ggml, bypassing dependent archive caches"; rm -f $(GGML_ID) || exit 1; }; \
	$(call pin_header,internal/parakeet,$(PARAKEET_LIB) $(GGML_LINKED) $(PARAKEET_DIR)/include/*.h $(PARAKEET_DIR)/src/*.hpp)

# Build libwhisper.a against the ggml parakeet just installed, instead of the
# copy whisper vendors. Two copies would mean duplicate ggml symbols at the cgo
# link AND — worse — whisper compiling against its own vendored headers while
# linking parakeet's archives, which is silent memory corruption rather than an
# error if the two ggml trees differ. -DWHISPER_USE_SYSTEM_GGML=ON + the prefix is what prevents both.
# Only the whisper target is built: whisper.cpp also defines a parakeet library
# zee does not use. Whisper and llama depend on the installed ggml headers,
# CMake package and toolchain. Parakeet-only edits leave those inputs unchanged.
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
	ggml=$$(cat $(GGML_ID) 2>/dev/null) || ggml=; \
	key=$${ggml:+"whisper $$ggml $(WHISPER_CMAKE)"}; \
	pin="$(WHISPER_BASE) $$ggml"; \
	$(call lib_cached,whisper,$(WHISPER_DIR),$(WHISPER_DIR)/build-release,src/libwhisper.a,$(WHISPER_CFG),cmake --build $(WHISPER_DIR)/build-release --target whisper,); \
	$(call pin_header,internal/whisper,$(WHISPER_LIB) $(GGML_LINKED) $(WHISPER_DIR)/include/*.h $(GGML_PREFIX)/include/*.h)

# Build libllama.a against the ggml parakeet installed, like whisper-lib: one
# ggml in the process. Only the llama library is built (no tools, server or
# network code).
llama-lib: parakeet-lib
	@if [ "$(HOST)" != "darwin/arm64" ]; then exit 0; fi; \
	if [ ! -f $(LLAMA_DIR)/CMakeLists.txt ]; then \
	  echo "==> initializing llama.cpp submodule (first checkout)"; \
	  git submodule update --init $(LLAMA_DIR) || exit 1; \
	fi; \
	if [ ! -e $(LLAMA_DIR)/.git ]; then \
	  echo "ERROR: $(LLAMA_DIR) is not a checkout (submodule init failed?)"; exit 1; \
	fi; \
	head=$$(git -C $(LLAMA_DIR) rev-parse HEAD); \
	if [ "$$head" != "$(LLAMA_BASE)" ]; then \
	  echo "ERROR: llama.cpp is at $$head, not $(LLAMA_BASE)."; \
	  echo "       Its ggml must match GGML_BASE: move LLAMA_BASE only to a llama.cpp"; \
	  echo "       commit whose ggml/ tree is identical to GGML_BASE."; \
	  exit 1; \
	fi; \
	$(call ggml_tree_check,$(LLAMA_DIR),$(LLAMA_BASE)); \
	ggml=$$(cat $(GGML_ID) 2>/dev/null) || ggml=; \
	key=$${ggml:+"llama $$ggml $(LLAMA_CMAKE)"}; \
	pin="$(LLAMA_BASE) $$ggml"; \
	$(call lib_cached,llama,$(LLAMA_DIR),$(LLAMA_DIR)/build-release,src/libllama.a,$(LLAMA_CFG),cmake --build $(LLAMA_DIR)/build-release --target llama,); \
	$(call pin_header,internal/llama,$(LLAMA_LIB) $(GGML_LINKED) $(LLAMA_DIR)/include/*.h $(GGML_PREFIX)/include/*.h)

build-linux-amd64:
	GOOS=linux GOARCH=amd64 go build -ldflags="-X main.version=$(VERSION) -s -w" -o zee-linux-amd64

build-linux-arm64:
	GOOS=linux GOARCH=arm64 go build -ldflags="-X main.version=$(VERSION) -s -w" -o zee-linux-arm64

test: libs
	$(CGO_ENV) go test -race -v ./...

ifeq ($(HOST),darwin/arm64)
test: test-whisper-encoder-attention

test-whisper-encoder-attention: libs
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

test-integration: libs
	ZEE_MODELS_DIR="$${ZEE_MODELS_DIR:-$(MODELS_DEV_DIR)}" $(CGO_ENV) go test -race -v -count=1 -run '^TestTranscribeKnownClips$$' ./internal/whisper
	@tmp=$$(mktemp -d) && \
	$(CGO_ENV) go build -o "$$tmp/zee-test-bin" . && \
	ZEE_TEST_BIN="$$tmp/zee-test-bin" $(CGO_ENV) go test -race -tags integration -v -timeout 600s -count=1 ./test/ ; \
	status=$$? ; rm -rf "$$tmp" ; exit $$status

icns:
	packaging/mkicns.sh packaging/appicon.png

app: app-build icns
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
setup-test: libs icns download-models
	$(CGO_ENV) bash packaging/setup-test.sh

# Same disposable identity, no production downloads, swaps or permission changes.
.PHONY: update-test
update-test: libs icns download-models
	$(CGO_ENV) bash packaging/setup-test.sh --update-preview
