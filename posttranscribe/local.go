package posttranscribe

import (
	"crypto/sha256"
	"fmt"
	"sync"
	"time"

	"zee/config"
	"zee/internal/llama"
	"zee/localmodel"
	"zee/log"
)

// maxLocalTokens bounds the local reply, so a model that does not stop holds
// the recorder only so long. A rewrite is about as long as the dictation, so
// this leaves room for a long one; llama also stops at the end of its context.
// A reply cut off at either limit is an error: the raw transcript is pasted.
const maxLocalTokens = 1024

// tryTokens bounds the local reply to the settings window's Test (Try). Its
// sample rewrites to one short sentence, so this is room enough, and a
// recording that ends during the Test waits only that long for the model.
const tryTokens = 128

// The local model is loaded on first use and kept resident: loading it maps
// the whole GGUF and uploads it to the GPU, which costs more than a rewrite.
var (
	localMu    sync.Mutex
	stopped    bool
	loaded     *llama.Model
	loadedPath string
	// unloads tracks Release's background unloads, so a test can wait for them.
	unloads sync.WaitGroup
)

// localEntry returns the registry entry when model names a local LLM.
func localEntry(model string) (localmodel.Model, bool) {
	m, ok := localmodel.ByID(model)
	return m, ok && m.Engine == localmodel.EngineLlama
}

// localIDs lists the local LLMs, for error messages.
func localIDs() []string {
	var ids []string
	for _, m := range localmodel.All() {
		if m.Engine == localmodel.EngineLlama {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// LocalAvailable reports whether this build runs the local provider (Apple
// Silicon, llama compiled in).
func LocalAvailable() bool { return llama.Available() }

// Missing reports the size of the local model c runs on when it is not
// downloaded yet; ok is false when c runs on Groq, names no local model, the
// local provider cannot run here, or the model is present.
func Missing(c config.PostTranscribe) (size string, ok bool) {
	m, isLocal, err := local(c)
	if err != nil || !isLocal || !llama.Available() || localmodel.Present(m) {
		return "", false
	}
	return m.HumanSize(), true
}

// Download fetches the local model c runs on, reporting the fraction done to
// progress; a no-op when it is present or c is not local.
func Download(c config.PostTranscribe, progress func(fraction float64)) error {
	m, isLocal, err := local(c)
	if err != nil || !isLocal {
		return err
	}
	return localmodel.Download(m, progress)
}

// loadLocal returns m loaded, loading it if it is not the resident model.
func loadLocal(m localmodel.Model) (*llama.Model, error) {
	localMu.Lock()
	defer localMu.Unlock()
	if stopped {
		return nil, fmt.Errorf("post-processing is shutting down")
	}
	path := localmodel.Path(m)
	if loaded != nil && loadedPath == path {
		return loaded, nil
	}
	if !llama.Available() {
		return nil, fmt.Errorf("post_transcribe provider %q needs a Mac with Apple Silicon", ProviderLocal)
	}
	if !localmodel.Present(m) {
		return nil, fmt.Errorf("%s is not downloaded: download it in Settings… → Post-processing", m.ID)
	}
	if loaded != nil { // config.json switched to another local model
		loaded.Close()
		loaded = nil
	}
	l, err := llama.Load(path)
	if err != nil {
		return nil, err
	}
	loaded, loadedPath = l, path
	return l, nil
}

// warmLocal loads m if it is not resident yet; when already resident, it runs
// a CPU-only mincore() Touch() to fault any macOS-evicted GGUF pages back into
// RAM while the user is speaking, without taking the inference lock or touching
// Metal.
func warmLocal(m localmodel.Model) {
	path := localmodel.Path(m)
	localMu.Lock()
	l := loaded
	same := l != nil && loadedPath == path
	localMu.Unlock()
	if !same {
		loadLocal(m) // an error comes back again from Rewrite
		return
	}
	t := time.Now()
	pages, cold := l.Touch()
	if pages > 0 {
		log.Info(fmt.Sprintf("model_touch engine=llama pages=%d cold=%d ms=%.1f",
			pages, cold, float64(time.Since(t).Microseconds())/1000))
	}
}

// unloadLocal frees the resident model, if any. It waits for a running
// loadLocal and Close waits for a running Generate, so Release runs it in the
// background.
func unloadLocal() {
	localMu.Lock()
	defer localMu.Unlock()
	closeLocalLocked()
}

// Shutdown also blocks late warmups and Settings tests. Hold localMu
// through Close so a background unload cannot outlive process shutdown.
func Shutdown() {
	localMu.Lock()
	defer localMu.Unlock()
	stopped = true
	closeLocalLocked()
}

func closeLocalLocked() {
	if loaded != nil {
		loaded.Close()
		loaded, loadedPath = nil, ""
	}
}

// Zee saves profiles once. Match the exact polish templates shipped in
// defaults.json, including older copies still in config.json. When the
// template changes, add its SHA-256 here and keep the previous entries.
func localCopyBias(c config.PostTranscribe) float32 {
	if c.Active != "polish" {
		return 0
	}
	const polishCopyBias = 2
	switch fmt.Sprintf("%x", sha256.Sum256([]byte(c.Profiles[c.Active].Prompt))) {
	case "f831ea8c9cff0f15bf6b10789e9f0002647c9903c50ba305df91d62758e57922", // 2d4a070
		"276edf9820b34bda74a353aa75adbe5327b459aa3c526ac1bd6acd90691ad637": // 54052f9
		return polishCopyBias
	}
	return 0
}

// completeLocal runs one rewrite on the local model. It has no timeout: a
// llama generation cannot be cut short, and maxTokens bounds it instead.
func completeLocal(m localmodel.Model, system, text string, maxTokens int, copyBias float32) (string, error) {
	l, err := loadLocal(m)
	if err != nil {
		return "", err
	}
	out, err := l.Generate(gemma4Prompt(system, userMessage(text)), maxTokens, copyBias)
	if err != nil {
		return "", err
	}
	return cleanReply(m.ID, out)
}

// gemma4Prompt renders one system + user turn in Gemma 4's chat format, with
// thinking off (no <|think|> line). llama.cpp's C API does not know this
// template at the pinned commit, so it is written out here; every EngineLlama
// model in the registry is a Gemma 4.
func gemma4Prompt(system, user string) string {
	return "<|turn>system\n" + system + "<turn|>\n<|turn>user\n" + user + "<turn|>\n<|turn>model\n"
}
