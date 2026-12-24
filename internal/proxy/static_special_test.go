package proxy

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO stands for every special file (a device node needs root).
func TestServeStaticRefusesSpecialFiles(t *testing.T) {
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.js"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "app.js.gz"), 0o644); err != nil {
		t.Fatal(err)
	}
	get := func(p string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			r := httptest.NewRequest("GET", p, nil)
			r.Header.Set("Accept-Encoding", "gzip")
			ServeStatic(w, r, root, false)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("GET %s blocks", p)
		}
		return w
	}
	if w := get("/disk"); w.Code != 404 {
		t.Errorf("special file: HTTP %d", w.Code)
	}
	if w := get("/app.js"); w.Code != 200 || w.Body.String() != "ok" {
		t.Errorf("special .gz sibling: HTTP %d %q", w.Code, w.Body)
	}
}
