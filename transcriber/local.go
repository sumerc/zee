package transcriber

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"time"

	"zee/audio"
	"zee/localmodel"
	"zee/log"
)

// localEngine is the entire engine-specific surface of an on-device provider:
// one loaded model that turns PCM into text. Everything else — the desired vs
// loaded model bookkeeping, the background load, the swap, the session — is
// identical between engines and lives on localProvider below.
//
// lang is an ISO-639-1 code, "" meaning auto-detect. Parakeet has no language
// parameter at all and ignores it (its models are single-language by build);
// whisper honours it. hints is vocabulary biasing — the same string the cloud
// providers send as `prompt`; whisper feeds it in as the initial prompt,
// parakeet has nowhere to put it. "" for either means "unset".
type localEngine interface {
	Transcribe(pcm []float32, lang, hints string) (string, error)
	Close()
}

// localProvider is the offline, on-device provider shared by every local
// engine. It wraps one loaded model (decision #2: a single shared ctx;
// push-to-talk is serial) and swaps the file to change models (decision #3: the
// default is warmed in the background at startup, and switches reload in the
// background too, so the UI never blocks).
type localProvider struct {
	mu       sync.Mutex // guards the fields below; held only briefly, never across a model load
	loadMu   sync.Mutex // serializes model loads and Close
	warmGen  uint64     // read under mu or loadMu, advanced by Close under both
	modelID  string     // desired model
	loadedID string     // model currently loaded ("" while unloaded or loading)
	engine   localEngine
	lang     string

	name      string                                      // provider name, e.g. "parakeet"
	defaultID string                                      // this engine's model, used when modelID belongs to another
	hints     bool                                        // engine can bias decoding toward a vocabulary
	open      func(localmodel.Model) (localEngine, error) // load a model with this engine
	langsFor  func(localmodel.Model) []Language
}

// newLocalProvider builds a provider around one engine and warms its default
// model in the background so construction never blocks startup. The load holds
// only loadMu (not mu) while it reads the model, so metadata accessors stay
// responsive; the first session waits for it in Close via loadLocked's idempotent
// fast path. A model that is not on disk surfaces at NewSession as an error, a
// failed load at the session's Close.
func newLocalProvider(name, defaultID, defaultLang string, hints bool,
	open func(localmodel.Model) (localEngine, error),
	langsFor func(localmodel.Model) []Language) *localProvider {

	p := &localProvider{
		modelID:   defaultID,
		defaultID: defaultID,
		lang:      defaultLang,
		name:      name,
		hints:     hints,
		open:      open,
		langsFor:  langsFor,
	}
	go p.warm(0)
	return p
}

// localModels lists the registry entries belonging to one engine.
func localModels(engine string) []localmodel.Model {
	var out []localmodel.Model
	for _, m := range localmodel.All() {
		if m.Engine == engine {
			out = append(out, m)
		}
	}
	return out
}

// localProviderInfo is the registry entry shared by every local engine:
// availability is "default model on disk", status is per-file presence, and
// missing models are downloadable. compiledIn is the engine's cgo gate.
func localProviderInfo(name, label, defaultID, defaultLang string, compiledIn, hints bool,
	open func(localmodel.Model) (localEngine, error),
	langsFor func(localmodel.Model) []Language) ProviderInfo {

	models := localModels(name)
	return ProviderInfo{
		Name:         name,
		Label:        label,
		Models:       modelInfos(models, langsFor),
		Local:        true,
		Hints:        hints,
		DefaultModel: defaultID,
		Available: func() bool {
			m, ok := localmodel.ByID(defaultID)
			return compiledIn && ok && localmodel.Present(m)
		},
		New: func() Transcriber {
			return newLocalProvider(name, defaultID, defaultLang, hints, open, langsFor)
		},
		Status: func(id string) ModelStatus {
			m, ok := localmodel.ByID(id)
			// An ID belonging to the other engine is rejected, not reported ready:
			// feeding whisper weights to the parakeet loader (a hand-edited config
			// pair) has hung for 8+ minutes on CI rather than failing cleanly.
			if !ok || !compiledIn || m.Engine != name {
				return ModelStatus{} // unknown, wrong engine, or not compiled in → Unavailable
			}
			if localmodel.Present(m) {
				return ModelStatus{Ready: true}
			}
			return ModelStatus{Downloadable: true, Detail: m.HumanSize()}
		},
		Download: func(id string, progress func(float64)) error {
			m, ok := localmodel.ByID(id)
			if !ok || m.Engine != name {
				return fmt.Errorf("unknown %s model %q", name, id)
			}
			return localmodel.Download(m, progress)
		},
	}
}

// modelInfos renders registry entries as ModelInfo (for the tray).
func modelInfos(models []localmodel.Model, langsFor func(localmodel.Model) []Language) []ModelInfo {
	out := make([]ModelInfo, 0, len(models))
	for _, m := range models {
		out = append(out, ModelInfo{ID: m.ID, Label: m.Label, Stream: false, Languages: langsFor(m)})
	}
	return out
}

// A warmup queued before Close can acquire loadMu after Close returns.
// Discard it instead of reopening a model the caller just released.
func (p *localProvider) warm(gen uint64) {
	p.loadMu.Lock()
	defer p.loadMu.Unlock()
	if gen == p.warmGen {
		p.loadLocked()
	}
}

// loadLocked brings the engine in line with modelID. The caller holds loadMu.
// Release mu during the slow read so metadata access stays responsive.
func (p *localProvider) loadLocked() (localEngine, error) {
	p.mu.Lock()
	want := p.modelID
	old := p.engine
	if old != nil && p.loadedID == want {
		p.mu.Unlock()
		return old, nil
	}
	p.engine, p.loadedID = nil, ""
	p.mu.Unlock()

	if old != nil {
		old.Close()
	}

	m, err := p.resolve(want)
	if m.ID != "" && m.ID != want { // fell back to the default, see resolve
		want = m.ID
		p.mu.Lock()
		p.modelID = want
		p.mu.Unlock()
	}
	var eng localEngine
	if err == nil {
		// Register before allocating GPU resources. Shutdown takes a
		// snapshot, then waits on loadMu without holding the registry lock.
		residentMu.Lock()
		if stopping {
			residentMu.Unlock()
			return nil, fmt.Errorf("%s is shutting down", p.name)
		}
		resident[p] = true
		residentMu.Unlock()
		eng, err = p.open(m) // slow; mu released
	}
	if eng == nil {
		p.forget()
	}

	p.mu.Lock()
	p.engine, p.loadedID = eng, want
	p.mu.Unlock()
	return eng, err
}

// resolve maps a desired model ID to the file this engine loads, and fails if
// that file is not on disk.
//
// A model ID belonging to another engine is not an error, it is the normal
// state right after a provider switch: the ID persisted in config.json is
// whatever the PREVIOUS provider had selected, and it arrives here via
// SetModel before the tray ever offers this engine's own list. Fall back to
// this engine's default instead of failing every recording until the user
// happens to open the model menu. Falling back is safe because the default
// is by construction the right engine's file — what must never happen is
// loading another engine's weights, which is a hang, not an error.
func (p *localProvider) resolve(want string) (localmodel.Model, error) {
	m, ok := localmodel.ByID(want)
	if !ok || m.Engine != p.name {
		if m, ok = localmodel.ByID(p.defaultID); !ok || m.Engine != p.name {
			return localmodel.Model{}, fmt.Errorf("unknown %s model %q", p.name, p.defaultID)
		}
	}
	if !localmodel.Present(m) {
		return m, fmt.Errorf("model %q not downloaded", m.Label)
	}
	return m, nil
}

// IsLocal reports whether tr is an on-device provider. Local decode has no
// streaming and no audio encoding, so the UI greys those out.
func IsLocal(tr Transcriber) bool {
	_, ok := tr.(*localProvider)
	return ok
}

// Toucher is implemented by providers whose model can be prefetched at
// keypress; main starts Touch in the background when a recording begins.
type Toucher interface{ Touch() }

var _ Toucher = (*localProvider)(nil)

// pageToucher is the optional engine method localProvider.Touch probes
// (whisper only; parakeet's buffers are not exposed).
type pageToucher interface {
	Touch() (pages, cold int)
}

// Touch prefetches the loaded model's weights into RAM so a model macOS
// compressed during an idle spell decompresses while the user speaks, not
// after release. Cheap on a warm model, holds no inference lock, and logs the
// cold-page count — the direct measure of how cold the model was.
func (p *localProvider) Touch() {
	p.mu.Lock()
	eng := p.engine
	p.mu.Unlock()
	t, ok := eng.(pageToucher)
	if !ok {
		return
	}
	start := time.Now()
	pages, cold := t.Touch()
	if pages == 0 {
		return // closed meanwhile, or nothing CPU-addressable
	}
	log.Info(fmt.Sprintf("model_touch engine=%s pages=%d cold=%d ms=%.1f",
		p.name, pages, cold, float64(time.Since(start).Microseconds())/1000))
}

func (p *localProvider) Name() string { return p.name }

func (p *localProvider) Models() []ModelInfo {
	return modelInfos(localModels(p.name), p.langsFor)
}

func (p *localProvider) SupportedLanguages() []Language {
	if m, ok := localmodel.ByID(p.GetModel()); ok {
		return p.langsFor(m)
	}
	return []Language{{Code: "en", Label: "English"}}
}

func (p *localProvider) SetLanguage(lang string) { p.mu.Lock(); p.lang = lang; p.mu.Unlock() }
func (p *localProvider) GetLanguage() string     { p.mu.Lock(); defer p.mu.Unlock(); return p.lang }

func (p *localProvider) GetModel() string { p.mu.Lock(); defer p.mu.Unlock(); return p.modelID }

// SetModel records the desired model and warms it in the background, so a tray
// switch returns immediately instead of blocking the UI on the model load. The
// next session waits for the load only in Close, so recording overlaps it and
// hides its latency (the record→inference guard keeps switches out of an
// active cycle); a load failure surfaces there.
func (p *localProvider) SetModel(id string) {
	if m, ok := localmodel.ByID(id); ok && m.Engine == p.name {
		id = m.ID
	}
	p.mu.Lock()
	same := id == p.modelID
	p.modelID = id
	gen := p.warmGen
	p.mu.Unlock()
	if same {
		return
	}
	go p.warm(gen)
}

// Transcribe decodes a WAV file to PCM and runs one batch inference, satisfying
// the same direct-transcribe interface as the cloud providers so the file path
// (-transcribe) has a single shape. Local decode accepts WAV only; hints reach
// whichever engine can use them.
func (p *localProvider) Transcribe(audioData []byte, format, lang, hints string) (*Result, error) {
	if format != "wav" {
		return nil, fmt.Errorf("local transcription supports WAV files only (got %s)", format)
	}
	pcm, err := audio.WAVToPCM(audioData)
	if err != nil {
		return nil, fmt.Errorf("cannot read WAV: %w", err)
	}
	sess, err := p.NewSession(context.Background(), SessionConfig{Language: lang, Hints: hints})
	if err != nil {
		return nil, err
	}
	sess.Feed(pcm)
	sr, err := sess.Close()
	if err != nil {
		return nil, err
	}
	res := &Result{Text: sr.Text, Lang: sr.Lang}
	if sr.Batch != nil {
		res.InferenceMs = sr.Batch.InferenceMs
		res.Duration = sr.Batch.AudioLengthS
	}
	return res, nil
}

// NewSession returns at once, even while the model is still loading: capture
// must start on the keypress, not after the load. The session waits for the
// engine in Close. Only a model file that is missing fails here, since no
// recording could ever be transcribed with it.
func (p *localProvider) NewSession(_ context.Context, cfg SessionConfig) (Session, error) {
	if cfg.Stream {
		return nil, fmt.Errorf("%s does not support streaming", p.name)
	}
	if _, err := p.resolve(p.GetModel()); err != nil {
		return nil, err
	}
	// An explicit per-session language (the -transcribe path) wins over the
	// provider's current setting; the live hotkey path leaves it empty.
	lang := cfg.Language
	if lang == "" {
		lang = p.GetLanguage()
	}
	return &localSession{engine: p.readyEngine, lang: lang, hints: cfg.Hints, updates: make(chan string)}, nil
}

// readyEngine returns the engine for the desired model, waiting out an
// in-flight load (or loading now, after a Close or a failed load).
func (p *localProvider) readyEngine() (localEngine, error) {
	p.loadMu.Lock()
	defer p.loadMu.Unlock()
	return p.loadLocked()
}

// Setup and the menu can each own a model. Keep track of live
// allocations so even a signal during warmup has a synchronous exit path.
var (
	residentMu sync.Mutex
	resident   = make(map[*localProvider]bool)
	stopping   bool
)

// Shutdown prevents new loads and waits for all active models to close.
// It is terminal for this process. Normal provider switches use Close.
func Shutdown() {
	residentMu.Lock()
	stopping = true
	active := maps.Clone(resident)
	residentMu.Unlock()
	for p := range active {
		p.Close()
	}
}

func (p *localProvider) forget() {
	residentMu.Lock()
	delete(resident, p)
	residentMu.Unlock()
}

// Close frees the loaded model. It waits out any in-flight background load
// (loadMu) so it can't free an engine a loader is about to publish. The provider
// is reusable afterwards (the next session reloads lazily, in its Close).
func (p *localProvider) Close() {
	p.loadMu.Lock()
	defer p.loadMu.Unlock()
	p.mu.Lock()
	p.warmGen++
	eng := p.engine
	p.engine, p.loadedID = nil, ""
	p.mu.Unlock()
	if eng != nil {
		eng.Close()
	}
	p.forget()
}
