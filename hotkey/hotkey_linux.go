//go:build linux

package hotkey

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	evKey    = 1
	keyPress = 1
	keyRel   = 0
)

const inputEventSize = 24

// Linux evdev scancodes for the modifier groups, by canonical name.
var linuxMods = map[string][]uint16{
	"ctrl":   {29, 97},   // L/R Ctrl
	"shift":  {42, 54},   // L/R Shift
	"option": {56, 100},  // L/R Alt
	"cmd":    {125, 126}, // L/R Meta/Super
}

// DefaultCombo is the built-in hotkey (Option/Alt+Space); 57 is KEY_SPACE.
func DefaultCombo() Combo {
	return Combo{Mods: []string{"option"}, Key: 57, Label: "⌥Space"}
}

type linuxHotkey struct {
	keydown chan struct{}
	keyup   chan struct{}

	mu    sync.Mutex
	files []*os.File
	stop  chan struct{}
	wg    sync.WaitGroup
	combo Combo
}

func New(c Combo) Hotkey {
	if c.IsZero() {
		c = DefaultCombo()
	}
	return &linuxHotkey{
		keydown: make(chan struct{}, 1),
		keyup:   make(chan struct{}, 1),
		combo:   c,
	}
}

func (h *linuxHotkey) Register() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.startLocked()
}

// validateCombo rejects a combo that can't bind safely: no modifier (would
// grab a bare key system-wide), an unrecognized modifier name, or a key code
// the uint16 evdev cast would silently truncate. Mirrors the darwin/windows
// backend, which validates on both Register and Rebind.
func validateCombo(c Combo) error {
	if !hasModifier(c.Mods) {
		return fmt.Errorf("hotkey needs at least one modifier")
	}
	for _, m := range c.Mods {
		if _, ok := linuxMods[m]; !ok {
			return fmt.Errorf("unsupported hotkey modifier %q on linux", m)
		}
	}
	if c.Key < 0 || c.Key > 0xffff {
		return fmt.Errorf("hotkey key code %d out of range", c.Key)
	}
	return nil
}

func (h *linuxHotkey) startLocked() error {
	if err := validateCombo(h.combo); err != nil {
		return err
	}
	keyCode := uint16(h.combo.Key)
	var modGroups [][]uint16
	for _, m := range h.combo.Mods {
		modGroups = append(modGroups, linuxMods[m])
	}

	keyboards, err := findKeyboards()
	if err != nil {
		return fmt.Errorf("finding keyboards: %w", err)
	}
	if len(keyboards) == 0 {
		return fmt.Errorf("no keyboard devices found (is user in 'input' group?)")
	}

	h.stop = make(chan struct{})
	for _, path := range keyboards {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		h.files = append(h.files, f)
		h.wg.Add(1)
		go h.readEvents(f, modGroups, keyCode, h.stop)
	}
	if len(h.files) == 0 {
		h.stop = nil
		return fmt.Errorf("could not open any keyboard device (run: sudo usermod -aG input $USER, then re-login)")
	}
	return nil
}

func (h *linuxHotkey) stopLocked() {
	if h.stop != nil {
		close(h.stop)
		h.stop = nil
	}
	for _, f := range h.files {
		f.Close()
	}
	h.files = nil
	h.wg.Wait()
}

// readKeyEvents pumps EV_KEY events off an evdev node until stop is closed, the
// read fails, or fn returns false. Each record occupies 24 bytes.
func readKeyEvents(f *os.File, stop <-chan struct{}, fn func(code uint16, pressed, released bool) bool) {
	buf := make([]byte, inputEventSize*16)
	for {
		select {
		case <-stop:
			return
		default:
		}
		n, err := f.Read(buf)
		if err != nil {
			return
		}
		for i := 0; i+inputEventSize <= n; i += inputEventSize {
			evType := binary.LittleEndian.Uint16(buf[i+16:])
			evCode := binary.LittleEndian.Uint16(buf[i+18:])
			evValue := int32(binary.LittleEndian.Uint32(buf[i+20:]))
			if evType != evKey {
				continue
			}
			if !fn(evCode, evValue == keyPress, evValue == keyRel) {
				return
			}
		}
	}
}

func (h *linuxHotkey) readEvents(f *os.File, modGroups [][]uint16, keyCode uint16, stop chan struct{}) {
	defer h.wg.Done()
	held := make([]bool, len(modGroups))
	keyHeld := false

	readKeyEvents(f, stop, func(evCode uint16, pressed, released bool) bool {
		for gi, codes := range modGroups {
			for _, c := range codes {
				if evCode == c {
					if pressed {
						held[gi] = true
					} else if released {
						held[gi] = false
					}
				}
			}
		}

		if evCode != keyCode {
			return true
		}
		allMods := true
		for _, hh := range held {
			if !hh {
				allMods = false
				break
			}
		}
		if pressed && !keyHeld && allMods {
			keyHeld = true
			select {
			case h.keydown <- struct{}{}:
			default:
			}
		} else if released && keyHeld {
			keyHeld = false
			select {
			case h.keyup <- struct{}{}:
			default:
			}
		}
		return true
	})
}

func (h *linuxHotkey) Rebind(c Combo) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := validateCombo(c); err != nil {
		return err
	}
	prev := h.combo
	h.stopLocked()
	h.combo = c
	if err := h.startLocked(); err != nil {
		h.combo = prev
		_ = h.startLocked() // restore the previous binding
		return err
	}
	return nil
}

func (h *linuxHotkey) Current() Combo {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.combo
}

func (h *linuxHotkey) Unregister() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopLocked()
}

func (h *linuxHotkey) Keydown() <-chan struct{} { return h.keydown }
func (h *linuxHotkey) Keyup() <-chan struct{}   { return h.keyup }

func findKeyboards() ([]string, error) {
	entries, err := os.ReadDir("/dev/input")
	if err != nil {
		return nil, err
	}
	var keyboards []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "event") {
			continue
		}
		path := filepath.Join("/dev/input", e.Name())
		if isKeyboard(e.Name()) {
			keyboards = append(keyboards, path)
		}
	}
	return keyboards, nil
}

func isKeyboard(eventName string) bool {
	capsPath := filepath.Join("/sys/class/input", eventName, "device", "capabilities", "key")
	data, err := os.ReadFile(capsPath)
	if err != nil {
		return false
	}
	return len(strings.TrimSpace(string(data))) > 10
}

func Diagnose() (string, error) {
	keyboards, err := findKeyboards()
	if err != nil {
		return "", fmt.Errorf("cannot scan input devices: %w", err)
	}
	if len(keyboards) == 0 {
		return "", fmt.Errorf("no keyboard devices found (is user in 'input' group?)")
	}
	var opened string
	for _, path := range keyboards {
		f, err := os.Open(path)
		if err == nil {
			f.Close()
			opened = path
			break
		}
	}
	if opened == "" {
		return "", fmt.Errorf("found %d keyboard(s) but cannot open any (run: sudo usermod -aG input $USER)", len(keyboards))
	}
	return fmt.Sprintf("%d keyboard(s) found, opened %s", len(keyboards), opened), nil
}
