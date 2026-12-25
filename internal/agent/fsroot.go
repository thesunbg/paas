package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Containers write to their volumes as they like, symlinks included, while the
// agent works on the same files as root in the host's namespace. A path below a
// volume is therefore never opened by name: it goes through an os.Root on the
// service's volume directory, which refuses any symlink that leaves it. The
// check and the use are one operation, so a file swapped meanwhile is refused too.

// splitRoot cuts a path returned by dataPath into the directory that is trusted
// (containers cannot replace it) and the rest, relative to it.
func (a *Agent) splitRoot(clean string) (dir, rel string, err error) {
	data := filepath.Clean(a.cfg.DataDir)
	r, err := filepath.Rel(data, clean)
	if err != nil || r == "." || r == ".." || strings.HasPrefix(r, "../") {
		return "", "", fmt.Errorf("path %q is not below the data directory", clean)
	}
	parts := strings.Split(r, string(filepath.Separator))
	n := 1 // <data>/backups/...: the first directory may be a link made by the operator
	if parts[0] == "volumes" && len(parts) > 2 {
		n = 2 // <data>/volumes/<service>/...
	}
	if len(parts) == 1 {
		n = 0
	}
	return filepath.Join(append([]string{data}, parts[:n]...)...), filepath.Join(parts[n:]...), nil
}

// openRoot opens the trusted directory of a path returned by dataPath, creating
// it first when create is set.
func (a *Agent) openRoot(clean string, create bool) (*os.Root, string, error) {
	dir, rel, err := a.splitRoot(clean)
	if err != nil {
		return nil, "", err
	}
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, "", err
		}
	}
	root, err := os.OpenRoot(dir)
	return root, rel, err
}

// openRegular opens a file for reading and refuses anything that is not a
// regular file. O_NONBLOCK: opening a FIFO must not wait for a writer.
func openRegular(root *os.Root, rel string) (*os.File, error) {
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", rel)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// createFile replaces rel with a new empty file. It never writes into something
// that already exists there, which could be a link to another file or a FIFO.
func createFile(root *os.Root, rel string, mode fs.FileMode) (*os.File, error) {
	if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
}

// removePath deletes a path returned by dataPath with everything below it.
// Links are deleted, never followed out of the trusted directory.
func (a *Agent) removePath(clean string) error {
	root, rel, err := a.openRoot(clean, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(rel)
}
