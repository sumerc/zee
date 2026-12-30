//go:build tinyasr && cgo

package transcriber

/*
#cgo CFLAGS: -DZEE_TINYASR_BASE=c2e03f26442ab2e4b9e14c3919a85eede2f86d84
#cgo CFLAGS: -I${SRCDIR}/../models/tinyasr
#cgo LDFLAGS: ${SRCDIR}/../models/tinyasr/libtinyasr.a
#include "pin_gen.h"
#include <stdlib.h>
#include <tinyasr.h>
#include <tinylid.h>
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"zee/localmodel"
)

func init() {
	p := localProviderInfo(localmodel.EngineTinyASR, "Local (TinyASR)", localmodel.IDTinyASR, "", true, false,
		openTinyASR, func(localmodel.Model) []Language {
			return []Language{{Code: "", Label: "Auto"}, {Code: "en", Label: "English"}, {Code: "tr", Label: "Turkish"}}
		})
	optionalProviders = append(optionalProviders, p)
}

type tinyASREngine struct {
	mu       sync.Mutex // Shutdown can arrive during a native decode.
	packs    map[string]*C.tinyasr_models
	lid      *C.TinylidModel
	detected string
	fallback string
	prob     float64
}

func openTinyASR(m localmodel.Model) (localEngine, error) {
	dir := filepath.Dir(localmodel.Path(m))
	e := &tinyASREngine{packs: make(map[string]*C.tinyasr_models)}
	vadPath := filepath.Join(dir, "silero_vad.onnx")
	vad := C.CString(vadPath)
	defer C.free(unsafe.Pointer(vad))
	for code, name := range map[string]string{"tr": m.Filename, "en": "en-ru-uk.tzf"} {
		path := C.CString(filepath.Join(dir, name))
		var msg [512]C.char
		pack := C.tinyasr_load_file(path, vad, &msg[0], C.size_t(len(msg)))
		C.free(unsafe.Pointer(path))
		if pack == nil {
			e.Close()
			return nil, fmt.Errorf("load TinyASR %s: %s", code, C.GoString(&msg[0]))
		}
		C.tinyasr_set_threads(pack, 4)
		e.packs[code] = pack
	}
	if err := e.loadDetector(filepath.Join(dir, "tinylid.bin"), vadPath); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

func (e *tinyASREngine) loadDetector(path, vadPath string) error {
	weights, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	vad, err := os.ReadFile(vadPath)
	if err != nil {
		return err
	}
	// Both calls copy their inputs before returning.
	e.lid = C.tinylid_load((*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(weights))), C.size_t(len(weights)))
	if e.lid == nil {
		return fmt.Errorf("invalid TinyLID model")
	}
	if C.tinylid_set_vad(e.lid, (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(vad))), C.size_t(len(vad))) != 0 {
		return fmt.Errorf("invalid TinyLID voice activity model")
	}
	C.tinylid_set_threads(e.lid, 4)
	return nil
}

func (e *tinyASREngine) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, pack := range e.packs {
		C.tinyasr_free(pack)
	}
	if e.lid != nil {
		C.tinylid_free(e.lid)
	}
	e.packs, e.lid = nil, nil
}

func (e *tinyASREngine) LastDetection() (string, float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.detected, e.prob
}

// The retry language belongs to the transcript, not TinyLID's prediction.
func (e *tinyASREngine) fallbackLanguage() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fallback
}

func (e *tinyASREngine) Transcribe(pcm []float32, lang, _ string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.detected, e.fallback, e.prob = "", "", 0
	if e.packs == nil {
		return "", fmt.Errorf("TinyASR engine is closed")
	}
	if lang != "" {
		return e.decode(pcm, lang)
	}
	if len(pcm) == 0 {
		return "", nil
	}
	candidates := C.CString("tr,en")
	defer C.free(unsafe.Pointer(candidates))
	var code [32]C.char
	var prob C.float
	switch C.tinylid_detect(e.lid, (*C.float)(unsafe.Pointer(&pcm[0])), C.size_t(len(pcm)), candidates, &code[0], C.size_t(len(code)), &prob) {
	case 0:
		return "", nil // no speech
	case 1:
		e.detected, e.prob = C.GoString(&code[0]), float64(prob)
	default:
		return "", fmt.Errorf("TinyLID detection failed")
	}
	return e.decodeAuto(pcm, e.decode)
}

func (e *tinyASREngine) decodeAuto(pcm []float32, decode func([]float32, string) (string, error)) (string, error) {
	text, err := decode(pcm, e.detected)
	if err != nil || strings.TrimSpace(text) != "" {
		return text, err
	}
	// A short utterance can be misclassified. Only Auto may try another pack.
	other := "en"
	if e.detected == "en" {
		other = "tr"
	}
	text, err = decode(pcm, other)
	if err == nil && strings.TrimSpace(text) != "" {
		e.fallback = other
	}
	return text, err
}

// Each recording gets fresh decoder state. Drain before pushing more PCM,
// since the next call invalidates any JSON returned by the library.
func (e *tinyASREngine) decode(pcm []float32, code string) (string, error) {
	pack := e.packs[code]
	if pack == nil {
		return "", fmt.Errorf("TinyASR supports Auto, English or Turkish, got %q", code)
	}
	lang := C.CString(code)
	defer C.free(unsafe.Pointer(lang))
	var msg [512]C.char
	file := C.tinyasr_file_new(pack, lang, 4, &msg[0], C.size_t(len(msg)))
	if file == nil {
		return "", fmt.Errorf("start TinyASR: %s", C.GoString(&msg[0]))
	}
	defer C.tinyasr_file_free(file)
	var text strings.Builder
	for {
		final := len(pcm) == 0
		if final {
			C.tinyasr_file_finish(file)
		} else {
			n := min(16000, len(pcm))
			C.tinyasr_file_push(file, (*C.float)(unsafe.Pointer(&pcm[0])), C.size_t(n))
			pcm = pcm[n:]
		}
		for {
			part := C.tinyasr_file_next(file)
			if part == nil {
				break
			}
			var words []struct {
				Text string
				Join bool
			}
			if err := json.Unmarshal([]byte(C.GoString(part)), &words); err != nil {
				return "", fmt.Errorf("decode TinyASR words: %w", err)
			}
			for _, word := range words {
				if text.Len() > 0 && !word.Join {
					text.WriteByte(' ')
				}
				text.WriteString(word.Text)
			}
		}
		if final {
			return text.String(), nil
		}
	}
}
