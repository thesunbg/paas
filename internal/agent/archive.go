package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/thesunbg/paas/internal/proto"
)

// Archives of directories under the data dir: volume backups (the service's
// container frozen meanwhile) and static site copies. Owners, modes and
// symlinks are kept; extraction never follows a symlink it created.

func (a *Agent) handleArchive(ctx context.Context, req *proto.ArchiveRequest) *proto.ArchiveReply {
	defer a.work()()
	dir, err := a.dataPath(req.Dir)
	if err != nil {
		return &proto.ArchiveReply{Error: err.Error()}
	}
	file, err := a.dataPath(req.File)
	if err != nil || dir == "" || file == "" {
		return &proto.ArchiveReply{Error: "dir and file are required"}
	}
	if _, busy := a.archiving.LoadOrStore(dir, true); busy {
		return &proto.ArchiveReply{Error: "another archive of this directory is running"}
	}
	defer a.archiving.Delete(dir)
	ctx, cancel := context.WithTimeout(ctx, archiveTimeout)
	defer cancel()
	if req.PauseContainer != "" {
		if err := a.rt.Pause(ctx, req.PauseContainer); err == nil {
			defer func() { _ = a.rt.Resume(context.Background(), req.PauseContainer) }()
		} else if a.rt.Running(req.PauseContainer) {
			return &proto.ArchiveReply{Error: "freeze the container: " + err.Error()}
		} else {
			slog.Warn("archive: the container is not running", "id", req.PauseContainer, "err", err)
		}
	}
	size, err := archiveDir(ctx, dir, file)
	if err != nil {
		return &proto.ArchiveReply{Error: err.Error()}
	}
	return &proto.ArchiveReply{Size: size}
}

func (a *Agent) handleExtract(ctx context.Context, req *proto.ExtractRequest) *proto.GenericReply {
	defer a.work()()
	file, err := a.dataPath(req.File)
	if err != nil {
		return &proto.GenericReply{Error: err.Error()}
	}
	dir, err := a.dataPath(req.Dir)
	if err != nil || dir == "" || file == "" {
		return &proto.GenericReply{Error: "file and dir are required"}
	}
	if entries, _ := os.ReadDir(dir); len(entries) > 0 {
		if !req.Replace {
			return &proto.GenericReply{Error: "the target directory is not empty"}
		}
		if err := os.RemoveAll(dir); err != nil {
			return &proto.GenericReply{Error: err.Error()}
		}
	}
	if err := extractArchive(file, dir); err != nil {
		return &proto.GenericReply{Error: err.Error()}
	}
	return &proto.GenericReply{}
}

// archiveTimeout is below the two hours the control plane waits.
const archiveTimeout = 110 * time.Minute

// checkSparse refuses trees that say they are far larger than what they hold on disk:
// an archive writes every hole, so a few bytes could keep it busy for days.
func checkSparse(ctx context.Context, dir string) error {
	var apparent, stored int64
	err := walkTree(dir, func(path string, h *tar.Header) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			return nil
		}
		apparent += h.Size
		if st, err := os.Lstat(path); err == nil {
			if sys, ok := st.Sys().(*syscall.Stat_t); ok {
				stored += sys.Blocks * 512
			}
		}
		return nil
	})
	if err == nil && apparent > 10*stored+(10<<30) {
		err = fmt.Errorf("sparse files: %d GB to archive but only %d MB on disk", apparent>>30, stored>>20)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// ctxWriter stops a copy when ctx ends.
type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c ctxWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.w.Write(p)
}

func archiveDir(ctx context.Context, dir, file string) (int64, error) {
	if err := checkSparse(ctx, dir); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return 0, err
	}
	tmp := file + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	zw := gzip.NewWriter(f)
	tw := tar.NewWriter(ctxWriter{ctx, zw})
	walkErr := writeTree(tw, dir, nil)
	err = errors.Join(walkErr, tw.Close(), zw.Close(), f.Close())
	if err != nil {
		os.Remove(tmp)
		return 0, err
	}
	if err := os.Rename(tmp, file); err != nil {
		return 0, err
	}
	st, err := os.Stat(file)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// walkTree calls fn for every entry under dir that an archive keeps (directories, regular
// files, symlinks), in lexical order, with the tar header that describes it. Archives, volume
// moves and their checksums all walk a tree this way, so they agree on what it holds.
func walkTree(dir string, fn func(path string, h *tar.Header) error) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return nil // vanished while walking
		}
		link := ""
		if info.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(path); err != nil {
				return err
			}
		} else if !info.Mode().IsRegular() && !info.IsDir() {
			return nil // sockets, fifos, devices
		}
		h, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			h.Name += "/"
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			h.Uid, h.Gid = int(st.Uid), int(st.Gid)
		}
		h.Uname, h.Gname = "", ""
		return fn(path, h)
	})
}

// writeTree writes dir to tw. With sum set, every entry is also added to it.
func writeTree(tw *tar.Writer, dir string, sum *treeSum) error {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // a volume that was never created: an empty archive
	}
	if err != nil {
		return err
	}
	defer root.Close()
	return walkTree(dir, func(path string, h *tar.Header) error {
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		var content io.Writer = tw
		if sum != nil {
			sum.header(h)
			content = io.MultiWriter(tw, sum.h)
		}
		if h.Typeflag != tar.TypeReg {
			return nil
		}
		// Not by path: the container may be running and swap the file for a link.
		src, err := openRegular(root, filepath.FromSlash(h.Name))
		if err != nil {
			return err
		}
		defer src.Close()
		// A file that shrinks while copied would break the archive: copy exactly h.Size.
		_, err = io.CopyN(content, io.MultiReader(src, zeroReader{}), h.Size)
		return err
	})
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// safeParent fails when a directory on the way from root to path is a symlink.
func safeParent(root, path string) error {
	rel, err := filepath.Rel(root, filepath.Dir(path))
	if err != nil || rel == "." {
		return err
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s goes through a symlink", path)
		}
	}
	return nil
}

func extractArchive(file, dest string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	return extractTar(tar.NewReader(zr), dest, nil)
}

// extractTar unpacks tr into dest. Paths that leave dest, or go through a symlink, are refused.
// With sum set, every entry unpacked is also added to it.
func extractTar(tr *tar.Reader, dest string, sum *treeSum) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	type dirMeta struct {
		path     string
		mode     fs.FileMode
		uid, gid int
		mtime    time.Time
	}
	var dirs []dirMeta
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(filepath.FromSlash(h.Name))
		if name == "." || filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fmt.Errorf("unsafe path %q in archive", h.Name)
		}
		target := filepath.Join(dest, name)
		if err := safeParent(dest, target); err != nil {
			return err
		}
		if sum != nil {
			switch h.Typeflag {
			case tar.TypeDir, tar.TypeReg, tar.TypeSymlink:
				sum.header(h)
			}
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			dirs = append(dirs, dirMeta{target, fs.FileMode(h.Mode) & fs.ModePerm, h.Uid, h.Gid, h.ModTime})
			continue
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target) // never write through an existing symlink
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, fs.FileMode(h.Mode)&fs.ModePerm)
			if err != nil {
				return err
			}
			var w io.Writer = out
			if sum != nil {
				w = io.MultiWriter(out, sum.h)
			}
			if _, err := io.Copy(w, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			_ = os.Chmod(target, fs.FileMode(h.Mode)&fs.ModePerm) // the umask may have dropped bits
			if !h.ModTime.IsZero() {
				_ = os.Chtimes(target, h.ModTime, h.ModTime)
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(h.Linkname, target); err != nil {
				return err
			}
		default:
			continue
		}
		_ = os.Lchown(target, h.Uid, h.Gid)
	}
	// Directory modes last: a read-only directory would refuse its own files.
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		_ = os.Chmod(d.path, d.mode)
		_ = os.Lchown(d.path, d.uid, d.gid)
		if !d.mtime.IsZero() {
			_ = os.Chtimes(d.path, d.mtime, d.mtime)
		}
	}
	return nil
}
