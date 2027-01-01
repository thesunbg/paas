package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/thesunbg/paas/internal/proto"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func read(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

// A tenant controls everything below its volume: no link there leads the agent
// to a file of the node or of another tenant.
func TestVolumeSymlinks(t *testing.T) {
	a := moveAgent(t)
	data, host := a.cfg.DataDir, t.TempDir()
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			b, _ := io.ReadAll(r.Body)
			got = string(b)
			return
		}
		_, _ = w.Write([]byte("downloaded"))
	}))
	defer srv.Close()
	transfer := func(method, path string) string {
		got = ""
		return a.handleTransfer(context.Background(), &proto.TransferRequest{Method: method, Path: path, URL: srv.URL}).Error
	}

	secret := filepath.Join(host, "secret")
	write(t, secret, "host secret")
	write(t, filepath.Join(data, "volumes/other/data/f"), "other tenant")
	wal := filepath.Join(data, "volumes/svc/wal/archive")
	write(t, filepath.Join(wal, "ok"), "segment")
	symlink(t, secret, filepath.Join(wal, "abs"))
	symlink(t, "../../../other/data/f", filepath.Join(wal, "rel"))
	symlink(t, host, filepath.Join(data, "volumes/svc/evil/archive"))
	if err := syscall.Mkfifo(filepath.Join(wal, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}

	if e := transfer(http.MethodPut, "volumes/svc/wal/archive/ok"); e != "" || got != "segment" {
		t.Fatalf("regular file: %q %q", e, got)
	}
	for _, p := range []string{"wal/archive/abs", "wal/archive/rel", "wal/archive/fifo", "evil/archive/secret", "wal/archive"} {
		if e := transfer(http.MethodPut, "volumes/svc/"+p); e == "" || got != "" {
			t.Errorf("uploaded %s: %q %q", p, e, got)
		}
	}
	if e := transfer(http.MethodGet, "volumes/svc/evil/archive/new"); e == "" {
		t.Error("downloaded through a link")
	}
	if e := transfer(http.MethodGet, "volumes/svc/wal/archive/abs"); e != "" {
		t.Errorf("a link at the target is replaced: %s", e)
	}
	if read(secret) != "host secret" || read(filepath.Join(wal, "abs")) != "downloaded" {
		t.Error("the download wrote through the link")
	}
	if e := transfer(http.MethodGet, "backups/db/x.dump"); e != "" || read(filepath.Join(data, "backups/db/x.dump")) != "downloaded" {
		t.Errorf("backup download: %s", e)
	}

	remove := func(p ...string) { a.handleRemoveFiles(context.Background(), &proto.RemoveFilesRequest{Paths: p}) }
	remove("volumes/svc/evil/archive/secret", "volumes/svc/wal/archive/ok", "volumes/svc/missing/x", "volumes/gone/x/y")
	if read(secret) == "" {
		t.Fatal("deleted a host file through a link")
	}
	if _, err := os.Stat(filepath.Join(wal, "ok")); err == nil {
		t.Error("regular file not deleted")
	}
	remove("volumes/svc")
	if _, err := os.Stat(filepath.Join(data, "volumes/svc")); err == nil {
		t.Error("volume directory not deleted")
	}
	if read(secret) == "" || read(filepath.Join(data, "volumes/other/data/f")) == "" {
		t.Error("deleting a volume followed its links")
	}
}

// The operator may keep a directory of the data dir on another disk.
func TestOperatorSymlink(t *testing.T) {
	a := moveAgent(t)
	disk := t.TempDir()
	symlink(t, disk, filepath.Join(a.cfg.DataDir, "volumes"))
	write(t, filepath.Join(disk, "svc/data/f"), "x")
	a.handleRemoveFiles(context.Background(), &proto.RemoveFilesRequest{Paths: []string{"volumes/svc/data/f"}})
	if _, err := os.Stat(filepath.Join(disk, "svc/data/f")); err == nil {
		t.Error("not deleted")
	}
}

func TestPITRPrepare(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root (chown)")
	}
	req := &proto.PITRPrepareRequest{BaseBackup: "volumes/svc/restore-base.tar.gz", WALSource: "volumes/svc/restore-wal",
		DataDir: "volumes/svc/data/pgdata", WALDest: "volumes/svc/wal", TargetTime: "2026-01-02T03:04:05Z"}
	setup := func(t *testing.T) (*Agent, string) {
		a := moveAgent(t)
		dir := filepath.Join(a.cfg.DataDir, "volumes/svc")
		write(t, filepath.Join(dir, "restore-wal/000000010000000000000001"), "wal")
		f, err := os.Create(filepath.Join(dir, "restore-base.tar.gz"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		zw := gzip.NewWriter(f)
		tw := tar.NewWriter(zw)
		for _, e := range [][2]string{{"PG_VERSION", "17"}, {"base/1/2", "rows"}, {"postgresql.auto.conf", "a = 1\n"}} {
			if err := tw.WriteHeader(&tar.Header{Name: e[0], Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(e[1])), Uid: 999, Gid: 998}); err != nil {
				t.Fatal(err)
			}
			_, _ = tw.Write([]byte(e[1]))
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return a, dir
	}

	a, dir := setup(t)
	if err := a.pitrPrepare(req); err != nil {
		t.Fatal(err)
	}
	if read(filepath.Join(dir, "data/pgdata/base/1/2")) != "rows" || read(filepath.Join(dir, "wal/archive/000000010000000000000001")) != "wal" {
		t.Error("files are missing")
	}
	if c := read(filepath.Join(dir, "data/pgdata/postgresql.auto.conf")); len(c) < 50 || c[:6] != "a = 1\n" {
		t.Errorf("configuration: %q", c)
	}
	st, err := os.Stat(filepath.Join(dir, "data/pgdata/recovery.signal"))
	if err != nil || st.Sys().(*syscall.Stat_t).Uid != 999 {
		t.Errorf("recovery.signal: %v", err)
	}

	// The tenant started the new server's container first and planted links.
	for _, link := range []string{"wal/archive", "data/pgdata", "wal"} {
		a, dir := setup(t)
		host := t.TempDir()
		symlink(t, host, filepath.Join(dir, link))
		if err := a.pitrPrepare(req); err == nil {
			t.Errorf("%s: accepted", link)
		}
		if l, _ := os.ReadDir(host); len(l) != 0 {
			t.Errorf("%s: wrote to the host: %v", link, l)
		}
	}
}
