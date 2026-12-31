// Package overlay draws the on-screen recording indicator: a Dynamic
// Island-style panel that hangs off the top of the main display, showing what
// the pipeline is doing and animating the live microphone level.
//
// The panel replaces what the tray icon and the no-speech beep used to say:
// the state is written out, and whether the mic hears you is visible in the
// bars instead of audible in a warning tone.
package overlay

import (
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// State is what the overlay tells the user right now.
type State int

const (
	Recording        State = iota // capturing; bars follow the mic
	Silent                        // capturing, but nothing heard for a while
	Transcribing                  // audio sent, waiting for text
	PostTranscribing              // text back, the post-transcribe profile runs on it
)

func (s State) label() string {
	switch s {
	case Silent:
		return "Are you talking?"
	case Transcribing:
		return "Transcribing…"
	case PostTranscribing:
		return "Post-transcribing…"
	default:
		return "Recording"
	}
}

// accent is the colour of the status dot and the level bars.
func (s State) accent() (r, g, b float64) {
	switch s {
	case Silent:
		return 1.00, 0.62, 0.04 // amber
	case Transcribing:
		return 0.04, 0.52, 1.00 // blue
	case PostTranscribing:
		return 0.22, 1.00, 0.08 // neon green
	default:
		return 1.00, 0.27, 0.23 // red
	}
}

// Levels is how many samples the scrolling meter keeps on screen.
const Levels = 30

// Show reveals the overlay, expanding it out of the notch with an empty meter
// and back in the Recording state — a session that ended while silent must not
// reopen still saying so. It is idempotent and safe from any goroutine, as is
// every other call in this package. The panel is fixed top-centre on the main
// display and ignores the mouse.
func Show() {
	notice.Lock()
	defer notice.Unlock()
	notice.active = true
	notice.timer = nil
	SetState(Recording)
	show()
}

// Hide ends the recording display. If an error is pending, the overlay
// shows it for up to five seconds before closing.
func Hide() {
	notice.Lock()
	defer notice.Unlock()
	notice.active = false
	if notice.pending != "" {
		displayError(notice.pending)
		notice.pending = ""
	} else {
		hide()
	}
}

// A recording takes priority. Keep errors raised during transcription
// visible after the cycle ends, and never hide a new recording on timeout.
var notice struct {
	sync.Mutex
	active  bool
	pending string
	timer   *time.Timer
}

func Error(message string) {
	notice.Lock()
	defer notice.Unlock()
	if notice.active {
		notice.pending = message
		return
	}
	displayError(message)
}

func displayError(message string) {
	SetTag("", "")
	SetMode("")
	setState(message, 1, 0.35, 0.27, false)
	show()
	var timer *time.Timer
	timer = time.AfterFunc(5*time.Second, func() {
		notice.Lock()
		defer notice.Unlock()
		if notice.timer == timer {
			hide()
			notice.timer = nil
		}
	})
	notice.timer = timer
}

// showsMeter reports whether the level meter means anything in this state. It
// does not once the mic is closed: there is no more audio to draw, and a row
// of flat bars only says the meter has stopped. The panel drops the row and
// shrinks to fit instead.
func (s State) showsMeter() bool { return s != Transcribing && s != PostTranscribing }

// SetState swaps the label and the accent colour, and grows or shrinks the
// panel to match what that state has to show.
func SetState(s State) {
	r, g, b := s.accent()
	setState(s.label(), r, g, b, s.showsMeter())
}

// PushLevel appends one microphone sample (0..1) to the scrolling meter. Call
// it at whatever rate the capture loop produces frames; the overlay keeps the
// last Levels samples and scrolls the rest off the left edge.
func PushLevel(v float32) {
	switch {
	case v < 0:
		v = 0
	case v > 1:
		v = 1
	}
	pushLevel(v)
}

// TagColors is the tag palette: bright hues that read as text on the black
// panel and as a fill in the light settings window. No red, amber, blue or
// green: those already mean Recording, Silent, Transcribing and
// Post-transcribing.
var TagColors = []string{
	"#64D2FF", // cyan
	"#FFD60A", // yellow
	"#BF5AF2", // purple
	"#63E6E2", // mint
	"#FF7EB6", // pink
	"#7D7AFF", // indigo
	"#C9E265", // pear
	"#E8B4FF", // lilac
}

// PickTagColor returns a random TagColors entry, preferring one not in used so
// tags stay apart until the palette runs out.
func PickTagColor(used []string) string {
	var free []string
	for _, c := range TagColors {
		if !slices.ContainsFunc(used, func(u string) bool { return strings.EqualFold(u, c) }) {
			free = append(free, c)
		}
	}
	if len(free) == 0 {
		free = TagColors
	}
	return free[rand.IntN(len(free))]
}

// SetTag shows a small label in the panel's top-right corner, drawn in color
// ("#RRGGBB"; an unreadable value falls back to the first palette entry), or
// hides it when text is "". The tag outlives Show/Hide and state changes until
// set again.
func SetTag(text, color string) {
	r, g, b, ok := parseHex(color)
	if !ok {
		r, g, b, _ = parseHex(TagColors[0])
	}
	setTag(text, r, g, b)
}

// parseHex reads "#RRGGBB" (the # is optional) into 0..1 components.
func parseHex(s string) (r, g, b float64, ok bool) {
	s = strings.TrimPrefix(s, "#")
	if len(s) != 6 {
		return 0, 0, 0, false
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, 0, 0, false
	}
	return float64(v>>16&0xff) / 255, float64(v>>8&0xff) / 255, float64(v&0xff) / 255, true
}

// Run takes over the calling thread with the platform event loop. Only
// standalone tools need it — inside zee the tray already owns the main loop,
// and every call above dispatches onto it.
func Run() { run() }

// SetMode shows a small grey label in the panel's top-left corner, mirroring
// the tag: how the tag was chosen ("auto"), or nothing when text is "". Like
// the tag, it outlives Show/Hide and state changes until set again.
func SetMode(text string) { setMode(text) }
