package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

var bundle = []string{"compose.yaml", "resolv.conf", ".env.example", "config.example.jsonc", "config.schema.json"}
var records = []string{".env", ".chromler-bin", ".chromler-source", ".chromler-track", ".chromler-install", ".chromler-executable"}

const receipt = ".chromler-deployment"

func writeFile(name string, data []byte, mode os.FileMode) error {
	return replace(name, bytes.NewReader(data), mode)
}

// Validate the open descriptor, so a concurrent replacement cannot turn a
// checked source into a symlink or leave a read blocked on a FIFO.
func openRegular(path string) (*os.File, os.FileMode, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, 0, input("Expected a regular file at %s.", path)
	}
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, 0, input("Expected a readable regular file at %s.", path)
	}
	return f, info.Mode().Perm(), nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	reader, _, err := openRegular(src)
	if errors.Is(err, os.ErrNotExist) {
		return input("Missing file %s.", src)
	}
	if err != nil {
		return err
	}
	defer reader.Close()
	return replace(dst, reader, mode)
}

func replace(dst string, src io.Reader, mode os.FileMode) error {
	old, err := regular(dst)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".chromler-stage-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, src)
	// A privileged update must leave the installation readable by its
	// original owner, especially the 0600 receipt and deployment settings.
	if err == nil && old != nil && os.Geteuid() == 0 {
		stat := old.Sys().(*syscall.Stat_t)
		err = tmp.Chown(int(stat.Uid), int(stat.Gid))
	}
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

func removeFile(path string) error {
	info, err := regular(path)
	if err != nil || info == nil {
		return err
	}
	return os.Remove(path)
}

type replacement struct {
	src, dst, backup string
	mode, prevMode   os.FileMode
}

func (r replacement) restore() error {
	if r.backup == "" {
		return removeFile(r.dst)
	}
	return copyFile(r.backup, r.dst, r.prevMode)
}

type transaction struct {
	stage   string
	changes []replacement
	keep    bool
}

func (tx *transaction) close() {
	if !tx.keep {
		os.RemoveAll(tx.stage)
	}
}

func (tx *transaction) add(src, dst string, mode os.FileMode) error {
	change := replacement{src: src, dst: dst, mode: mode}
	info, err := regular(dst)
	if err != nil {
		return err
	}
	if info != nil {
		change.backup = filepath.Join(tx.stage, fmt.Sprintf("previous-%d", len(tx.changes)))
		change.prevMode = info.Mode().Perm()
		if err := copyFile(dst, change.backup, 0600); err != nil {
			return err
		}
	}
	tx.changes = append(tx.changes, change)
	return nil
}

// Prepare every backup before publishing any change. An incomplete rollback
// must leave the staging directory intact for manual recovery.
func (tx *transaction) commit(d, payload deployment, bin string, existing bool) error {
	record := filepath.Join(tx.stage, "launcher-record")
	if err := writeFile(record, []byte(d.dir), 0600); err != nil {
		return err
	}
	if existing {
		for _, group := range [][]string{bundle, records} {
			for _, name := range group {
				mode := os.FileMode(0600)
				if info, err := regular(payload.path(name)); err != nil {
					return err
				} else if info != nil {
					mode = info.Mode().Perm()
				}
				if err := tx.add(payload.path(name), d.path(name), mode); err != nil {
					return err
				}
			}
		}
	}
	if err := tx.add(record, filepath.Join(bin, receipt), 0600); err != nil {
		return err
	}
	exe := payload.path(".chromler-executable")
	if !existing {
		exe = d.path(".chromler-executable")
	}
	if err := tx.add(exe, filepath.Join(bin, "chromler"), 0755); err != nil {
		return err
	}
	var empty os.FileInfo
	if !existing {
		// The native rename can atomically replace an empty directory.
		// A populated destination is never removed.
		info, err := os.Lstat(d.dir)
		if err == nil {
			if !info.IsDir() {
				return input("Installation path changed.")
			}
			empty = info
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err = unix.Rename(payload.dir, d.dir); err != nil {
			return fmt.Errorf("publish installation in %s: %w", d.dir, err)
		}
	}
	for i, change := range tx.changes {
		if err := copyFile(change.src, change.dst, change.mode); err != nil {
			var failure error
			for j := i - 1; j >= 0; j-- {
				failure = errors.Join(failure, tx.changes[j].restore())
			}
			if !existing {
				restore := os.Rename(d.dir, payload.dir)
				if restore == nil && empty != nil {
					restore = os.Mkdir(d.dir, empty.Mode().Perm())
				}
				failure = errors.Join(failure, restore)
			}
			if failure != nil {
				tx.keep = true
				return invalid("%v. Could not restore all files (%v). Backup kept in %s.", err, failure, tx.stage)
			}
			return err
		}
	}
	return nil
}
