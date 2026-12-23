package gitmirror

// The mirrors' folder on the disk, as every part of the package writes it.

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/helper/chroot"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-billy/v6/util"
)

// disk is the mirrors' root. A file written through it is on the disk once
// it is closed, and a rename once it returns. go-git does neither, so a
// power cut could leave refs that name commits whose pack never reached the
// disk: such a mirror looks whole, and no fetch would repair it.
type disk struct {
	*osfs.RootOS
	// testNote, in this package's tests only, hears each sync and rename.
	testNote func(what, name string)
}

var _ billy.Filesystem = (*disk)(nil)

func (d *disk) note(what, name string) {
	if d.testNote != nil {
		d.testNote(what, name)
	}
}

func (d *disk) Create(name string) (billy.File, error) {
	return d.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

func (d *disk) OpenFile(name string, flag int, perm fs.FileMode) (billy.File, error) {
	f, err := d.RootOS.OpenFile(name, flag, perm)
	if err != nil || flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		return f, err
	}
	return &written{f, d}, nil
}

func (d *disk) TempFile(dir, prefix string) (billy.File, error) { return util.TempFile(d, dir, prefix) }

func (d *disk) Chroot(p string) (billy.Filesystem, error) {
	if err := d.MkdirAll(p, 0o700); err != nil {
		return nil, err
	}
	return chroot.New(d, filepath.Join(d.Root(), p)), nil
}

func (d *disk) Rename(from, to string) error {
	if err := d.RootOS.Rename(from, to); err != nil {
		return err
	}
	d.note("rename", to)
	dir, err := d.RootOS.Open(path.Dir(filepath.ToSlash(to)))
	if err != nil {
		return err
	}
	defer dir.Close()
	return synced(dir)
}

// written is a file open for writing.
type written struct {
	billy.File
	d *disk
}

func (w *written) Close() error {
	err := synced(w.File)
	if err == nil {
		w.d.note("sync", w.Name())
	}
	if cerr := w.File.Close(); err == nil {
		err = cerr
	}
	return err
}

// synced puts f on the disk. osfs's files are os.Files, which can; one that
// cannot is an error, so a go-billy that changes that is seen.
func synced(f billy.File) error {
	s, ok := f.(interface{ Sync() error })
	if !ok {
		return errNoSync
	}
	return s.Sync()
}
