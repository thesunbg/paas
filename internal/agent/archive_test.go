package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveRoundTrip(t *testing.T) {
	src := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(src, "a/b"), 0o750))
	must(os.WriteFile(filepath.Join(src, "a/b/data.db"), []byte("hello"), 0o640))
	must(os.Symlink("/etc", filepath.Join(src, "link")))
	file := filepath.Join(t.TempDir(), "v.tar.gz")
	if _, err := archiveDir(context.Background(), src, file); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "out")
	must(extractArchive(file, dest))
	got, err := os.ReadFile(filepath.Join(dest, "a/b/data.db"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("%q %v", got, err)
	}
	if st, _ := os.Stat(filepath.Join(dest, "a")); st.Mode().Perm() != 0o750 {
		t.Fatalf("dir mode %v", st.Mode().Perm())
	}
	if l, _ := os.Readlink(filepath.Join(dest, "link")); l != "/etc" {
		t.Fatalf("symlink %q", l)
	}
}

// A symlink followed by a file "inside" it must not write outside the target.
func TestExtractRefusesSymlinkEscape(t *testing.T) {
	outside := t.TempDir()
	file := filepath.Join(t.TempDir(), "evil.tar.gz")
	f, _ := os.Create(file)
	zw := gzip.NewWriter(f)
	tw := tar.NewWriter(zw)
	_ = tw.WriteHeader(&tar.Header{Name: "x", Typeflag: tar.TypeSymlink, Linkname: outside})
	_ = tw.WriteHeader(&tar.Header{Name: "x/pwned", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3})
	_, _ = tw.Write([]byte("bad"))
	tw.Close()
	zw.Close()
	f.Close()
	if err := extractArchive(file, filepath.Join(t.TempDir(), "dest")); err == nil {
		t.Fatal("extraction through a symlink succeeded")
	}
	if _, err := os.Stat(filepath.Join(outside, "pwned")); err == nil {
		t.Fatal("wrote outside the target")
	}
}

func TestArchiveRefusesSparseFiles(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "hole"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1 << 40); err != nil {
		t.Skip(err)
	}
	f.Close()
	out := filepath.Join(t.TempDir(), "a.tar.zst")
	if _, err := archiveDir(context.Background(), dir, out); err == nil || !strings.Contains(err.Error(), "sparse") {
		t.Fatalf("err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := archiveDir(ctx, t.TempDir(), out); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestTransferErrorsHideSignedURLs(t *testing.T) {
	_, err := http.Get("http://127.0.0.1:1/bucket/key?X-Amz-Signature=abc")
	if err == nil {
		t.Skip("port 1 answers")
	}
	if got := withoutURL(err).Error(); strings.Contains(got, "Signature") || !strings.Contains(got, "127.0.0.1:1") {
		t.Fatal(got)
	}
}

func TestExecSlots(t *testing.T) {
	a := &Agent{}
	var release func()
	for i := 0; i < maxContainerExecs; i++ {
		r, ok := a.execSlot("c")
		if !ok {
			t.Fatal(i)
		}
		release = r
	}
	if _, ok := a.execSlot("c"); ok {
		t.Fatal("over the container's limit")
	}
	release()
	if _, ok := a.execSlot("c"); !ok {
		t.Fatal("slot not released")
	}
}
