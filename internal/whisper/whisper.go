//go:build darwin && arm64

// Package whisper is a thin cgo wrapper over whisper.cpp's C API. It loads a
// ggml model once and transcribes mono 16 kHz float32 PCM — no network. Unlike
// parakeet it is multilingual and takes a language per call ("" = auto-detect).
//
// It links the SAME ggml archives parakeet builds (one ggml in the process:
// upstream GGML_BASE, no patches). `make whisper-lib` installs parakeet's ggml to
// a prefix and builds libwhisper.a against it; without that, whisper would
// compile against its own vendored ggml headers while linking parakeet's
// archives — silent struct-layout corruption rather than a link error.
//
// Gated to darwin/arm64; every other platform compiles the stub.
package whisper

/*
// go's build cache does not see the C headers included here or the archives
// linked below ("go help cache"). make *-lib writes pin_gen.h next to this
// file, keyed on the engine's pins, patches, flags, headers and archives, and
// go hashes every header in the package directory, so this package
// recompiles exactly when one of those moves. The ZEE_*_BASE define keys the
// cache to the pin as well; TestCgoPins keeps it equal to the Makefile's pin.
#cgo CFLAGS: -DZEE_WHISPER_BASE=96ec4d9823e9d0211944172da35f9f29134af990
#cgo CFLAGS: -I${SRCDIR}/../../third_party/whisper.cpp/include
#cgo CFLAGS: -I${SRCDIR}/../../third_party/parakeet.cpp/build-release/ggml-prefix/include
#cgo LDFLAGS: ${SRCDIR}/../../third_party/whisper.cpp/build-release/src/libwhisper.a
#cgo LDFLAGS: ${SRCDIR}/../../third_party/parakeet.cpp/build-release/third_party/ggml/src/libggml.a
#cgo LDFLAGS: ${SRCDIR}/../../third_party/parakeet.cpp/build-release/third_party/ggml/src/libggml-cpu.a
#cgo LDFLAGS: ${SRCDIR}/../../third_party/parakeet.cpp/build-release/third_party/ggml/src/ggml-blas/libggml-blas.a
#cgo LDFLAGS: ${SRCDIR}/../../third_party/parakeet.cpp/build-release/third_party/ggml/src/ggml-metal/libggml-metal.a
#cgo LDFLAGS: ${SRCDIR}/../../third_party/parakeet.cpp/build-release/third_party/ggml/src/libggml-base.a
#cgo LDFLAGS: -lc++ -lm -framework Accelerate -framework Metal -framework MetalKit -framework Foundation
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <stdint.h>
#include <sys/mman.h>
#include <unistd.h>
#include "whisper.h"
#if !__has_include("pin_gen.h")
#error "pin_gen.h is missing: run make libs (it builds the engines and writes it)"
#endif
#include "pin_gen.h"

// ggml and whisper both log backend/pipeline chatter to stderr by default.
// Route both to a no-op. whisper.h already pulls in ggml.h, so ggml_log_set and
// the ggml_log_callback typedef come from there (parakeet's wrapper has to
// declare them by hand only because its header does not include ggml.h).
static void zee_wsp_silent(enum ggml_log_level l, const char *t, void *u) {
    (void)l; (void)t; (void)u;
}

// Auto-detect result of the last whisper_full call, scraped from whisper's own
// log line. whisper_full picks the argmax language internally and keeps the
// probability vector on its stack, so short of patching whisper.cpp further
// this is the only place a caller can see what it decided:
//
//   whisper_full_with_state: auto-detected language: tr (p = 0.700800)
//
// Worth capturing because a wrong detection does not merely mislabel the
// transcript — whisper hard-forces the start-of-transcript token, so the audio
// decodes AS that language and comes back fluent and wrong. The probability is
// context, not a verdict: measured, wrong calls reached p=0.91.
//
// whisper_log_set is process-wide, so these are too. callMu (Go side) holds
// every whisper_full call across all Ctx instances, and the result is copied
// into the Ctx before callMu is released, so two models never share a slot.
static char  zee_wsp_det_lang[16];
static float zee_wsp_det_prob;

static void zee_wsp_log(enum ggml_log_level l, const char *t, void *u) {
    (void)l; (void)u;
    static const char marker[] = "auto-detected language: ";
    const char *m = strstr(t, marker);
    if (m == NULL) {
        return;   // every other line stays silenced
    }
    char lang[16];
    float p;
    if (sscanf(m + sizeof(marker) - 1, "%15s (p = %f)", lang, &p) == 2) {
        snprintf(zee_wsp_det_lang, sizeof zee_wsp_det_lang, "%s", lang);
        zee_wsp_det_prob = p;
    }
}

static void zee_wsp_hush(void) {
    ggml_log_set(zee_wsp_silent, 0);
    whisper_log_set(zee_wsp_log, 0);
}

// zee_wsp_det_clear resets the capture, so a forced-language call (which
// detects nothing) cannot report the previous auto call's result.
static void zee_wsp_det_clear(void) {
    zee_wsp_det_lang[0] = '\0';
    zee_wsp_det_prob = 0.0f;
}

// zee_wsp_touch faults the model's weight pages back into RAM. macOS compresses
// idle memory under pressure, and a compressed weight page costs a
// decompression on the next inference; reading one byte per page here pays
// that while the user is still speaking. mincore() both skips ranges that are
// not CPU-mapped (GPU-private buffers) and limits the reads to cold pages, so a
// warm model costs one residency-map scan. *stop is polled so Close can cut a
// long touch short.
static void zee_wsp_touch(struct whisper_context *ctx, volatile int *stop, long *pages, long *cold) {
    void  *bases[16];
    size_t sizes[16];
    int n = whisper_model_weight_ranges(ctx, bases, sizes, 16);
    const uintptr_t pg = (uintptr_t)getpagesize();
    *pages = 0;
    *cold = 0;
    for (int r = 0; r < n; r++) {
        if (bases[r] == NULL || sizes[r] == 0) {
            continue;
        }
        uintptr_t start = (uintptr_t)bases[r] & ~(pg - 1);
        size_t span = (uintptr_t)bases[r] + sizes[r] - start;
        size_t np = (span + pg - 1) / pg;
        char *vec = malloc(np);
        if (vec == NULL) {
            continue;
        }
        if (mincore((void *)start, span, vec) != 0) {
            free(vec);   // not mapped in our address space: GPU-private, skip
            continue;
        }
        *pages += (long)np;
        for (size_t i = 0; i < np; i++) {
            if ((i & 255) == 0 && __atomic_load_n(stop, __ATOMIC_RELAXED)) {
                free(vec);
                return;
            }
            if (vec[i] & MINCORE_INCORE) {
                continue;
            }
            (*cold)++;
            (void)*(volatile char *)(start + i * pg);
        }
        free(vec);
    }
}

static void zee_wsp_stop(volatile int *stop) { __atomic_store_n(stop, 1, __ATOMIC_RELAXED); }

static const char *zee_wsp_det_lang_get(void) { return zee_wsp_det_lang; }
static float       zee_wsp_det_prob_get(void) { return zee_wsp_det_prob; }

// zee_wsp_transcribe runs one whisper_full pass and returns the concatenated
// segment text as a malloc'd C string (caller frees), or NULL on failure. Doing
// the param setup and segment join here keeps the Go side to a two-argument
// call and avoids marshalling whisper_full_params' nested structs through cgo.
static char *zee_wsp_transcribe(struct whisper_context *ctx, const float *pcm,
                                int n, const char *lang, const char *prompt,
                                int audio_ctx, float temperature) {
    struct whisper_full_params p = whisper_full_default_params(WHISPER_SAMPLING_GREEDY);
    p.print_progress   = false;
    p.print_realtime   = false;
    p.print_timestamps = false;
    p.print_special    = false;
    // no_timestamps stays FALSE even though we only want text: it selects a
    // decoder path that silently drops audio. With it set, whisper advances the
    // window a fixed 30 s per decode and skips the retry-on-failed-decode path,
    // so whatever the model does not emit in a window is lost for good.
    p.translate        = false;   // transcribe in-language, never translate to English
    p.language         = lang;    // "auto" => detect (one extra decode step; patch 0001 reuses its encode)
    p.audio_ctx        = audio_ctx;  // 0 = full window; see audioCtxFor
    p.temperature      = temperature; // 0 = greedy; > 0 only on Transcribe's fallback

    // No rolling context: each 30 s window decodes without the previous
    // window's text. no_context=true (the default) only clears context BETWEEN
    // whisper_full calls; inside one call whisper.cpp still feeds every window
    // the text decoded so far (the "init prompt and kv cache" block of the
    // decode loop in whisper_full_with_state). Once a window decodes into a
    // repeated sentence, that repetition becomes the next window's prompt and
    // the loop replaces the rest of a long dictation. The entropy guard
    // (entropy_thold) misses it because the timestamp tokens around each
    // repeat lift the entropy just over the threshold.
    p.n_max_text_ctx   = 0;

    // Vocabulary hints ride in as the initial prompt — the same string the
    // cloud providers send as `prompt`. (zee's provider currently never passes
    // any: the prompt flips the output language, see transcriber/whisper.go.) carry_initial_prompt keeps it pinned to
    // the front of EVERY window's prompt (the carry_initial_prompt branch of the
    // "prepare prompt" block in whisper_full_with_state); without it the
    // hint lands in the rolling context and is diluted away after the first
    // 30 s, which for a two-minute dictation means most of the audio decodes
    // unbiased.
    //
    // The pinned hint shares the n_max_text_ctx budget with the rolling
    // context, so the budget is sized to exactly the hint plus the
    // previous-text marker token: the hint fits, nothing decoded does.
    if (prompt != NULL && prompt[0] != '\0') {
        p.initial_prompt       = prompt;
        p.carry_initial_prompt = true;
        p.n_max_text_ctx       = whisper_token_count(ctx, prompt) + 1;
    }

    if (whisper_full(ctx, p, pcm, n) != 0) {
        return NULL;
    }

    const int ns = whisper_full_n_segments(ctx);
    size_t total = 1;
    for (int i = 0; i < ns; i++) {
        total += strlen(whisper_full_get_segment_text(ctx, i));
    }
    char *out = (char *)malloc(total);
    if (out == NULL) {
        return NULL;
    }
    // Append at a running offset rather than strcat, which rescans the whole
    // destination on every segment — quadratic in transcript length, and a long
    // dictation is thousands of segments.
    char *w = out;
    for (int i = 0; i < ns; i++) {
        const char *seg = whisper_full_get_segment_text(ctx, i);
        size_t n = strlen(seg);
        memcpy(w, seg, n);
        w += n;
    }
    *w = '\0';
    return out;
}
*/
import "C"

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unsafe"
)

// sampleRate is the only rate whisper accepts.
const sampleRate = 16000

// audioCtxFor sizes whisper's encoder window (audio_ctx, 50 frames per second,
// at most 1500 = 30 s) to a clip of n samples at 16 kHz: ceil(sec*50*1.3),
// i.e. the clip plus 30% headroom, but never under 384 frames (7.7 s). A short
// clip then encodes a fraction of the 30 s window instead of all of it.
//
// The floor: a window much smaller than whisper was trained on garbles short
// clips. test/data/short.wav (1.2 s, "Testing 1 2 3") reads "! of" at 81
// frames, repeats "testing" up to 256, and is right from 384 on.
//
// Safe since whisper.cpp e4acdfdf (#4127, in v1.9.6): before it, flash
// attention read the K/V buffers padded to a multiple of 256, so a window
// smaller than the previous call's attended to stale data and garbled the
// transcript. TestAudioCtxFaultMatrix (ZEE_AC_DEBUG=1) covers the shrink and
// grow sequences. The quality and latency measurements are in zee-evals,
// stt/design-notes.md (2026-12-07).
//
// Above the floor a sized window still makes the decoder loop on some clips,
// and the full window does not (zee-evals, 2026-12-09). So when the
// sized-window transcript repeats itself, Transcribe decodes the clip again on
// the full window.
func audioCtxFor(n int) int { return min(fullWindow, max(384, (n*65+sampleRate-1)/sampleRate)) }

// fullWindow is whisper's whole encoder window (30 s), the one openai-whisper
// always encodes.
const fullWindow = 1500

// Available reports whether local Whisper transcription is compiled in.
func Available() bool { return true }

// Ctx wraps one loaded whisper model. Transcribe is serialised by an internal
// mutex (push-to-talk is serial; the C ctx is not concurrency-safe), and Close
// waits for any in-flight Transcribe before freeing the model.
type Ctx struct {
	mu  sync.Mutex
	ptr *C.struct_whisper_context

	// life is held for reading by Touch and for writing by Close, so the
	// weights outlive any touch. Touch does not take mu: it must never queue
	// an inference behind it, which is what sank the old inference warm-up.
	life sync.RWMutex
	stop *C.int // set by Close so a running Touch exits within a few hundred pages; never freed (4 bytes per load)

	detLang string // auto-detect result of the last transcribe; "" if forced
	detProb float64
}

// callMu serializes whisper_full across every Ctx in the process. The
// auto-detect capture (zee_wsp_det_*) is process-global because whisper's log
// callback is, so two models transcribing at once — the warm-up in New during a
// model switch, say — would otherwise read each other's detection. One GPU
// runs one inference at a time anyway, so this costs nothing in practice.
var callMu sync.Mutex

var hushOnce sync.Once

// New loads a ggml whisper model from path. The returned Ctx must be Closed. It
// also warms up: one throwaway transcribe so the backend's first-use init
// (Metal pipeline compilation, buffer/kernel setup) happens now rather than
// stalling the first real dictation. The warm-up runs in auto-detect mode
// because that path is a superset of a forced-language one: it also exercises
// the detection decode step.
func New(path string) (*Ctx, error) {
	c, err := newNoWarm(path)
	if err != nil {
		return nil, err
	}
	c.Transcribe(make([]float32, sampleRate), "", "") // 1s of silence; ignore result
	return c, nil
}

// newNoWarm loads the model without the warm-up pass. Split out so tests can
// probe a genuinely cold context (the audio_ctx fault matrix needs it).
func newNoWarm(path string) (*Ctx, error) {
	hushOnce.Do(func() { C.zee_wsp_hush() })

	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))

	params := C.whisper_context_default_params()
	ptr := C.whisper_init_from_file_with_params(cPath, params)
	if ptr == nil {
		return nil, fmt.Errorf("whisper: load %q failed", path)
	}
	return &Ctx{ptr: ptr, stop: (*C.int)(C.calloc(1, C.sizeof_int))}, nil
}

// Transcribe runs the model over mono 16 kHz float32 PCM and returns the
// transcript. lang is an ISO-639-1 code; "" means auto-detect. Detection reads
// only the first 30 s and commits that language to the whole clip, and a wrong
// language does not mislabel the output — the audio comes back translated into
// it. That is why zee's provider defaults to "en" (see transcriber/whisper.go).
// Detection is close to free: it shares its encoder pass with the first decode
// window (patches/whisper.cpp).
//
// hints is optional vocabulary biasing (the same comma-separated string the
// cloud providers take as `prompt`); "" disables it.
//
// The first decode runs on a window sized to the clip (audioCtxFor). If its
// transcript repeats itself (see repeats), the clip is decoded again on the
// full window, as openai-whisper always decodes it; that text replaces the
// first only if it is not empty and does not repeat itself.
//
// A decode that still repeats itself is decoded again at rising temperatures,
// as openai-whisper does (see compressionRatio), until one passes or 1.0 is
// reached; the last decode is returned. A retry that fails returns the decode
// before it. openai-whisper checks each 30 s window, so the check runs only on
// a clip of one window: on a longer clip the whole transcript is longer than
// any window and compresses better, and it would trip the threshold on
// ordinary speech.
func (c *Ctx) Transcribe(pcm []float32, lang, hints string) (string, error) {
	ac := audioCtxFor(len(pcm))
	text, err := c.transcribeAt(pcm, lang, hints, ac, 0)
	if err != nil {
		return text, err
	}
	if ac < fullWindow && repeats(text) {
		lang0, p0 := c.LastDetection()
		if full, err := c.transcribeAt(pcm, lang, hints, 0, 0); err == nil && full != "" && !repeats(full) {
			text, ac = full, 0
		} else {
			// Keep the detection that goes with the text returned.
			c.mu.Lock()
			c.detLang, c.detProb = lang0, p0
			c.mu.Unlock()
		}
	}
	if len(pcm) > 30*sampleRate {
		return text, nil
	}
	for _, t := range fallbackTemperatures {
		if compressionRatio(text) <= compressionRatioThreshold {
			break
		}
		retry, err := c.transcribeAt(pcm, lang, hints, ac, t)
		if err != nil {
			break
		}
		text = retry
	}
	return text, nil
}

// repeatRun is n in seq-rep-n (Welleck et al. 2019, "Neural Text Generation
// with Unlikelihood Training"), the share of a text's n-word runs that are
// repeats. repeats treats seq-rep-6 > 0, any 6-word run seen twice, as a
// loop. The paper uses n = 4; 6 is the shortest n with no hit on zee-evals'
// full-window transcripts (stt/design-notes.md, 2026-12-09), and a hit only
// costs one more decode.
const repeatRun = 6

// repeats reports whether text repeats itself the way a decoder loop does:
//   - a run of repeatRun words that occurs twice anywhere;
//   - a sentence of two or more words that occurs again;
//   - words said back to back: any run three times in a row ("evet evet
//     evet", "Biliyorsun. Biliyorsun. Biliyorsun."), or a run of three or more
//     words twice in a row ("go ahead please go ahead please"). Two words twice
//     ("değil mi değil mi") is ordinary speech. This follows the "phrase
//     repeated in immediate succession" check of recent captioning and
//     lecture pipelines (2026); it catches loops shorter than repeatRun.
//
// Case and punctuation are ignored except to split sentences. On the corpus in
// zee-evals (stt/design-notes.md, 2026-12-09) no full-window transcript trips
// it, and a hit costs one more decode. A word is letters, digits and marks:
// the vowel signs of Indic scripts are marks, not letters. Scripts written
// without spaces (Chinese, Japanese) give one "word" per sentence, so only the
// back-to-back rule sees them.
func repeats(text string) bool {
	words := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
		})
	}
	w := words(text)
	runs := map[string]bool{}
	for i := 0; i+repeatRun <= len(w); i++ {
		k := strings.Join(w[i:i+repeatRun], " ")
		if runs[k] {
			return true
		}
		runs[k] = true
	}
	if backToBack(w, 1, 3) || backToBack(w, 3, 2) {
		return true
	}
	sentences := map[string]bool{}
	for _, s := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune(".!?…", r) }) {
		sw := words(s)
		if len(sw) < 2 {
			continue
		}
		k := strings.Join(sw, " ")
		if sentences[k] {
			return true
		}
		sentences[k] = true
	}
	return false
}

// backToBack reports whether w holds a run of at least minLen words that
// occurs times times in a row.
func backToBack(w []string, minLen, times int) bool {
	for n := minLen; n*times <= len(w); n++ {
		for i := 0; i+n*times <= len(w); i++ {
			j := 1
			for j < times && slices.Equal(w[i:i+n], w[i+j*n:i+(j+1)*n]) {
				j++
			}
			if j == times {
				return true
			}
		}
	}
	return false
}

// openai-whisper's repetition guard (transcribe.py decode_with_fallback), which
// whisper.cpp lacks: whisper.cpp fails a decode only on low entropy, and an
// exact repeat of a whole sentence passes that check. A loop repeats itself,
// so zlib shrinks it far more than speech.
const compressionRatioThreshold = 2.4 // compression_ratio_threshold

// fallbackTemperatures are openai-whisper's temperatures after 0
// (temperature_increment_on_fallback 0.2).
var fallbackTemperatures = []float32{0.2, 0.4, 0.6, 0.8, 1.0}

// compressionRatio is openai-whisper's compression_ratio (utils.py): the text's
// UTF-8 length over the length of its zlib compression at the default level.
func compressionRatio(text string) float64 {
	if text == "" {
		return 0
	}
	var b bytes.Buffer
	w := zlib.NewWriter(&b)
	w.Write([]byte(text))
	w.Close()
	return float64(len(text)) / float64(b.Len())
}

// transcribeAt is one decode with an explicit audio_ctx (0 = full window) and
// temperature (0 = greedy), without the fallback.
// Production always goes through Transcribe/audioCtxFor; tests use this to
// exercise reduced windows directly.
func (c *Ctx) transcribeAt(pcm []float32, lang, hints string, audioCtx int, temperature float32) (string, error) {
	if len(pcm) == 0 {
		return "", nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ptr == nil {
		return "", fmt.Errorf("whisper: transcribe on closed model")
	}

	if lang == "" {
		lang = "auto"
	}
	cLang := C.CString(lang)
	defer C.free(unsafe.Pointer(cLang))
	cHints := C.CString(hints)
	defer C.free(unsafe.Pointer(cHints))

	callMu.Lock()
	C.zee_wsp_det_clear()
	out := C.zee_wsp_transcribe(c.ptr,
		(*C.float)(unsafe.Pointer(&pcm[0])), C.int(len(pcm)),
		cLang, cHints, C.int(audioCtx), C.float(temperature))
	detLang := C.GoString(C.zee_wsp_det_lang_get())
	detProb := float64(C.zee_wsp_det_prob_get())
	callMu.Unlock()
	if out == nil {
		// A failed decode leaves the detection of the last one that worked.
		return "", fmt.Errorf("whisper: transcribe failed")
	}
	c.detLang, c.detProb = detLang, detProb
	defer C.free(unsafe.Pointer(out))
	return C.GoString(out), nil
}

// LastDetection reports the language auto-detect picked on the most recent
// Transcribe call and the probability it gave that language. lang is "" when
// the call forced a language, so nothing was detected.
//
// Diagnostic only — nothing acts on it. It exists because a mis-detection is
// invisible in the transcript: the output is fluent, confident and in the wrong
// language, so the log is the only place it shows. The probability alone does
// not separate right from wrong calls (a wrong one measured p=0.91).
func (c *Ctx) LastDetection() (lang string, p float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.detLang, c.detProb
}

// Touch faults the model's weight pages back into RAM if macOS compressed or
// swapped them out while zee sat idle, and reports how many pages the weights
// span and how many were cold. No inference and no inference lock: on a warm
// model it only scans the residency map, so it is cheap enough for every
// keypress. Close stops it early.
func (c *Ctx) Touch() (pages, cold int) {
	c.life.RLock()
	defer c.life.RUnlock()
	if c.ptr == nil {
		return 0, 0
	}
	var p, k C.long
	C.zee_wsp_touch(c.ptr, c.stop, &p, &k)
	return int(p), int(k)
}

// Close frees the model. Safe to call more than once.
func (c *Ctx) Close() {
	C.zee_wsp_stop(c.stop)
	c.life.Lock()
	defer c.life.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ptr != nil {
		C.whisper_free(c.ptr)
		c.ptr = nil
	}
}
