package desktop

/*
#include <stdlib.h>
#include <notify.h>
char *zeeTemporaryDirectory(void);
int zeeWatchReopen(const char *name);
int zeeWindowNumber(void *window);
void zeeSetupPolicy(int regular);
void zeeDisableRelaunch(void);
*/
import "C"

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"golang.org/x/term"

	"zee/config"
	"zee/hotkey"
	"zee/settings"
	"zee/setup"
)

// Wails stamps each request with the native window name. A unique name
// per setup session also prevents late requests from reaching its successor.
var pages sync.Map

func serveWindow(w http.ResponseWriter, r *http.Request) {
	h, ok := pages.Load(r.Header.Get("X-Wails-Window-Name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	h.(http.Handler).ServeHTTP(w, r)
}

func onShutdown(f func()) { application.Get().OnShutdown(f) }

func runDesktop(version string, start, shutdown, resume func()) error {
	opts := application.Options{
		Name:                        "Zee",
		Mac:                         application.MacOptions{ActivationPolicy: application.ActivationPolicyAccessory},
		Assets:                      application.AssetOptions{Handler: http.HandlerFunc(serveWindow)},
		DisableDefaultSignalHandler: true,
		OnShutdown:                  shutdown,
		// Wails normally recovers listener panics and calls os.Exit.
		// Let the Go runtime write the original stack to crash_log.txt.
		PanicHandler: func(d *application.PanicDetails) { panic(d.Error) },
	}
	// The updater starts the replacement before the old process exits.
	// Deduplicate only the same release using the same configuration.
	if config.IsAppBundle() {
		name := fmt.Sprintf("zee-ui-%x", sha256.Sum256([]byte(config.Dir()+"\x00"+version)))
		// A shell can override TMPDIR. Use the same directory as Finder.
		dir := C.zeeTemporaryDirectory()
		if dir == nil {
			return fmt.Errorf("no user temporary directory")
		}
		defer C.free(unsafe.Pointer(dir))
		lock, err := lockInstance(filepath.Join(C.GoString(dir), name+".lock"))
		if err != nil {
			return fmt.Errorf("lock Zee: %w", err)
		}
		key := C.CString(name)
		defer C.free(unsafe.Pointer(key))
		if lock == nil {
			if flag.NFlag() > 0 {
				return fmt.Errorf("Zee is already running. Quit it before launching with options.")
			}
			if C.notify_post(key) != 0 {
				return fmt.Errorf("could not reopen Zee")
			}
			return nil
		}
		defer lock.Close()
		if C.zeeWatchReopen(key) != 0 {
			return fmt.Errorf("could not listen for Zee relaunches")
		}
	}
	app := application.New(opts)
	// Wails' default Help action navigates the current window away from Zee.
	app.Menu.Set(application.NewMenu().AddRole(application.AppMenu).AddRole(application.FileMenu).
		AddRole(application.EditMenu).AddRole(application.WindowMenu))
	app.Event.RegisterApplicationEventHook(events.Mac.ApplicationShouldHandleReopen, func(e *application.ApplicationEvent) {
		// The default handler would reveal every hidden window.
		e.Cancel()
		reopen(resume)
	})
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		application.InvokeSync(func() { C.zeeDisableRelaunch() })
		start()
		app.Quit()
	})
	return app.Run()
}

// Only contention means another instance owns the lock. Keep the file in
// place so all launches lock the same inode, even during a restart.
func lockInstance(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

var activeSetup *application.WebviewWindow // AppKit thread only

func reopen(resume func()) {
	application.InvokeSync(func() {
		if activeSetup != nil {
			activeSetup.Show()
			activeSetup.Focus()
			return
		}
		resume()
	})
}

func newWindow(name, title, url string, width, height int, p *page) *application.WebviewWindow {
	// Resolve the requesting window after the engine pauses the shortcut.
	// The native monitor must cancel if another window gained focus.
	p.captureShortcut = func(cancel <-chan struct{}) (hotkey.Combo, error) {
		var number int
		application.InvokeSync(func() {
			if w, ok := application.Get().Window.GetByName(name); ok {
				number = int(C.zeeWindowNumber(w.NativeWindow()))
			}
		})
		return hotkey.CaptureLocal(cancel, number)
	}
	pages.Store(name, p.api())
	return application.Get().Window.NewWithOptions(application.WebviewWindowOptions{
		// Suppress Wails' automatic Show after navigation. The user may
		// already have closed the window by the time WebKit finishes.
		Hidden: true,
		Name:   name, Title: title, URL: url, Width: width, Height: height, DisableResize: true,
		// The CSS header drag region excludes tabs and buttons. A native
		// invisible title bar would intercept clicks across the entire width.
		Mac: application.MacWindow{Backdrop: application.MacBackdropTranslucent, TitleBar: application.MacTitleBarHiddenInsetUnified},
	})
}

// Settings and Setup use the same sidebar layout and window size.
const (
	sidebarWindowWidth  = 900
	sidebarWindowHeight = 560
)

var setupID uint64 // Setup runs serially on the engine goroutine

// Setup is the only regular window. Destroy it on close so a resumed
// session starts from the saved draft with no old timers or test result.
func showSetup(repair, test bool, quit <-chan struct{}, handle func(setup.Action) (setup.Progress, error)) bool {
	setupID++
	name := fmt.Sprintf("setup-%d", setupID)
	title, url := "Set up Zee", "/setup.html"
	if repair {
		url += "?repair"
	}
	if test {
		title, url = "Zee Setup Test", "/setup.html?test"
	}
	done := make(chan struct{})
	end := sync.OnceFunc(func() { close(done) })
	var mu sync.Mutex
	var finished, closed bool
	p := &page{Settings: Settings{Current: config.Get}, setup: func(a setup.Action) (setup.Progress, error) {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return setup.Progress{}, fmt.Errorf("Setup closed.")
		}
		state, err := handle(a)
		if err == nil {
			if a.Op == "accessibility" && !state.Accessibility {
				showDragPanel()
			} else if state.Accessibility || a.Op == "cancel" {
				hideDragPanel()
			}
		}
		if err == nil && (state.Phase == "finished" || (test && a.Op == "dismiss")) {
			finished = state.Phase == "finished"
			closed = true
			end()
		}
		return state, err
	}}
	application.InvokeSync(func() {
		C.zeeSetupPolicy(1)
		activeSetup = newWindow(name, title, url, sidebarWindowWidth, sidebarWindowHeight, p)
		activeSetup.RegisterHook(events.Common.WindowClosing, func(*application.WindowEvent) { end() })
		activeSetup.Show()
		activeSetup.Focus()
	})
	select {
	case <-done:
	case <-quit:
	}
	pages.Delete(name)
	// Drain any in-flight action before the caller tears down capture.
	mu.Lock()
	closed = true
	mu.Unlock()
	application.InvokeSync(func() {
		hideDragPanel()
		activeSetup.Close()
		activeSetup = nil
		C.zeeSetupPolicy(0)
	})
	select {
	case <-quit:
		return false
	default:
		return finished
	}
}

// Wails IsVisible reports occlusion on macOS. Covering a window must
// not count as closing it and discard an unsaved edit on the next click.
var settingsHidden bool // AppKit thread only

// Settings and Update are created lazily and hidden on close. Only refresh
// hidden settings: rebuilding a visible form would discard unsaved text.
func showSettings(s Settings) {
	application.InvokeSync(func() {
		if w, ok := application.Get().Window.GetByName("settings"); ok {
			focusSettings(w)
			return
		}
		// Direct execution in a terminal can attribute access to that app,
		// even if the executable itself lives inside Zee.app.
		bundled := config.IsAppBundle() && !term.IsTerminal(int(os.Stdin.Fd())) && !term.IsTerminal(int(os.Stdout.Fd())) && !term.IsTerminal(int(os.Stderr.Fd()))
		p := &page{Settings: s, bundlePermissions: bundled, dragPanel: func(show bool) {
			application.InvokeSync(func() {
				if show && !settingsHidden {
					showDragPanel()
				} else {
					hideDragPanel()
				}
			})
		}}
		w := newWindow("settings", "Zee Settings", "/", sidebarWindowWidth, sidebarWindowHeight, p)
		var waiting bool // AppKit thread only
		whenIdle := func(f func()) { s.WhenIdle(func() { application.InvokeSync(f) }) }
		w.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
			e.Cancel()
			application.InvokeSync(func() {
				settingsHidden = true
				hideDragPanel()
				w.ExecJS("window.suspendPermissions?.()")
				w.Hide()
				if waiting || !running() {
					return
				}
				waiting = true
				go afterDownloads(running, whenIdle, func() {
					waiting = false
					if settingsHidden {
						focusSettings(w)
					}
				})
			})
		})
		w.Show()
		w.Focus()
	})
}

// A new download can start while Settings waits for dictation to finish.
// Keep the same watcher until both the downloads and recorder are idle.
func afterDownloads(busy func() bool, whenIdle func(func()), show func()) {
	for busy() {
		time.Sleep(time.Second)
	}
	whenIdle(func() {
		if busy() {
			go afterDownloads(busy, whenIdle, show)
			return
		}
		show()
	})
}

func focusSettings(w application.Window) {
	refresh := settingsHidden
	settingsHidden = false
	w.Show()
	w.Focus()
	if refresh {
		w.ExecJS("window.refreshSettings?.()")
	}
}

func showUpdate(action func(string) settings.UpdateState) {
	application.InvokeSync(func() {
		if w, ok := application.Get().Window.GetByName("update"); ok {
			w.ExecJS("window.refreshUpdate?.()")
			w.Show()
			w.Focus()
			return
		}
		hide := func() {
			application.InvokeSync(func() {
				if w, ok := application.Get().Window.GetByName("update"); ok {
					w.Hide()
				}
			})
		}
		w := newWindow("update", "Zee Update", "/update.html", 500, 360, &page{update: action, hideUpdate: hide})
		w.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) { e.Cancel(); hide() })
		w.Show()
		w.Focus()
	})
}

var reveal = func(dir string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	return application.Get().Env.OpenFileManager(dir, false)
}
var openFile = func(path string) error { return application.Get().Browser.OpenFile(path) }
