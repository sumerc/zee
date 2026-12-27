//go:build darwin

package permissions

/*
#cgo LDFLAGS: -framework AVFoundation -framework ApplicationServices -framework CoreFoundation
int permMicStatus(void);
int permMicRequest(void);
int permAXTrusted(void);
int permCanPost(void);
int permAXPrompt(void);
*/
import "C"

import (
	"fmt"
	"os/exec"

	"golang.org/x/sys/unix"
)

// The TCC API still calls this Accessibility. Use the name the user sees
// in Privacy & Security for the running version of macOS.
func accessibilityPaneForVersion(version string) string {
	var major, minor int
	fmt.Sscanf(version, "%d.%d", &major, &minor)
	switch {
	case major > 27 || major == 27 && minor >= 3:
		return "System & App Protection Override"
	case major == 27:
		return "Device Control and Data Access"
	default:
		return "Accessibility"
	}
}

func AccessibilityPane() string {
	version, _ := unix.Sysctl("kern.osproductversion")
	return accessibilityPaneForVersion(version)
}

// On 27.3 the Accessibility pane is separate from app control. Open
// Privacy & Security in that case and name the correct pane in Setup.
func OpenAccessibilitySettings() {
	url := "x-apple.systempreferences:com.apple.preference.security"
	if AccessibilityPane() != "System & App Protection Override" {
		url += "?Privacy_Accessibility"
	}
	if err := exec.Command("/usr/bin/open", url).Run(); err != nil {
		_ = exec.Command("/usr/bin/open", "-a", "System Settings").Run()
	}
}

// OpenMicrophoneSettings opens System Settings at Privacy & Security →
// Microphone (for the previously-denied case, which macOS won't re-prompt).
func OpenMicrophoneSettings() {
	exec.Command("open", "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone").Start()
}

// MicrophoneStatus reports the current microphone authorization without prompting.
func MicrophoneStatus() MicStatus { return micStatusFromC(int(C.permMicStatus())) }

// RequestMicrophone triggers the microphone prompt (when not yet determined) and
// blocks until there is a definitive answer. If the user previously denied,
// macOS will not prompt again and this returns MicDenied immediately.
func RequestMicrophone() MicStatus {
	if C.permMicRequest() == 1 {
		return MicGranted
	}
	return MicDenied
}

// HasAccessibility reports whether this process is trusted for the Accessibility
// API (global hotkey monitoring + synthetic paste), without prompting.
func HasAccessibility() bool { return C.permAXTrusted() == 1 }

// InitialAccessibility avoids adding a disabled row on first launch. The
// event-posting preflight can stay false after a grant. Once the user opens
// Accessibility, poll HasAccessibility directly, as the CLI does.
func InitialAccessibility() bool { return C.permCanPost() == 1 && HasAccessibility() }

// RequestAccessibility shows the system prompt directing the user to grant
// Accessibility in System Settings and returns the trust state at call time
// (almost always false the first time — the grant lands asynchronously, so poll
// HasAccessibility afterwards).
func RequestAccessibility() bool { return C.permAXPrompt() == 1 }

func micStatusFromC(s int) MicStatus {
	switch s {
	case 3:
		return MicGranted
	case 2, 1: // denied or restricted — both mean "cannot record, no prompt"
		return MicDenied
	default:
		return MicNotDetermined
	}
}
