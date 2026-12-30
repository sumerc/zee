package whisper_test

import (
	"bytes"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// ggmlPath is the ggml checkout nested in the parakeet.cpp submodule. zee pins
// it with GGML_BASE in the Makefile, not through parakeet.cpp's own pin, and
// whisper.cpp and llama.cpp build against that same ggml.
//
// A `git submodule update` silently moves the checkout back to parakeet.cpp's
// pin, and whisper would then either fail to compile or (worse) compile against
// shifted struct layouts. This test turns that into one explicit failure
// instead of a wall of C++ errors.
const ggmlPath = "third_party/parakeet.cpp/third_party/ggml"

// makeVar reads a pin such as GGML_BASE from the Makefile, the single source
// of truth for which engine commits zee builds.
func makeVar(t *testing.T, name string) string {
	for _, line := range makefileLines(t) {
		if v, ok := strings.CutPrefix(line, name+" "); ok {
			return strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(v), ":="))
		}
	}
	t.Fatalf("%s not found in Makefile", name)
	return ""
}

// makefileLines returns the Makefile's lines with backslash-continued lines
// joined, so a multi-line value or recipe line reads whole.
func makefileLines(t *testing.T) []string {
	b, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	return strings.Split(strings.ReplaceAll(string(b), "\\\n", " "), "\n")
}

// hashedInputs returns the files make hashes into <pkg>/pin_gen.h: the
// arguments of its pin_header call (archives and header globs), with $(VAR)s
// expanded from the Makefile and repo-relative.
func hashedInputs(t *testing.T, pkg string) map[string]bool {
	call := "$(call pin_header," + pkg + ","
	for _, line := range makefileLines(t) {
		_, args, ok := strings.Cut(line, call)
		if !ok {
			continue
		}
		args = strings.TrimSuffix(strings.TrimSpace(args), ")") // the call ends its line
		out := map[string]bool{}
		for _, f := range strings.Fields(expand(t, args)) {
			out[strings.TrimPrefix(f, "./")] = true
		}
		return out
	}
	t.Fatalf("no %s...) in the Makefile", call)
	return nil
}

// expand replaces each $(VAR) with its Makefile value until none is left.
// GGML_LINKED, an $(addprefix), is spelled out from GGML_ARCHIVES.
func expand(t *testing.T, s string) string {
	for i := 0; i < 100 && strings.Contains(s, "$("); i++ {
		start := strings.Index(s, "$(")
		end := strings.Index(s[start:], ")")
		name := s[start+2 : start+end]
		var v string
		switch name {
		case "CURDIR": // make's own; the paths compared here are repo-relative
			v = "."
		case "GGML_LINKED":
			for _, a := range strings.Fields(makeVar(t, "GGML_ARCHIVES")) {
				v += " $(PARAKEET_BUILD)/" + a
			}
		default:
			v = makeVar(t, name)
		}
		s = s[:start] + v + s[start+end+1:]
	}
	return s
}

func ggmlBase(t *testing.T) string { return makeVar(t, "GGML_BASE") }

// TestCgoPins checks the ZEE_*_BASE define in each cgo wrapper matches the
// engine pin in the Makefile. The define is there so go's build cache, which
// does not see the C headers, recompiles the wrapper when the engine moves
// (make's pin_gen.h does the same for patches, sources and archives); a stale
// define links a wrapper built against the old headers (for llama.cpp that
// broke context creation). Every pin is read from the Makefile, a file
// go's test cache tracks, so a cached PASS cannot replay after a pin moves.
//
// It also checks what make's pin_gen.h relies on: each wrapper includes it, and
// every archive it links and every -I directory it compiles against is hashed
// into it by the package's pin_header call in the Makefile. An input not
// hashed would let a changed archive or header reuse stale cached cgo objects.
func TestCgoPins(t *testing.T) {
	for _, c := range []struct{ file, define, pin, pkg string }{
		{"../../transcriber/tinyasr_darwin_arm64.go", "ZEE_TINYASR_BASE", "TINYASR_BASE", "transcriber"},
		{"whisper.go", "ZEE_WHISPER_BASE", "WHISPER_BASE", "internal/whisper"},
		{"../llama/llama.go", "ZEE_LLAMA_BASE", "LLAMA_BASE", "internal/llama"},
		{"../parakeet/parakeet.go", "ZEE_PARAKEET_BASE", "PARAKEET_BASE", "internal/parakeet"},
	} {
		hashed := hashedInputs(t, c.pkg)
		want := makeVar(t, c.pin)
		b, err := os.ReadFile(c.file)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		if !strings.Contains(src, "-D"+c.define+"="+want+"\n") {
			t.Errorf("%s: set `#cgo CFLAGS: -D%s=%s` (%s in the Makefile)", c.file, c.define, want, c.pin)
		}
		if !strings.Contains(src, `#include "pin_gen.h"`) {
			t.Errorf("%s: must #include \"pin_gen.h\" so go's cache sees engine changes", c.file)
		}
		root := "${SRCDIR}/" + strings.Repeat("../", strings.Count(c.pkg, "/")+1)
		for _, line := range strings.Split(src, "\n") {
			if lib, ok := strings.CutPrefix(line, "#cgo LDFLAGS: "+root); ok && strings.HasSuffix(lib, ".a") && !hashed[lib] {
				t.Errorf("%s links %s, which make's pin_header does not hash into pin_gen.h", c.file, lib)
			}
			glob := "/*.h"
			if strings.HasPrefix(line, "#cgo CXXFLAGS:") {
				glob = "/*.hpp"
			} else if !strings.HasPrefix(line, "#cgo CFLAGS:") {
				continue
			}
			for _, flag := range strings.Fields(line) {
				if dir, ok := strings.CutPrefix(flag, "-I"+root); ok && !hashed[dir+glob] {
					t.Errorf("%s compiles against %s, missing from pin_header", c.file, dir+glob)
				}
			}
		}
	}
}

// An unused macro can change the cgo build ID without changing the object
// Go links. The running test binary must contain the current Whisper pin.
func TestLinkedWhisperPin(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("Whisper is built on Apple Silicon only")
	}
	header, err := os.ReadFile("pin_gen.h")
	if err != nil {
		t.Fatal(err)
	}
	parts := bytes.Split(header, []byte{'"'})
	if len(parts) != 3 || len(parts[1]) < 64 {
		t.Fatalf("invalid pin_gen.h: %s", header)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, parts[1]) {
		t.Fatal("Whisper pin missing from the linked test binary")
	}
}

// TestGGMLPinUnchanged checks the nested ggml checkout is at zee's pin.
// `make` moves it there; a `git submodule update` resets it to parakeet.cpp's
// own (older) pin, and whisper.cpp would then build against a ggml it was not
// validated with.
func TestGGMLPinUnchanged(t *testing.T) {
	want := ggmlBase(t)
	out, err := exec.Command("git", "-C", "../..", "submodule", "status", "--recursive").Output()
	if err != nil {
		t.Skipf("git submodule status unavailable: %v", err)
	}
	var got string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == ggmlPath {
			got = strings.TrimLeft(fields[0], "-+U")
			break
		}
	}
	if got == "" {
		t.Skip("ggml submodule not initialised")
	}
	if got != want {
		t.Fatalf("ggml checkout is at %s, but the Makefile pins GGML_BASE=%s.\n\n"+
			"Run `make whisper-lib` to move it back (a `git submodule update` resets it\n"+
			"to parakeet.cpp's own pin). To bump ggml, change GGML_BASE and re-validate\n"+
			"both engines: transcripts and `make bench-local`.", got, want)
	}
}
