// Package focus tells which app owns the focused window: the app a dictation
// is for.
package focus

// App is the frontmost app. Both fields are "" when it cannot be told.
type App struct {
	Name     string // display name, localized: "WhatsApp"
	BundleID string // stable ID to match on: "net.whatsapp.WhatsApp"
}

// Frontmost returns the app that owns the focused window. It needs no
// permission and is safe from any goroutine.
func Frontmost() App { return frontmost() }

// String is "Name · BundleID", or the one that is set.
func (a App) String() string {
	switch {
	case a.Name != "" && a.BundleID != "":
		return a.Name + " · " + a.BundleID
	case a.Name != "":
		return a.Name
	}
	return a.BundleID
}
