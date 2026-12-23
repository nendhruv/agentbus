package gitmirror

import (
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage"
)

// freshRepo is an empty repository in a staging folder, as a push's store
// and a first fetch's are.
func freshRepo(t *testing.T) *repo {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	m, err := New(root, still, never)
	if err != nil {
		t.Fatal(err)
	}
	_, st, err := m.fresh(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func refTo(name, digit string) *plumbing.Reference {
	id := ""
	for range 40 {
		id += digit
	}
	return plumbing.NewHashReference(plumbing.ReferenceName(name), plumbing.NewHash(id))
}

// listed are the refs of st but HEAD, as "<name> <first digit>".
func listed(t *testing.T, st *repo) []string {
	t.Helper()
	it, err := st.IterReferences()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	_ = it.ForEach(func(r *plumbing.Reference) error {
		if r.Name() != plumbing.HEAD {
			out = append(out, r.Name().String()+" "+r.Hash().String()[:1])
		}
		return nil
	})
	return out
}

func set(t *testing.T, st *repo, refs ...*plumbing.Reference) {
	t.Helper()
	for _, r := range refs {
		if err := st.SetReference(r); err != nil {
			t.Fatalf("%s: %v", r.Name(), err)
		}
	}
}

// A ref is its exact name, in a staging store too: names that differ only
// in case, or where one is a folder of the other in another case, are kept,
// read, moved and removed each on its own.
func TestRefsAreTheirExactNames(t *testing.T) {
	st := freshRepo(t)
	set(t, st, refTo("refs/heads/agent/X", "1"), refTo("refs/heads/agent/x", "2"), refTo("refs/tags/V", "3"), refTo("refs/tags/v", "4"),
		refTo("refs/heads/dir", "5"), refTo("refs/heads/Dir/x", "6"))
	want := func(refs ...string) {
		t.Helper()
		if got := listed(t, st); !slices.Equal(got, refs) {
			t.Errorf("the refs are %q, want %q", got, refs)
		}
	}
	want("refs/heads/Dir/x 6", "refs/heads/agent/X 1", "refs/heads/agent/x 2", "refs/heads/dir 5", "refs/tags/V 3", "refs/tags/v 4")
	for _, name := range []plumbing.ReferenceName{"refs/heads/AGENT/x", "refs/heads/Dir", "refs/heads/DIR", "refs/heads/dir/x"} {
		if r, err := st.Reference(name); !errors.Is(err, plumbing.ErrReferenceNotFound) {
			t.Errorf("%s answers %v %v", name, r, err)
		}
	}
	if err := st.CheckAndSetReference(refTo("refs/heads/agent/X", "7"), refTo("refs/heads/agent/X", "2")); !errors.Is(err, storage.ErrReferenceHasChanged) {
		t.Errorf("a move of X from x's commit: %v", err)
	}
	if err := st.CheckAndSetReference(refTo("refs/heads/agent/X", "7"), refTo("refs/heads/agent/X", "1")); err != nil {
		t.Errorf("a move of X from its own: %v", err)
	}
	if err := st.RemoveReference("refs/tags/v"); err != nil {
		t.Error(err)
	}
	want("refs/heads/Dir/x 6", "refs/heads/agent/X 7", "refs/heads/agent/x 2", "refs/heads/dir 5", "refs/tags/V 3")
}

// A name that would break the file, or HEAD, is refused, and nothing moves.
func TestRefNamesGitRefusesAreNotKept(t *testing.T) {
	st := freshRepo(t)
	set(t, st, refTo("refs/heads/a", "1"))
	for _, name := range []string{"refs/heads/b c", "refs/heads/b\n" + "refs/heads/c", "refs/heads/../x", "b"} {
		if err := st.SetReference(refTo(name, "2")); !errors.Is(err, plumbing.ErrInvalidReferenceName) {
			t.Errorf("%q: %v", name, err)
		}
		if err := st.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.ReferenceName(name))); !errors.Is(err, plumbing.ErrInvalidReferenceName) {
			t.Errorf("HEAD to %q: %v", name, err)
		}
	}
	if got := listed(t, st); !slices.Equal(got, []string{"refs/heads/a 1"}) {
		t.Errorf("the refs are %q", got)
	}
}

// stopping is a disk on which a write stops halfway, and nothing after it
// happens, as when control is stopped. writes counts files opened to write.
type stopping struct {
	billy.Filesystem
	stop   bool
	writes int
}

var errStopped = errors.New("stopped")

func (s *stopping) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	f, err := s.Filesystem.OpenFile(name, flag, perm)
	if err == nil && flag&(os.O_WRONLY|os.O_RDWR) != 0 {
		s.writes++
		if s.stop {
			return halfFile{f}, nil
		}
	}
	return f, err
}

type halfFile struct{ billy.File }

func (h halfFile) Write(p []byte) (int, error) {
	n, _ := h.File.Write(p[:len(p)/2])
	return n, errStopped
}

// A stop in the middle of writing the refs or HEAD leaves both as they
// were, and the next write works.
func TestStopWhileRefsAreWritten(t *testing.T) {
	st := freshRepo(t)
	disk := &stopping{Filesystem: st.fs}
	st.fs = disk
	head := plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/a")
	set(t, st, refTo("refs/heads/a", "1"), refTo("refs/heads/b", "2"), head)
	disk.stop = true
	if err := st.SetReference(refTo("refs/heads/c", "3")); !errors.Is(err, errStopped) {
		t.Fatalf("the write did not stop: %v", err)
	}
	if err := st.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/b")); !errors.Is(err, errStopped) {
		t.Fatalf("the write of HEAD did not stop: %v", err)
	}
	disk.stop = false
	if got := listed(t, st); !slices.Equal(got, []string{"refs/heads/a 1", "refs/heads/b 2"}) {
		t.Errorf("after a stop the refs are %q", got)
	}
	if h, err := st.Reference(plumbing.HEAD); err != nil || h.Target() != head.Target() {
		t.Errorf("after a stop HEAD is %v %v", h, err)
	}
	set(t, st, refTo("refs/heads/c", "3"))
	if got := listed(t, st); len(got) != 3 {
		t.Errorf("the write after a stop: %q", got)
	}
}

// Changes made together are read back at once, written in one go, and
// dropped whole when what made them fails.
func TestRefsMoveTogether(t *testing.T) {
	st := freshRepo(t)
	disk := &stopping{Filesystem: st.fs}
	st.fs = disk
	failed := errors.New("the fetch failed")
	for _, c := range []struct {
		end    error
		writes int
		want   []string
	}{{failed, 0, nil}, {nil, 1, []string{"refs/heads/a 1", "refs/heads/b 2", "refs/heads/c 3"}}, {nil, 0, []string{"refs/heads/a 1", "refs/heads/b 2", "refs/heads/c 3"}}} {
		disk.writes = 0
		err := st.together(func() error {
			set(t, st, refTo("refs/heads/a", "1"), refTo("refs/heads/b", "2"), refTo("refs/heads/c", "3"))
			if len(listed(t, st)) != 3 {
				t.Error("a change is not read back while they are made")
			}
			return c.end
		})
		if !errors.Is(err, c.end) || disk.writes != c.writes || !slices.Equal(listed(t, st), c.want) {
			t.Errorf("ended %v: %v, %d writes, refs %q, want %d and %q", c.end, err, disk.writes, listed(t, st), c.writes, c.want)
		}
	}
}

// What a power cut can leave of the refs and HEAD: nothing, a part, or
// zeros. A fetch starts over from it; what reads well is left as it is.
func TestStartOverFromRefsThatCannotBeRead(t *testing.T) {
	put := func(st *repo, name, content string) {
		t.Helper()
		if err := st.replace(name, []byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ refs, head string }{
		{"1111", "ref: refs/heads/a\n"},
		{"\x00\x00\x00\x00", "ref: refs/heads/a\n"},
		{"", ""},
		{"1111", "ref: "},
		{"1111", "\x00\x00\x00\x00"},
	} {
		st := freshRepo(t)
		set(t, st, refTo("refs/heads/a", "1"))
		put(st, packedRefs, c.refs)
		put(st, "HEAD", c.head)
		if err := st.startOver(); err != nil {
			t.Fatalf("%q %q: %v", c.refs, c.head, err)
		}
		if got := listed(t, st); len(got) != 0 {
			t.Errorf("%q %q: the refs are %q", c.refs, c.head, got)
		}
		if h, err := st.Reference(plumbing.HEAD); err != nil || h.Type() != plumbing.SymbolicReference {
			t.Errorf("%q %q: HEAD is %v %v", c.refs, c.head, h, err)
		}
	}
	st := freshRepo(t)
	set(t, st, refTo("refs/heads/a", "1"), plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/a"))
	if err := st.startOver(); err != nil {
		t.Fatal(err)
	}
	if h, err := st.Reference(plumbing.HEAD); err != nil || h.Target() != "refs/heads/a" || len(listed(t, st)) != 1 {
		t.Errorf("good refs were not left as they are: %v %v %q", h, err, listed(t, st))
	}
}
