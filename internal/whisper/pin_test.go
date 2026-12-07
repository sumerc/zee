package whisper_test

import (
	"os"
	"os/exec"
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
	b, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, name+" "); ok {
			return strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(v), ":="))
		}
	}
	t.Fatalf("%s not found in Makefile", name)
	return ""
}

func ggmlBase(t *testing.T) string { return makeVar(t, "GGML_BASE") }

// TestCgoPins checks the ZEE_*_BASE define in each cgo wrapper matches the
// engine pin in the Makefile. The define is there so go's build cache, which
// does not see the C headers, recompiles the wrapper when the engine moves
// under a plain go build/test/run (make adds every pin to CGO_CFLAGS itself);
// a stale define links a wrapper built against the old headers (for llama.cpp
// that broke context creation). Every pin is read from the Makefile, a file
// go's test cache tracks, so a cached PASS cannot replay after a pin moves.
func TestCgoPins(t *testing.T) {
	for _, c := range []struct{ file, define, pin string }{
		{"whisper.go", "ZEE_WHISPER_BASE", "WHISPER_BASE"},
		{"../llama/llama.go", "ZEE_LLAMA_BASE", "LLAMA_BASE"},
		{"../parakeet/parakeet.go", "ZEE_PARAKEET_BASE", "PARAKEET_BASE"},
	} {
		want := makeVar(t, c.pin)
		b, err := os.ReadFile(c.file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "-D"+c.define+"="+want+"\n") {
			t.Errorf("%s: set `#cgo CFLAGS: -D%s=%s` (%s in the Makefile)", c.file, c.define, want, c.pin)
		}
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
