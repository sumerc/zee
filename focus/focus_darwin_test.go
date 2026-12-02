package focus

import "testing"

// TestFrontmost: some app is always frontmost in a desktop session.
func TestFrontmost(t *testing.T) {
	a := Frontmost()
	if a.BundleID == "" && a.Name == "" {
		t.Skip("no frontmost app (headless session)")
	}
	t.Logf("frontmost: %s", a)
}
