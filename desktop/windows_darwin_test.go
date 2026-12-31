package desktop

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"zee/config"
	"zee/settings"
)

func TestWindowRoutesStaySeparate(t *testing.T) {
	config.SetDir(t.TempDir())
	defer config.SetDir("")
	for name, p := range map[string]*page{
		"settings": {},
		"setup-2":  {setup: setupStatus},
		"update":   {update: func(string) settings.UpdateState { return settings.UpdateState{} }},
	} {
		pages.Store(name, p.api())
		defer pages.Delete(name)
	}
	// The request header comes from Wails. No credentials are loaded for
	// unknown, closed, Setup or Update windows.
	for _, name := range []string{"", "setup-1", "setup-2", "update", "settings"} {
		r := httptest.NewRequest(http.MethodGet, "/api/key?provider=missing", nil)
		r.Header.Set("X-Wails-Window-Name", name)
		w := httptest.NewRecorder()
		serveWindow(w, r)
		want := http.StatusNotFound
		if name == "settings" {
			want = http.StatusOK
		}
		if w.Code != want {
			t.Errorf("window %q got %d, want %d", name, w.Code, want)
		}
	}
}

func TestInstanceLock(t *testing.T) {
	dir := t.TempDir()
	if _, err := lockInstance(dir); err == nil {
		t.Fatal("invalid lock path mistaken for another running instance")
	}
	path := filepath.Join(dir, "zee.lock")
	first, err := lockInstance(path)
	if err != nil || first == nil {
		t.Fatalf("first launch: %v", err)
	}
	defer first.Close()
	if other, err := lockInstance(path); other != nil || err != nil {
		t.Fatalf("duplicate launch: %v, %v", other, err)
	}
	first.Close()
	again, err := lockInstance(path)
	if err != nil || again == nil {
		t.Fatalf("relaunch: %v", err)
	}
	again.Close()
}

func TestSettingsReopenAfterSecondDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idle := make(chan func(), 1)
		whenIdle := func(f func()) { idle <- f }
		var busy atomic.Bool
		shown := false
		afterDownloads(busy.Load, whenIdle, func() { shown = true })
		if shown {
			t.Fatal("took focus during dictation")
		}
		// Another download started before dictation ended.
		busy.Store(true)
		(<-idle)()
		synctest.Wait()
		if shown {
			t.Fatal("reopened during the second download")
		}
		busy.Store(false)
		(<-idle)()
		if !shown {
			t.Fatal("never reopened after the second download")
		}
	})
}
