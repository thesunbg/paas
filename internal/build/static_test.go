package build

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestRemoveSpecial(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "index.html"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(sub, "link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(sub, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mknod(filepath.Join(sub, "dev"), syscall.S_IFCHR|0o644, 1<<8|5); err != nil && os.Geteuid() == 0 {
		t.Logf("no device node: %v", err)
	}
	if err := removeSpecial(dir, func(string) {}); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadDir(sub)
	if len(left) != 1 || left[0].Name() != "index.html" {
		t.Fatalf("left: %v", left)
	}
	if err := removeSpecial(filepath.Join(dir, "missing"), func(string) {}); err == nil {
		t.Error("a failed walk must fail the build")
	}
}
