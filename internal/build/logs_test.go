package build

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thesunbg/paas/internal/detect"
)

func TestRunStreaming(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var lines []string
	log := func(l string) { lines = append(lines, l) }
	// 3 MB without a newline, then more output: the reader must not stop.
	if err := runStreaming(ctx, log, "", nil, "sh", "-c", "echo one; head -c 3000000 /dev/zero | tr '\\0' x; echo; echo; echo last; printf end"); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 5 || lines[0] != "one" || !strings.HasSuffix(lines[1], "(line cut)") || len(lines[1]) > maxLogLine+20 || lines[2] != "" || lines[3] != "last" || lines[4] != "end" {
		t.Fatalf("%d lines", len(lines))
	}
	if err := runStreaming(ctx, log, "", nil, "sh", "-c", "exit 3"); err == nil {
		t.Error("a failing command succeeded")
	}
}

func TestHugeRepositoryFiles(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"package.json", "Dockerfile"} {
		f, err := os.Create(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(8 << 30); err != nil { // sparse
			t.Skip(err)
		}
		f.Close()
	}
	if _, err := detect.ReadFile(filepath.Join(dir, "package.json")); err == nil {
		t.Error("read 8 GB")
	}
	if err := vetDockerfile(filepath.Join(dir, "Dockerfile"), "p"); err == nil {
		t.Error("an unreadable Dockerfile passed the checks")
	}
	if _, err := detect.Detect(dir, detect.Options{}); err != nil {
		t.Logf("detect: %v", err)
	}
}
