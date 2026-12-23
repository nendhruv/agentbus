//go:build integration

package gitmirror

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage"

	"github.com/staysup/agentbus/testwait"
)

// held is a Decide that holds each push until the test lets it go, by its
// new commit: what a person's approval is to the mirror.
type held struct {
	mu   sync.Mutex
	at   map[string]chan error
	seen []Update
}

func hold(b *box) *held {
	h := &held{at: map[string]chan error{}}
	b.setDecide(func(u Update) error {
		h.mu.Lock()
		ch := h.at[u.New]
		if ch == nil {
			ch = make(chan error, 1)
			h.at[u.New] = ch
		}
		h.seen = append(h.seen, u)
		h.mu.Unlock()
		return <-ch
	})
	return h
}

func (h *held) arrived(n int) func() bool {
	return func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.seen) >= n }
}

func (h *held) let(id string, err error) {
	h.mu.Lock()
	ch := h.at[id]
	if ch == nil {
		ch = make(chan error, 1)
		h.at[id] = ch
	}
	h.mu.Unlock()
	ch <- err
}

type pushed struct {
	out string
	ok  bool
}

func pushAsync(t *testing.T, dir string, args ...string) <-chan pushed {
	ch := make(chan pushed, 1)
	go func() {
		out, ok := try(t, dir, args...)
		ch <- pushed{out, ok}
	}()
	return ch
}

// P1 1 (review 5): nothing a push brings is readable by another request
// until the remote has taken it. A push refused by the rules, by a person
// and by the remote leaves its commit in no store a fetch reads, and no
// staging folder; once a push of it is accepted, the mirror holds it. On
// round 5 receive-pack wrote the pack into the mirror before the rules
// ran, so each refused commit was in the mirror, and fetchable by its id.
func TestRefusedPushIsNeverReadable(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	b := newBox(t, u)
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", b.url(), clone)
	run(t, clone, "checkout", "-q", "-b", "agent/q")
	id := commit(t, clone, "q.txt", "the push's own\n")
	other := filepath.Join(dir, "o")
	run(t, dir, "clone", "-q", b.url(), other)
	unreadable := func(how string) {
		t.Helper()
		if b.has(t, id) {
			t.Errorf("%s: the refused commit is in the mirror", how)
		}
		if out, ok := try(t, other, "fetch", "-q", "origin", id); ok {
			t.Errorf("%s: another clone fetched the refused commit: %s", how, out)
		}
		if s := b.staged(t); len(s) != 0 {
			t.Errorf("%s: staging left %v", how, s)
		}
	}
	if _, ok := try(t, clone, "push", "origin", "HEAD:refs/heads/main"); ok {
		t.Fatal("a push to main was taken")
	}
	unreadable("refused by the rules")
	b.setDecide(func(Update) error { return errors.New("a person refused the push") })
	if _, ok := try(t, clone, "push", "origin", "agent/q"); ok {
		t.Fatal("a refused push was taken")
	}
	unreadable("refused by a person")
	b.setDecide(nil)
	hook := filepath.Join(u.root, "o", "r.git", "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := try(t, clone, "push", "origin", "agent/q"); ok {
		t.Fatal("a push the remote declined was taken")
	}
	unreadable("refused by the remote")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, clone, "push", "-q", "origin", "agent/q")
	if !b.has(t, id) {
		t.Fatal("the accepted push's commit is not in the mirror")
	}
	run(t, other, "fetch", "-q", "origin", "agent/q")
}

// P1 2 and P2 3 (review 5): the mirror's refs move only to what the
// remote shows, under the mirror's lock, and the remote moves only from
// the old tip the rules approved. Two boxes create agent/r at once, one
// with C1, one with C2, a child of C1; both are approved, C1 lands first.
// C2's create was approved from "absent": the remote has C1 now, so
// nothing moves, the box is told the branch moved, and the mirror and the
// remote both hold C1. On round 5 the second push went up unchecked and,
// C2 being a fast-forward of C1, the remote moved to C2 while the mirror
// kept C1.
func TestRacingCreatesMoveOnlyFromTheApprovedTip(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	b := newBox(t, u)
	h := hold(b)
	dir := t.TempDir()
	x := filepath.Join(dir, "x")
	run(t, dir, "clone", "-q", b.url(), x)
	run(t, x, "checkout", "-q", "-b", "agent/r")
	c1 := commit(t, x, "one.txt", "one\n")
	c2 := commit(t, x, "two.txt", "two\n")
	y := filepath.Join(dir, "y")
	run(t, dir, "clone", "-q", b.url(), y)
	run(t, y, "fetch", "-q", x, "agent/r")
	first := pushAsync(t, x, "push", "origin", c1+":refs/heads/agent/r")
	second := pushAsync(t, y, "push", "origin", c2+":refs/heads/agent/r")
	testwait.Until(t, "both creates are held", h.arrived(2))
	h.let(c1, nil)
	if got := testwait.Recv(t, "the first push ends", first); !got.ok {
		t.Fatalf("the first create: %s", got.out)
	}
	h.let(c2, nil)
	got := testwait.Recv(t, "the second push ends", second)
	if got.ok || !strings.Contains(got.out, whyStale) {
		t.Fatalf("the second create: %v %s", got.ok, got.out)
	}
	if at := u.ref(t, "refs/heads/agent/r"); at != c1 {
		t.Fatalf("the remote's agent/r is %s, want C1 %s (C2 %s)", at, c1, c2)
	}
	if at, _ := try(t, b.mirror("r"), "rev-parse", "refs/heads/agent/r"); strings.TrimSpace(at) != c1 {
		t.Fatalf("the mirror's agent/r is %s, want C1 %s", at, c1)
	}
}

// P2 3 (review 5): the push names old to new. agent/l is at X in the
// mirror and at the remote; the box pushes N, a child of Y, a child of X;
// while it is held for a person, the remote moves to Y by another way.
// Approved from X, nothing moves: the remote stays at Y, the push ends
// rejected, the mirror stays at X. On round 5 go-git pushed from the tip
// the remote showed, so the remote moved to N.
func TestRemoteMovedSinceApprovalMovesNothing(t *testing.T) {
	u := newUpstream(t)
	work := u.repo(t)
	run(t, work, "push", "-q", "up", "main:refs/heads/agent/l")
	xid := u.ref(t, "refs/heads/agent/l")
	b := newBox(t, u)
	h := hold(b)
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", "-b", "agent/l", b.url(), clone)
	yid := commit(t, clone, "y.txt", "y\n")
	nid := commit(t, clone, "n.txt", "n\n")
	done := pushAsync(t, clone, "push", "origin", "agent/l")
	testwait.Until(t, "the push is held", h.arrived(1))
	run(t, clone, "push", "-q", filepath.Join(u.root, "o", "r.git"), yid+":refs/heads/agent/l")
	h.let(nid, nil)
	got := testwait.Recv(t, "the push ends", done)
	// go-git's lease finds the remote moved and sends nothing (whyNotSent).
	if got.ok || !strings.Contains(got.out, whyNotSent) {
		t.Fatalf("the push: %v %s", got.ok, got.out)
	}
	if at := u.ref(t, "refs/heads/agent/l"); at != yid {
		t.Fatalf("the remote's agent/l is %s, want Y %s (N %s)", at, yid, nid)
	}
	if at, _ := try(t, b.mirror("r"), "rev-parse", "refs/heads/agent/l"); strings.TrimSpace(at) != xid {
		t.Fatalf("the mirror's agent/l is %s, want X %s", at, xid)
	}
	if out := b.last(); out.Push != PushRejected {
		t.Fatalf("outcome %+v", out)
	}
}

// P2 5 (review 5): a mirror is made only by a fetch that worked. A clone
// of a repository the remote does not have leaves no folder and no lock;
// a prefix keeps at most its limit of mirrors, and one more makes none;
// when the remote answers that it no longer has a repository, its mirror
// goes. On round 5 the folder was made before the
// remote was asked, and stayed.
func TestMirrorsAreMadeOnlyWhenReadable(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	u.repoNamed(t, "s")
	u.repoNamed(t, "t")
	b := newBoxWith(t, u, func(m *Mirrors) { m.limit = 2 })
	dir := t.TempDir()
	if out, ok := try(t, dir, "clone", "-q", b.srv.URL+"/o/none.git", filepath.Join(dir, "n")); ok {
		t.Fatalf("a clone of no repository: %s", out)
	}
	if _, err := os.Stat(b.mirror("none")); !os.IsNotExist(err) {
		t.Fatalf("a failed fetch left a folder: %v", err)
	}
	if s := b.staged(t); len(s) != 0 {
		t.Fatalf("a failed fetch left staging %v", s)
	}
	b.m.mu.Lock()
	locks := len(b.m.locks)
	b.m.mu.Unlock()
	if locks != 0 {
		t.Fatalf("%d lock entries left", locks)
	}
	if got := b.last(); got.Why != whyUnread {
		t.Fatalf("outcome %+v", got)
	}
	run(t, dir, "clone", "-q", b.srv.URL+"/o/r.git", filepath.Join(dir, "r"))
	run(t, dir, "clone", "-q", b.srv.URL+"/o/s.git", filepath.Join(dir, "s"))
	if _, ok := try(t, dir, "clone", "-q", b.srv.URL+"/o/t.git", filepath.Join(dir, "t")); ok {
		t.Fatal("a third mirror over the limit of two was made")
	}
	if _, err := os.Stat(b.mirror("t")); !os.IsNotExist(err) || b.last().Why != whyFull {
		t.Fatalf("over the limit: %v %+v", err, b.last())
	}
	if err := os.Rename(filepath.Join(u.root, "o", "r.git"), filepath.Join(u.root, "o", "moved.git")); err != nil {
		t.Fatal(err)
	}
	if _, ok := try(t, filepath.Join(dir, "r"), "fetch", "-q"); ok {
		t.Fatal("a fetch the remote refused worked")
	}
	if _, err := os.Stat(b.mirror("r")); !os.IsNotExist(err) {
		t.Fatalf("the mirror of a repository the remote no longer has is still there: %v", err)
	}
}

// P2 6 (review 5): at most so many mirror operations run at once, and a
// push held for a person gives its place up. With one place: a clone held
// at the remote keeps another waiting, which never reaches the remote
// until the first ends; then a push held for a person lets a clone run.
// On round 5 nothing bounded them.
func TestMirrorOperationsAreAdmitted(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	u.repoNamed(t, "s")
	b := newBoxWith(t, u, func(m *Mirrors) { m.slots = make(chan struct{}, 1) })
	gate := make(chan struct{})
	u.mu.Lock()
	u.gate = gate
	u.mu.Unlock()
	dir := t.TempDir()
	first := pushAsync(t, dir, "clone", "-q", b.srv.URL+"/o/r.git", filepath.Join(dir, "r"))
	asked := func(repo string) func() bool {
		return func() bool {
			u.mu.Lock()
			defer u.mu.Unlock()
			for _, p := range u.asked {
				if strings.HasPrefix(p, "/o/"+repo+".git/") {
					return true
				}
			}
			return false
		}
	}
	testwait.Until(t, "the first clone reaches the remote", asked("r"))
	second := pushAsync(t, dir, "clone", "-q", b.srv.URL+"/o/s.git", filepath.Join(dir, "s"))
	testwait.Until(t, "the second clone waits for a place", func() bool { return b.m.waiting.Load() == 1 })
	if asked("s")() {
		t.Fatal("the second clone reached the remote while the first held the place")
	}
	u.mu.Lock()
	u.gate = nil
	u.mu.Unlock()
	close(gate)
	for _, ch := range []<-chan pushed{first, second} {
		if got := testwait.Recv(t, "a clone ends", ch); !got.ok {
			t.Fatalf("a clone: %s", got.out)
		}
	}
	h := hold(b)
	run(t, filepath.Join(dir, "r"), "checkout", "-q", "-b", "agent/h")
	id := commit(t, filepath.Join(dir, "r"), "h.txt", "h\n")
	push := pushAsync(t, filepath.Join(dir, "r"), "push", "origin", "agent/h")
	testwait.Until(t, "the push is held", h.arrived(1))
	run(t, dir, "clone", "-q", b.srv.URL+"/o/s.git", filepath.Join(dir, "s2"))
	h.let(id, nil)
	if got := testwait.Recv(t, "the push ends", push); !got.ok {
		t.Fatalf("the push: %s", got.out)
	}
}

// failingStore is a storage that fails, with an error that names a file of
// control's, as a full disk would.
type failingStore struct{ storage.Storer }

const storageMark = "/srv/control/mirrors/MARKERfile"

func (failingStore) PackfileWriter() (io.WriteCloser, error) {
	return nil, errors.New("open " + storageMark + ": no space left on device")
}

func (failingStore) EncodedObject(plumbing.ObjectType, plumbing.Hash) (plumbing.EncodedObject, error) {
	return nil, errors.New("read " + storageMark + ": input/output error")
}

// P2 7 (review 5): no go-git error text reaches the box. A push whose
// store fails gets git's report with the unpack line in fixed words; a
// clone whose store fails gets nothing of the error. On round 5 git showed
// "remote unpack failed: open /srv/control/...".
func TestStorageFailureTextNeverReachesTheBox(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	b := newBox(t, u)
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", b.url(), clone)
	run(t, clone, "checkout", "-q", "-b", "agent/f")
	commit(t, clone, "f2.txt", "f\n")
	b.setStores(func(st storage.Storer) storage.Storer { return failingStore{st} }, nil)
	out, ok := try(t, clone, "push", "origin", "agent/f")
	if ok || strings.Contains(out, "MARKER") || strings.Contains(out, "no space") || !strings.Contains(out, whyUnpack) {
		t.Fatalf("the box saw: %v %s", ok, out)
	}
	if u.ref(t, "refs/heads/agent/f") != "" {
		t.Fatal("a push whose pack failed reached the remote")
	}
	b.setStores(nil, func(st storage.Storer) storage.Storer { return failingStore{st} })
	out, _ = try(t, dir, "clone", b.url(), filepath.Join(dir, "d"))
	if strings.Contains(out, "MARKER") || strings.Contains(out, "input/output") {
		t.Fatalf("the clone saw: %s", out)
	}
	b.mu.Lock()
	got := b.got.String()
	b.mu.Unlock()
	if strings.Contains(got, "MARKER") {
		t.Fatal("a reply held the storage's error")
	}
}
