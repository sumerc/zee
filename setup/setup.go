// Package setup runs the first-launch and permission repair windows.
package setup

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"path/filepath"
	"sync"
	"time"

	"zee/audio"
	"zee/config"
	"zee/encoder"
	"zee/transcriber"
)

// PendingPath holds the GUI draft or an empty mandatory-test marker.
func PendingPath() string { return filepath.Join(config.Dir(), "setup-test-pending") }

func captureDevice(want string, stop <-chan struct{}, max time.Duration, meter func(float64)) ([]byte, error) {
	ctx, err := audio.NewContext()
	if err != nil {
		return nil, err
	}
	defer ctx.Close()

	var dev *audio.DeviceInfo
	if want != "" {
		if devices, err := ctx.Devices(); err == nil {
			for i := range devices {
				if devices[i].Name == want {
					dev = &devices[i]
					break
				}
			}
		}
	}

	if want != "" && dev == nil && meter != nil {
		return nil, fmt.Errorf("%s is disconnected. Select another microphone.", want)
	}
	cap, err := ctx.NewCapture(dev, audio.CaptureConfig{
		SampleRate: encoder.SampleRate,
		Channels:   encoder.Channels,
	})
	if err != nil {
		return nil, err
	}
	defer cap.Close()

	var mu sync.Mutex
	var buf []byte
	cap.SetCallback(func(data []byte, _ uint32) {
		mu.Lock()
		buf = append(buf, data...)
		mu.Unlock()
		if meter != nil {
			var peak float64
			for len(data) >= 2 {
				peak = math.Max(peak, math.Abs(float64(int16(binary.LittleEndian.Uint16(data)))))
				data = data[2:]
			}
			meter(math.Sqrt(peak / 32768))
		}
	})
	if err := cap.Start(); err != nil {
		return nil, err
	}
	select {
	case <-stop:
	case <-time.After(max):
	}
	cap.Stop()

	mu.Lock()
	defer mu.Unlock()
	return buf, nil
}

// closeTranscriber frees a transcriber's backing resources when it has any
// (local models hold C memory the GC can't reclaim).
func closeTranscriber(tr transcriber.Transcriber) {
	if c, ok := tr.(interface{ Close() }); ok {
		c.Close()
	}
}

func runSample(tr transcriber.Transcriber, pcm []byte, lang string) (transcriber.SessionResult, error) {
	// Set it on the provider too: local providers treat an empty
	// SessionConfig.Language as "use my default", and whisper's default is
	// "en", so "" (Auto-detect) would silently become English here.
	tr.SetLanguage(lang)
	sess, err := tr.NewSession(context.Background(), transcriber.SessionConfig{
		Format:   "flac",
		Language: lang,
	})
	if err != nil {
		return transcriber.SessionResult{}, err
	}
	sess.Feed(pcm)
	return sess.Close()
}

func providerByName(name string) (transcriber.ProviderInfo, bool) {
	for _, p := range transcriber.Providers() {
		if p.Name == name {
			return p, true
		}
	}
	return transcriber.ProviderInfo{}, false
}
