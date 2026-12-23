package gitmirror

// The refs of a mirror and of a staging store: all in the one file
// packed-refs, by their exact names, and never a file each.
//
// go-git writes each ref as a file named after it, and reads that file
// first. On a disk that ignores case, refs/heads/Feat and refs/heads/feat
// are then one file, so one branch is served at the other's commit, and
// Feat/x cannot be beside feat (seen 2026-12-23, go-git v6.0.0-beta.2, on a
// Mac). Its PackRefs only packs such files once they are written, too late.
// In one file a name is text, compared byte by byte, on every disk.
//
// go-git also empties a ref's file before it writes it. Here a file is
// replaced whole, by rename, so a stop leaves the old refs or the new ones.
// Each is on the disk before anything names it (disk.go). Refs or a HEAD
// that cannot be read all the same are started over by a fetch, which writes
// all of them again (startOver).

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

const packedRefs = "packed-refs"

// errRefs: what packed-refs holds is not a list of refs.
var errRefs = errors.New("gitmirror: packed-refs cannot be read")

type refMap = map[plumbing.ReferenceName]plumbing.Hash

// repo is go-git's storage of one bare repository, with the refs kept here
// instead: every method of storer.ReferenceStorer is its own. Its writers
// come one at a time (the mirror's lock; a staging store has one request),
// and a reader beside one reads a whole file, the old or the new.
type repo struct {
	*filesystem.Storage
	fs   billy.Filesystem
	held refMap // the refs while together runs, else nil
}

var _ storer.ReferenceStorer = (*repo)(nil)

// openRepo is the one way this package opens a repository.
func openRepo(dir, alternates billy.Filesystem) *repo {
	return &repo{fs: dir, Storage: filesystem.NewStorageWithOptions(dir, cache.NewObjectLRUDefault(), filesystem.Options{AlternatesFS: alternates})}
}

// refs are the refs but HEAD.
func (r *repo) refs() (refMap, error) {
	if r.held != nil {
		return r.held, nil
	}
	refs := refMap{}
	f, err := r.fs.Open(packedRefs)
	if errors.Is(err, fs.ErrNotExist) {
		return refs, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(b)) {
		id, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		h, ok := plumbing.FromHex(id)
		if !ok || name == "" {
			return nil, errRefs
		}
		refs[plumbing.ReferenceName(name)] = h
	}
	return refs, nil
}

// change runs f on the refs and keeps what it made of them.
func (r *repo) change(f func(refMap) error) error {
	refs, err := r.refs()
	if err != nil {
		return err
	}
	if err := f(refs); err != nil || r.held != nil {
		return err
	}
	return r.write(refs)
}

// clear removes every ref but HEAD.
func (r *repo) clear() error {
	return r.change(func(refs refMap) error { clear(refs); return nil })
}

// together runs f, whose changes to the refs are written once, after it,
// or not at all when it fails: a fetch that moves thousands of refs writes
// the file one time, and no reader sees half of it.
func (r *repo) together(f func() error) error {
	refs, err := r.refs()
	if err != nil {
		return err
	}
	before := maps.Clone(refs)
	r.held = refs
	err = f()
	r.held = nil
	if err != nil || maps.Equal(before, refs) {
		return err
	}
	return r.write(refs)
}

// startOver makes refs, or a HEAD, that cannot be read empty ones. For a
// fetch only: it writes every ref and HEAD again as the remote has them.
func (r *repo) startOver() error {
	if _, err := r.refs(); errors.Is(err, errRefs) {
		if err := r.write(refMap{}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	f, err := r.fs.Open("HEAD")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	b, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return err
	}
	line := strings.TrimSuffix(string(b), "\n")
	target, symbolic := strings.CutPrefix(line, "ref: ")
	if symbolic && plumbing.ReferenceName(target).Validate() == nil {
		return nil
	}
	if _, ok := plumbing.FromHex(line); ok && !symbolic {
		return nil
	}
	return r.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.Main))
}

func (r *repo) write(refs refMap) error {
	var b bytes.Buffer
	for _, name := range slices.Sorted(maps.Keys(refs)) {
		fmt.Fprintf(&b, "%s %s\n", refs[name], name)
	}
	return r.replace(packedRefs, b.Bytes())
}

// replace puts a file with this content in name's place, whole. What a stop
// left of an earlier one is written over.
func (r *repo) replace(name string, content []byte) error {
	next := name + ".new"
	f, err := r.fs.OpenFile(next, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return r.fs.Rename(next, name)
}

// SetReference keeps ref. HEAD is the one ref with a file of its own, and
// the only symbolic one. A name git does not allow is refused, as go-git's
// storage refuses it: a fetch leaves such a ref out.
func (r *repo) SetReference(ref *plumbing.Reference) error { return r.CheckAndSetReference(ref, nil) }

// CheckAndSetReference is SetReference, if old's name is still at old.
func (r *repo) CheckAndSetReference(ref, old *plumbing.Reference) error {
	if err := ref.Name().Validate(); err != nil {
		return err
	}
	if old != nil {
		now, err := r.Reference(old.Name())
		if err != nil {
			return err
		}
		if now.Hash() != old.Hash() {
			return storage.ErrReferenceHasChanged
		}
	}
	switch {
	case ref.Name() == plumbing.HEAD && ref.Type() == plumbing.SymbolicReference:
		if err := ref.Target().Validate(); err != nil {
			return err
		}
		return r.replace("HEAD", []byte("ref: "+ref.Target().String()+"\n"))
	case ref.Name() == plumbing.HEAD:
		return r.replace("HEAD", []byte(ref.Hash().String()+"\n"))
	case ref.Type() != plumbing.HashReference:
		return errors.New("gitmirror: only HEAD is symbolic")
	}
	return r.change(func(refs refMap) error {
		refs[ref.Name()] = ref.Hash()
		return nil
	})
}

// Reference is the ref of exactly this name.
func (r *repo) Reference(name plumbing.ReferenceName) (*plumbing.Reference, error) {
	if name == plumbing.HEAD {
		return r.Storage.Reference(name)
	}
	refs, err := r.refs()
	if err != nil {
		return nil, err
	}
	h, ok := refs[name]
	if !ok {
		return nil, plumbing.ErrReferenceNotFound
	}
	return plumbing.NewHashReference(name, h), nil
}

// IterReferences are HEAD, then the refs in the order git lists them.
func (r *repo) IterReferences() (storer.ReferenceIter, error) {
	refs, err := r.refs()
	if err != nil {
		return nil, err
	}
	var list []*plumbing.Reference
	head, err := r.Reference(plumbing.HEAD)
	switch {
	case err == nil:
		list = append(list, head)
	case !errors.Is(err, plumbing.ErrReferenceNotFound):
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(refs)) {
		list = append(list, plumbing.NewHashReference(name, refs[name]))
	}
	return storer.NewReferenceSliceIter(list), nil
}

// RemoveReference removes the ref of exactly this name, if there is one.
func (r *repo) RemoveReference(name plumbing.ReferenceName) error {
	return r.change(func(refs refMap) error {
		delete(refs, name)
		return nil
	})
}

// CountLooseRefs is 0: no ref has a file of its own.
func (r *repo) CountLooseRefs() (int, error) { return 0, nil }

// PackRefs has nothing to do.
func (r *repo) PackRefs() error { return nil }
