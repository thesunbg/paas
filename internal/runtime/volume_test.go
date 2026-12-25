package runtime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/thesunbg/paas/internal/model"
)

func TestVolumeDir(t *testing.T) {
	data := t.TempDir()
	host, err := volumeDir(data, "svc", model.Volume{Name: "data"})
	if err != nil || host != filepath.Join(data, "volumes/svc/data") {
		t.Fatal(host, err)
	}
	if _, err := volumeDir(data, "svc", model.Volume{Name: "."}); err == nil {
		t.Error(`"." mounts the directory of all volumes`)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(data, "volumes/svc/x")); err != nil {
		t.Fatal(err)
	}
	if _, err := volumeDir(data, "svc", model.Volume{Name: "x"}); err == nil {
		t.Error("a symlink was accepted as a volume")
	}
}
