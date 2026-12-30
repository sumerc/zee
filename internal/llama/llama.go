//go:build darwin && arm64

// Package llama is a thin cgo wrapper over llama.cpp's C API. It loads a GGUF
// chat model and completes an already-formatted prompt greedily, stopping at
// the model's end-of-generation token. llama.cpp is built on the same ggml as
// whisper and parakeet (make llama-lib), so the process carries one ggml.
//
// A Model is safe for concurrent use: calls are serialized, since a llama
// context holds one KV cache.
package llama

/*
// go's build cache does not see the C headers included here or the archives
// linked below ("go help cache"). make *-lib writes pin_gen.h next to this
// file, keyed on the engine's pins, patches, flags, headers and archives, and
// go hashes every header in the package directory, so this package
// recompiles exactly when one of those moves. The ZEE_*_BASE define keys the
// cache to the pin as well; TestCgoPins keeps it equal to the Makefile's pin.
#cgo CFLAGS: -DZEE_LLAMA_BASE=b1b770d90d94cad9e9ea5b993bdbc383a522fb28
#cgo CFLAGS: -I${SRCDIR}/../../third_party/llama.cpp/include
#cgo CFLAGS: -I${SRCDIR}/../../third_party/parakeet.cpp/build-release/ggml-prefix/include
#cgo LDFLAGS: ${SRCDIR}/../../third_party/llama.cpp/build-release/src/libllama.a
#cgo LDFLAGS: ${SRCDIR}/../../third_party/parakeet.cpp/build-release/third_party/ggml/src/libggml.a
#cgo LDFLAGS: ${SRCDIR}/../../third_party/parakeet.cpp/build-release/third_party/ggml/src/libggml-cpu.a
#cgo LDFLAGS: ${SRCDIR}/../../third_party/parakeet.cpp/build-release/third_party/ggml/src/ggml-blas/libggml-blas.a
#cgo LDFLAGS: ${SRCDIR}/../../third_party/parakeet.cpp/build-release/third_party/ggml/src/ggml-metal/libggml-metal.a
#cgo LDFLAGS: ${SRCDIR}/../../third_party/parakeet.cpp/build-release/third_party/ggml/src/libggml-base.a
#cgo LDFLAGS: -lc++ -lm -framework Accelerate -framework Metal -framework MetalKit -framework Foundation
#include <fcntl.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>
#include "llama.h"
#if !__has_include("pin_gen.h")
#error "pin_gen.h is missing: run make libs (it builds the engines and writes it)"
#endif
#include "pin_gen.h"

static void zee_llama_quiet(enum ggml_log_level level, const char *text, void *user) {
	(void)level; (void)text; (void)user;
}

static void zee_llama_init(void) {
	llama_log_set(zee_llama_quiet, NULL);
	llama_backend_init();
}

static struct llama_model *zee_llama_load(const char *path) {
	struct llama_model_params mp = llama_model_default_params();
	mp.n_gpu_layers = 999; // every layer on Metal
	return llama_model_load_from_file(path, mp);
}

static struct llama_context *zee_llama_context(struct llama_model *m, int n_ctx) {
	struct llama_context_params cp = llama_context_default_params();
	cp.n_ctx = n_ctx;
	cp.n_batch = n_ctx; // the whole prompt goes in one decode
	cp.no_perf = true;
	cp.swa_full = true; // keep full SWA cache so partial seq_rm (KV prefix reuse + PLD rewind) always succeeds
	return llama_init_from_model(m, cp);
}

// zee_llama_touch faults the model's mmap-backed GGUF pages back into RAM.
// llama.cpp maps the GGUF read-only via mmap (and on Apple Silicon Metal wraps
// those same pages without copying); macOS drops clean file-backed pages under
// memory pressure while zee sits idle. mincore() limits reads to cold pages, so
// a warm model costs only one residency-map scan on CPU and never contends with
// Whisper on Metal. *stop is polled so Close can cut a long touch short.
static void zee_llama_touch(const char *path, volatile int *stop, long *pages, long *cold) {
	*pages = 0;
	*cold = 0;
	int fd = open(path, O_RDONLY);
	if (fd < 0) return;
	struct stat st;
	if (fstat(fd, &st) != 0 || st.st_size <= 0) {
		close(fd);
		return;
	}
	size_t size = (size_t)st.st_size;
	void *base = mmap(NULL, size, PROT_READ, MAP_SHARED, fd, 0);
	close(fd);
	if (base == MAP_FAILED) return;

	const uintptr_t pg = (uintptr_t)getpagesize();
	size_t np = (size + pg - 1) / pg;
	char *vec = (char *)malloc(np);
	if (vec != NULL && mincore(base, size, vec) == 0) {
		*pages = (long)np;
		for (size_t i = 0; i < np; i++) {
			if ((i & 255) == 0 && __atomic_load_n(stop, __ATOMIC_RELAXED)) {
				break;
			}
			if (vec[i] & MINCORE_INCORE) {
				continue;
			}
			(*cold)++;
			(void)*(volatile char *)((uintptr_t)base + i * pg);
		}
	}
	free(vec);
	munmap(base, size);
}

static void zee_llama_stop(volatile int *stop) { __atomic_store_n(stop, 1, __ATOMIC_RELAXED); }

// zee_llama_find_draft searches src[0..n_src) for a match against the suffix of
// out_toks[0..n_out), trying n-gram lengths 3, 2, 1. It scans forward from
// *cursor first (monotonic bias for dictation rewrites) before falling back to
// the full source slice. Copies up to max_draft non-special/non-EOG tokens
// following the match into draft and returns the count (plus the end index of
// the match in *match_end).
static int zee_llama_find_draft(const struct llama_vocab *vocab,
                                const llama_token *src, int n_src,
                                const llama_token *out_toks, int n_out,
                                int cursor, int max_draft,
                                llama_token *draft, int *match_end) {
	if (n_src <= 1 || n_out <= 0 || max_draft <= 0) return 0;

	int max_ng = n_out < 3 ? n_out : 3;
	for (int ng = max_ng; ng >= 1; ng--) {
		if (ng >= n_src) continue;
		const llama_token *needle = out_toks + (n_out - ng);

		// Two-pass scan: first forward near cursor [lo..hi], then full [0..n_src-ng).
		int lo = cursor - 8;
		if (lo < 0) lo = 0;
		int hi = cursor + 64;
		if (hi > n_src - ng) hi = n_src - ng;

		int found = -1;
		for (int i = lo; i < hi; i++) {
			if (memcmp(src + i, needle, sizeof(llama_token) * ng) == 0) {
				found = i + ng;
				break;
			}
		}
		if (found < 0) {
			for (int i = 0; i < n_src - ng; i++) {
				if (i >= lo && i < hi) continue;
				if (memcmp(src + i, needle, sizeof(llama_token) * ng) == 0) {
					found = i + ng;
					break;
				}
			}
		}
		if (found >= 0 && found < n_src) {
			int k = 0;
			while (k < max_draft && found + k < n_src) {
				llama_token cand = src[found + k];
				if (llama_vocab_is_eog(vocab, cand) || llama_vocab_is_control(vocab, cand)) {
					break;
				}
				draft[k++] = cand;
			}
			if (k > 0) {
				*match_end = found;
				return k;
			}
		}
	}
	return 0;
}

// zee_llama_tokenize_source extracts and tokenizes the input transcript slice
// from prompt (between "<transcript>\n" and "\n</transcript>", or fallback
// between "<|turn>user\n" and "<turn|>") for prompt-lookup drafting.
static llama_token *zee_llama_tokenize_source(const struct llama_vocab *vocab,
                                              const char *prompt, int *out_n) {
	*out_n = 0;
	const char *start = NULL;
	const char *end = NULL;
	const char *tag = strstr(prompt, "<transcript>\n");
	if (tag) {
		start = tag + strlen("<transcript>\n");
		end = strstr(start, "\n</transcript>");
	}
	if (!start || !end || end <= start) {
		const char *utag = strstr(prompt, "<|turn>user\n");
		if (utag) {
			start = utag + strlen("<|turn>user\n");
			end = strstr(start, "<turn|>");
		}
	}
	if (!start || !end || end <= start) {
		return NULL;
	}
	int text_len = (int)(end - start);
	int n = -llama_tokenize(vocab, start, text_len, NULL, 0, false, false);
	if (n <= 0) return NULL;
	llama_token *src = (llama_token *)malloc(sizeof(llama_token) * n);
	if (!src) return NULL;
	if (llama_tokenize(vocab, start, text_len, src, n, false, false) < 0) {
		free(src);
		return NULL;
	}
	*out_n = n;
	return src;
}

// Give each distinct transcript token one vote, even if the speaker repeats
// it. Keep the source in its original order for prompt-lookup drafting.
static void zee_llama_add_copy_bias(struct llama_sampler *chain, const struct llama_vocab *vocab,
                                    const llama_token *src, int n, float bias) {
	if (bias == 0 || n == 0) return;
	int n_vocab = llama_vocab_n_tokens(vocab);
	bool *seen = calloc(n_vocab, sizeof(*seen));
	llama_logit_bias *entries = malloc(n * sizeof(*entries));
	if (seen && entries) {
		int count = 0;
		for (int i = 0; i < n; i++) {
			llama_token id = src[i];
			if (seen[id]) continue;
			seen[id] = true;
			entries[count++] = (llama_logit_bias){id, bias};
		}
		// llama.cpp copies the entries into this generation's sampler.
		llama_sampler_chain_add(chain, llama_sampler_init_logit_bias(n_vocab, count, entries));
	}
	free(entries);
	free(seen);
}

static inline int zee_llama_append_piece(const struct llama_vocab *vocab, llama_token t,
                                         char *out, int out_cap, int *len) {
	char piece[256];
	int k = llama_token_to_piece(vocab, t, piece, sizeof(piece), 0, false);
	if (k < 0 || *len + k >= out_cap) return -6;
	memcpy(out + *len, piece, k);
	*len += k;
	return 0;
}

// zee_llama_generate decodes prompt and samples greedily until an
// end-of-generation token. It reuses the longest common prefix of
// cached_toks already resident in the KV cache, and when draft_k > 0 it
// speculatively verifies up to draft_k tokens looked up from the input
// transcript in one batched llama_decode call per step.
//
// Returns reply byte length, or a negative error:
// -1 tokenize, -2 prompt too long, -3 decode, -4 out of memory, -5 no
// end-of-generation within the reply's tokens, -6 a piece did not fit.
static int zee_llama_generate(struct llama_model *m, struct llama_context *ctx,
                              llama_token **cached_toks, int *cached_len,
                              const char *prompt, int max_tokens,
                              int draft_k, float copy_bias, char *out, int out_cap) {
	const struct llama_vocab *vocab = llama_model_get_vocab(m);
	llama_memory_t mem = llama_get_memory(ctx);

	int n_prompt = -llama_tokenize(vocab, prompt, (int)strlen(prompt), NULL, 0, true, true);
	if (n_prompt <= 0) return -1;
	int n_ctx = (int)llama_n_ctx(ctx);
	int room = n_ctx - n_prompt;
	if (room <= 0) return -2;
	if (max_tokens > room) max_tokens = room;

	llama_token *toks = (llama_token *)malloc(sizeof(llama_token) * n_prompt);
	if (!toks) return -4;
	if (llama_tokenize(vocab, prompt, (int)strlen(prompt), toks, n_prompt, true, true) < 0) {
		free(toks);
		return -1;
	}

	int lcp = 0;
	if (*cached_toks != NULL && *cached_len > 0) {
		int lim = *cached_len < n_prompt ? *cached_len : n_prompt;
		// Always leave at least 1 prompt token to decode so logits are fresh.
		if (lim > 0) lim--;
		while (lcp < lim && (*cached_toks)[lcp] == toks[lcp]) {
			lcp++;
		}
		if (lcp > 0) {
			if (!llama_memory_seq_rm(mem, 0, lcp, -1)) {
				lcp = 0;
				llama_memory_clear(mem, true);
			}
		} else {
			llama_memory_clear(mem, true);
		}
	} else {
		llama_memory_clear(mem, true);
	}

	int n_eval = n_prompt - lcp;

	struct llama_batch pbatch = llama_batch_init(n_eval, 0, 1);
	pbatch.n_tokens = n_eval;
	for (int i = 0; i < n_eval; i++) {
		pbatch.token[i]    = toks[lcp + i];
		pbatch.pos[i]      = lcp + i;
		pbatch.n_seq_id[i] = 1;
		pbatch.seq_id[i][0] = 0;
		pbatch.logits[i]   = (i == n_eval - 1) ? 1 : 0;
	}
	int rc = llama_decode(ctx, pbatch);
	llama_batch_free(pbatch);
	if (rc != 0) {
		free(toks);
		free(*cached_toks);
		*cached_toks = NULL;
		*cached_len = 0;
		return -3;
	}

	// Remember this prompt's tokens for the next call's prefix match.
	free(*cached_toks);
	*cached_toks = toks;
	*cached_len = n_prompt;

	int n_src = 0;
	llama_token *src_toks = NULL;
	if (draft_k > 0 || copy_bias != 0) {
		src_toks = zee_llama_tokenize_source(vocab, prompt, &n_src);
	}

	llama_token *out_toks = (llama_token *)malloc(sizeof(llama_token) * (max_tokens > 0 ? max_tokens : 1));
	llama_token *draft = (draft_k > 0) ? (llama_token *)malloc(sizeof(llama_token) * draft_k) : NULL;
	if (!out_toks || (draft_k > 0 && !draft)) {
		free(src_toks);
		free(out_toks);
		free(draft);
		return -4;
	}

	struct llama_batch dbatch = llama_batch_init(1 + (draft_k > 0 ? draft_k : 0), 0, 1);
	struct llama_sampler *smpl = llama_sampler_chain_init(llama_sampler_chain_default_params());
	zee_llama_add_copy_bias(smpl, vocab, src_toks, n_src, copy_bias);
	llama_sampler_chain_add(smpl, llama_sampler_init_greedy());

	int len = 0, ret = -5;
	int n_gen = 0;
	int n_past = n_prompt;
	int cursor = 0;

	llama_token t_cur = llama_sampler_sample(smpl, ctx, n_eval - 1);

	while (n_gen < max_tokens) {
		if (llama_vocab_is_eog(vocab, t_cur)) {
			ret = len;
			break;
		}
		if (zee_llama_append_piece(vocab, t_cur, out, out_cap, &len) != 0) {
			ret = -6;
			break;
		}
		out_toks[n_gen++] = t_cur;
		if (n_gen >= max_tokens) {
			// Reached max_tokens without EOG.
			ret = -5;
			break;
		}

		int n_draft = 0;
		int match_end = 0;
		if (src_toks != NULL && draft_k > 0) {
			int cap_gen = (max_tokens - 1) - n_gen;
			int cap_ctx = (n_ctx - n_past - 1);
			int lim = draft_k;
			if (cap_gen < lim) lim = cap_gen;
			if (cap_ctx < lim) lim = cap_ctx;
			if (lim > 0) {
				n_draft = zee_llama_find_draft(vocab, src_toks, n_src,
				                               out_toks, n_gen, cursor, lim,
				                               draft, &match_end);
			}
		}

		dbatch.n_tokens = 1 + n_draft;
		dbatch.token[0]     = t_cur;
		dbatch.pos[0]       = n_past;
		dbatch.n_seq_id[0]  = 1;
		dbatch.seq_id[0][0] = 0;
		dbatch.logits[0]    = 1;
		for (int j = 0; j < n_draft; j++) {
			dbatch.token[1 + j]     = draft[j];
			dbatch.pos[1 + j]       = n_past + 1 + j;
			dbatch.n_seq_id[1 + j]  = 1;
			dbatch.seq_id[1 + j][0] = 0;
			dbatch.logits[1 + j]    = 1;
		}

		if (llama_decode(ctx, dbatch) != 0) {
			ret = -3;
			break;
		}

		int accepted = 0;
		llama_token next_tok = llama_sampler_sample(smpl, ctx, 0);
		int overflow = 0;
		while (accepted < n_draft && next_tok == draft[accepted]) {
			if (zee_llama_append_piece(vocab, next_tok, out, out_cap, &len) != 0) {
				overflow = 1;
				break;
			}
			out_toks[n_gen++] = next_tok;
			accepted++;
			next_tok = llama_sampler_sample(smpl, ctx, accepted);
		}
		if (overflow) {
			ret = -6;
			break;
		}

		if (accepted < n_draft) {
			// Drop rejected draft tokens from KV cache.
			if (!llama_memory_seq_rm(mem, 0, n_past + 1 + accepted, -1)) {
				// Defensive fallback: shouldn't happen with swa_full=true.
				ret = -3;
				break;
			}
		}
		n_past += 1 + accepted;
		if (accepted > 0) {
			cursor = match_end + accepted;
		}
		t_cur = next_tok;
	}

	llama_sampler_free(smpl);
	llama_batch_free(dbatch);
	free(src_toks);
	free(out_toks);
	free(draft);
	return ret;
}
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

// Available reports whether local LLM inference is compiled in.
func Available() bool { return true }

// contextTokens bounds prompt + reply. A post-transcribe prompt (rules, hints,
// a dictation) plus its rewrite fits with room to spare.
const contextTokens = 4096

// draftK is the prompt-lookup speculative draft window per decode pass.
const draftK = 12

var initOnce sync.Once

// Model is a loaded GGUF chat model with one context.
type Model struct {
	mu         sync.Mutex
	life       sync.RWMutex
	stopOnce   sync.Once
	model      *C.struct_llama_model
	ctx        *C.struct_llama_context
	path       string
	stop       *C.int
	cachedToks *C.llama_token
	cachedLen  C.int
}

// Load reads a GGUF model and creates its context.
func Load(path string) (*Model, error) {
	initOnce.Do(func() { C.zee_llama_init() })
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	m := C.zee_llama_load(cpath)
	if m == nil {
		return nil, fmt.Errorf("llama: cannot load %s", path)
	}
	ctx := C.zee_llama_context(m, contextTokens)
	if ctx == nil {
		C.llama_model_free(m)
		return nil, fmt.Errorf("llama: cannot create a context for %s", path)
	}
	stop := (*C.int)(C.calloc(1, C.sizeof_int))
	return &Model{model: m, ctx: ctx, path: path, stop: stop}, nil
}

// Touch faults the model's mmap-backed GGUF pages back into RAM if macOS
// evicted or compressed them while zee sat idle, returning total pages and how
// many were cold. Pure CPU (never takes mu or touches Metal), so it runs safely
// during recording without queueing behind or blocking inference. Close stops
// it early.
func (m *Model) Touch() (pages, cold int) {
	m.life.RLock()
	defer m.life.RUnlock()
	if m.ctx == nil || m.path == "" {
		return 0, 0
	}
	cpath := C.CString(m.path)
	defer C.free(unsafe.Pointer(cpath))
	var p, k C.long
	C.zee_llama_touch(cpath, m.stop, &p, &k)
	return int(p), int(k)
}

// Generate completes prompt (already in the model's chat format) and returns
// the reply. copyBias adds to each source token's logit before greedy selection
// and draft verification. Zero leaves the model scores unchanged.
// A reply that does not end within maxTokens, or within the room
// the prompt leaves in the context, is an error, not a cut-short text.
func (m *Model) Generate(prompt string, maxTokens int, copyBias float32) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx == nil {
		return "", fmt.Errorf("llama: model is closed")
	}
	cprompt := C.CString(prompt)
	defer C.free(unsafe.Pointer(cprompt))
	capBytes := maxTokens*32 + 1
	buf := (*C.char)(C.malloc(C.size_t(capBytes)))
	defer C.free(unsafe.Pointer(buf))
	n := C.zee_llama_generate(m.model, m.ctx, &m.cachedToks, &m.cachedLen,
		cprompt, C.int(maxTokens), C.int(draftK), C.float(copyBias), buf, C.int(capBytes))
	switch {
	case n == -2:
		return "", fmt.Errorf("llama: prompt too long for a %d-token context", contextTokens)
	case n == -5:
		return "", fmt.Errorf("llama: reply did not end within its token limit")
	case n == -6:
		return "", fmt.Errorf("llama: reply did not fit the output buffer")
	case n < 0:
		return "", fmt.Errorf("llama: generation failed (%d)", int(n))
	}
	return C.GoStringN(buf, n), nil
}

// Close frees the context and the model.
func (m *Model) Close() {
	m.stopOnce.Do(func() {
		if m.stop != nil {
			C.zee_llama_stop(m.stop)
		}
	})
	m.life.Lock()
	defer m.life.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cachedToks != nil {
		C.free(unsafe.Pointer(m.cachedToks))
		m.cachedToks = nil
		m.cachedLen = 0
	}
	if m.ctx != nil {
		C.llama_free(m.ctx)
		C.llama_model_free(m.model)
		m.ctx, m.model = nil, nil
	}
	if m.stop != nil {
		C.free(unsafe.Pointer(m.stop))
		m.stop = nil
	}
}
