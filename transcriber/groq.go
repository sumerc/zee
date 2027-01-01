package transcriber

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
)

const (
	ModelWhisperV3Turbo = "whisper-large-v3-turbo"
	ModelWhisperV3      = "whisper-large-v3"
)

var whisperLangs = langsFromCodes([]string{
	"af", "ar", "hy", "az", "be", "bs", "bg", "ca", "zh", "hr",
	"cs", "da", "nl", "en", "et", "fi", "fr", "gl", "de", "el",
	"he", "hi", "hu", "is", "id", "it", "ja", "kn", "kk", "ko",
	"lv", "lt", "mk", "ms", "mr", "mi", "ne", "no", "fa", "pl",
	"pt", "ro", "ru", "sr", "sk", "sl", "es", "sw", "sv", "tl",
	"ta", "th", "tr", "uk", "ur", "vi", "cy",
})

var GroqModels = []ModelInfo{
	{ID: ModelWhisperV3Turbo, Label: "Whisper V3 Turbo", Stream: false, Languages: whisperLangs},
	{ID: ModelWhisperV3, Label: "Whisper V3", Stream: false, Languages: whisperLangs},
}

type Groq struct {
	baseTranscriber
	apiKey string
}

func NewGroq(apiKey string) *Groq {
	apiURL := "https://api.groq.com/openai/v1/audio/transcriptions"
	return &Groq{
		baseTranscriber: baseTranscriber{
			// Removing a key rebuilds the active provider. Don't contact Groq then.
			client: newTracedClient(apiURL, apiKey != ""),
			apiURL: apiURL,
			model:  ModelWhisperV3Turbo,
		},
		apiKey: apiKey,
	}
}

func (g *Groq) SupportedLanguages() []Language { return modelLanguages(GroqModels, g.GetModel()) }
func (g *Groq) Models() []ModelInfo            { return GroqModels }
func (g *Groq) Name() string                   { return "groq" }

func (g *Groq) NewSession(_ context.Context, cfg SessionConfig) (Session, error) {
	go g.client.Warm()
	if cfg.Stream {
		return nil, fmt.Errorf("groq does not support streaming transcription")
	}
	return newBatchSession(cfg, g.Transcribe)
}

type groqResponse struct {
	Text     string  `json:"text"`
	Language string  `json:"language"` // detected, as an English name ("Turkish")
	Duration float64 `json:"duration"`
	Segments []struct {
		Text             string  `json:"text"`
		Start            float64 `json:"start"`
		End              float64 `json:"end"`
		NoSpeechProb     float64 `json:"no_speech_prob"`
		AvgLogProb       float64 `json:"avg_logprob"`
		CompressionRatio float64 `json:"compression_ratio"`
		Temperature      float64 `json:"temperature"`
	} `json:"segments"`
}

func (g *Groq) Transcribe(audioData []byte, format, lang, hints string) (*Result, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	part, err := writer.CreateFormFile("file", "audio."+format)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(audioData); err != nil {
		return nil, err
	}

	writer.WriteField("model", g.GetModel())
	writer.WriteField("response_format", "verbose_json")
	if lang != "" {
		writer.WriteField("language", lang)
	}
	// hints are deliberately not sent. Every Groq model here is whisper, which
	// takes them as its decoder prompt, and that prompt flips the output
	// language even with a language set (same measurement as local whisper,
	// see transcriber/whisper.go).
	//
	// TODO(hints): bring vocabulary biasing back through a mechanism that is
	// not the prompt (separate PR).
	writer.Close()

	req, err := http.NewRequest("POST", g.apiURL, &body)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+g.apiKey)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("groq API error %d: %s", resp.StatusCode, string(resp.Body))
	}

	var gResp groqResponse
	if err := json.Unmarshal(resp.Body, &gResp); err != nil {
		return nil, fmt.Errorf("groq response parse error: %w", err)
	}

	var noSpeechProb, avgLogProb float64
	var segments []Segment
	if len(gResp.Segments) > 0 {
		var logProbSum float64
		for _, seg := range gResp.Segments {
			if seg.NoSpeechProb > noSpeechProb {
				noSpeechProb = seg.NoSpeechProb
			}
			logProbSum += seg.AvgLogProb
			segments = append(segments, Segment{
				Text:             seg.Text,
				NoSpeechProb:     seg.NoSpeechProb,
				AvgLogProb:       seg.AvgLogProb,
				CompressionRatio: seg.CompressionRatio,
				Temperature:      seg.Temperature,
				Start:            seg.Start,
				End:              seg.End,
			})
		}
		avgLogProb = logProbSum / float64(len(gResp.Segments))
	}

	remaining := firstNonEmpty(resp.Header, "x-ratelimit-remaining-requests")
	limit := firstNonEmpty(resp.Header, "x-ratelimit-limit-requests")

	return &Result{
		Text:         gResp.Text,
		Lang:         gResp.Language,
		Metrics:      resp.Metrics,
		RateLimit:    remaining + "/" + limit,
		NoSpeechProb: noSpeechProb,
		AvgLogProb:   avgLogProb,
		Duration:     gResp.Duration,
		Segments:     segments,
	}, nil
}
