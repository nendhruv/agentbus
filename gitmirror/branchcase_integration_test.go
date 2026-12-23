//go:build integration

package gitmirror

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
)

// packRemote makes lines ("<id> <ref>") all the refs of the remote's
// repository in the folder bare: packed, as the remote's own disk may
// ignore case.
func packRemote(t *testing.T, bare string, lines ...string) {
	t.Helper()
	for _, d := range []string{"heads", "tags"} {
		if err := errors.Join(os.RemoveAll(filepath.Join(bare, "refs", d)), os.MkdirAll(filepath.Join(bare, "refs", d), 0o755)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bare, "packed-refs"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// noLoose fails if a ref of the mirror of o/r.git has a file of its own.
func noLoose(t *testing.T, b *box) {
	t.Helper()
	err := filepath.WalkDir(filepath.Join(b.mirror("r"), "refs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("a ref has a file of its own: %s", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Through the mirror a box sees every ref the remote shows, by its exact
// name and at its own commit, on a disk that ignores case too: branches and
// tags whose names differ only in case, and a name that is a folder of
// another in another case. So it is after a first fetch, a later one, a
// move, and a prune of either of two.
func TestRefsThatDifferInCaseAreTheirOwn(t *testing.T) {
	u := newUpstream(t)
	work := u.repo(t)
	b := newBox(t, u)
	bare := filepath.Join(u.root, "o", "r.git")
	one, two, main := run(t, work, "rev-parse", "HEAD~2"), run(t, work, "rev-parse", "HEAD~1"), run(t, work, "rev-parse", "HEAD")
	run(t, work, "tag", "-a", "-m", "note", "note", one)
	run(t, work, "push", "-q", "up", "note")
	tag := run(t, work, "rev-parse", "note")
	rest := []string{one + " refs/heads/Dir/x", two + " refs/heads/dir", main + " refs/heads/main", tag + " refs/tags/V1", two + " refs/tags/v1"}
	for _, c := range []struct {
		what string
		refs []string
	}{
		{"a first fetch", []string{one + " refs/heads/Feat", two + " refs/heads/feat"}},
		{"a later fetch", []string{one + " refs/heads/Feat", two + " refs/heads/feat"}},
		{"both moved", []string{two + " refs/heads/Feat", main + " refs/heads/feat"}},
		{"Feat pruned", []string{main + " refs/heads/feat"}},
		{"Feat back", []string{one + " refs/heads/Feat", main + " refs/heads/feat"}},
		{"feat pruned", []string{one + " refs/heads/Feat"}},
		{"feat a folder", []string{one + " refs/heads/Feat", two + " refs/heads/feat/y"}},
	} {
		packRemote(t, bare, append(append([]string(nil), c.refs...), rest...)...)
		want := run(t, work, "ls-remote", bare)
		for _, line := range append(append([]string(nil), c.refs...), rest...) {
			if !strings.Contains(want, strings.Replace(line, " ", "\t", 1)) {
				t.Fatalf("%s: the remote itself does not show %s:\n%s", c.what, line, want)
			}
		}
		if got := run(t, work, "ls-remote", b.url()); got != want {
			t.Errorf("%s: through the mirror\n%s\nwant\n%s", c.what, got, want)
		}
		noLoose(t, b)
	}
	st := opened(t, b.m, "it/o/r.git")
	defer st.Close()
	for _, name := range []plumbing.ReferenceName{"refs/heads/feat", "refs/heads/FEAT", "refs/heads/Dir", "refs/tags/V2"} {
		if r, err := st.Reference(name); !errors.Is(err, plumbing.ErrReferenceNotFound) {
			t.Errorf("a read of %s, which the remote has not, answers %v %v", name, r, err)
		}
	}
}

// A push to agent/X beside agent/x is checked against X's own commit and
// moves X alone; one that makes agent/Y beside agent/y is a new branch.
func TestPushMovesOnlyTheCaseItNames(t *testing.T) {
	u := newUpstream(t)
	work := u.repo(t)
	b := newBox(t, u)
	bare := filepath.Join(u.root, "o", "r.git")
	one, two, main := run(t, work, "rev-parse", "HEAD~2"), run(t, work, "rev-parse", "HEAD~1"), run(t, work, "rev-parse", "HEAD")
	// The remote packs what a push wrote: its own disk may ignore case.
	if err := os.WriteFile(filepath.Join(bare, "hooks", "post-receive"), []byte("#!/bin/sh\nexec git pack-refs --all\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	at := map[string]string{"X": two, "x": one, "y": one}
	packRemote(t, bare, two+" refs/heads/agent/X", one+" refs/heads/agent/x", one+" refs/heads/agent/y", main+" refs/heads/main")
	for _, c := range []struct{ name, to string }{{"X", main}, {"x", two}, {"Y", two}} {
		if out, ok := try(t, work, "push", b.url(), c.to+":refs/heads/agent/"+c.name); !ok {
			t.Errorf("a push to agent/%s: %s", c.name, out)
		}
		at[c.name] = c.to
		want := ""
		for _, n := range []string{"X", "Y", "x", "y"} {
			if at[n] != "" {
				want += at[n] + "\trefs/heads/agent/" + n + "\n"
			}
		}
		want = strings.TrimSpace(want)
		if got := run(t, work, "ls-remote", bare, "refs/heads/agent/*"); got != want {
			t.Errorf("after the push to agent/%s the remote has\n%s\nwant\n%s", c.name, got, want)
		}
		// The mirror itself, before another fetch: the push brought it up.
		st := opened(t, b.m, "it/o/r.git")
		for n, id := range at {
			if r, err := st.Reference(plumbing.ReferenceName("refs/heads/agent/" + n)); err != nil || r.Hash().String() != id {
				t.Errorf("after the push to agent/%s the mirror's agent/%s is %v %v, want %s", c.name, n, r, err, id)
			}
		}
		st.Close()
		noLoose(t, b)
	}
	if left := b.staged(t); len(left) != 0 {
		t.Errorf("staging holds %q", left)
	}
}

// A mirror whose refs and HEAD a power cut left partly written is whole
// again after the next fetch, and a clone gets the remote's branch.
func TestFetchRepairsRefsThatCannotBeRead(t *testing.T) {
	u := newUpstream(t)
	work := u.repo(t)
	b := newBox(t, u)
	want := run(t, work, "ls-remote", filepath.Join(u.root, "o", "r.git"))
	run(t, work, "ls-remote", b.url())
	for name, content := range map[string]string{packedRefs: "12ab", "HEAD": ""} {
		if err := os.WriteFile(filepath.Join(b.mirror("r"), name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := run(t, work, "ls-remote", b.url()); got != want {
		t.Errorf("after the repair\n%s\nwant\n%s", got, want)
	}
	clone := filepath.Join(t.TempDir(), "c")
	run(t, work, "clone", "-q", b.url(), clone)
	if got, main := run(t, clone, "rev-parse", "HEAD"), run(t, work, "rev-parse", "HEAD"); got != main {
		t.Errorf("the clone is at %s, want %s", got, main)
	}
}
