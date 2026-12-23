//go:build integration

package gitmirror

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/staysup/agentbus/testwait"
)

func pktLine(s string) string { return strconv.FormatInt(int64(len(s)+4)+0x10000, 16)[1:] + s }

// gitIn runs git in dir with stdin, and answers its stdout.
func gitIn(t *testing.T, dir string, stdin []byte, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

// P1 (review 6): the mirror is a cache of the remote, written only by
// fetching from it. A box pushes agent/u with a pack it made itself,
// which carries, beside the branch's commit, a blob no commit names. The
// push is accepted; the mirror then holds the commit, fetched from the
// remote, and not the blob, which the remote never got: no clone can fetch
// it by its id. On round 6 the accepted push's whole pack was moved into
// the mirror (store.go:406), the blob too.
func TestAcceptedPushBringsNothingTheRemoteLacks(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	b := newBox(t, u)
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", b.url(), clone)
	run(t, clone, "checkout", "-q", "-b", "agent/u")
	id := commit(t, clone, "u.txt", "the branch's own\n")
	blob := strings.TrimSpace(string(gitIn(t, clone, []byte("a blob no commit names\n"), "hash-object", "-w", "--stdin")))
	list := gitIn(t, clone, nil, "rev-list", "--objects", "origin/main.."+id)
	list = append(list, blob+"\n"...)
	pack := gitIn(t, clone, list, "pack-objects", "--stdout", "-q")
	zero := strings.Repeat("0", 40)
	body := pktLine(zero+" "+id+" refs/heads/agent/u\x00report-status\n") + "0000" + string(pack)
	resp, err := http.Post(b.url()+"/git-receive-pack", "application/x-git-receive-pack-request", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	reply, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := b.last(); got.Push != PushAccepted || got.Why != "" || !strings.Contains(string(reply), "ok refs/heads/agent/u") {
		t.Fatalf("the push: %+v %q", got, reply)
	}
	if at := u.ref(t, "refs/heads/agent/u"); at != id {
		t.Fatalf("the remote's agent/u is %q", at)
	}
	if !b.has(t, id) {
		t.Fatal("the mirror did not fetch the branch the remote took")
	}
	if b.has(t, blob) {
		t.Fatal("the mirror holds a blob of the box's pack that the remote never got")
	}
	other := filepath.Join(dir, "o")
	run(t, dir, "clone", "-q", b.url(), other)
	if out, ok := try(t, other, "fetch", "-q", "origin", blob); ok {
		t.Fatalf("a clone fetched the blob: %s", out)
	}
	if s := b.staged(t); len(s) != 0 {
		t.Fatalf("staging left %v", s)
	}
}

// P2 4 (review 6): go-git's push result decides the outcome, and nothing
// read later changes it. The remote takes N on agent/x, and its
// post-receive hook moves the branch on to M before the push's answer
// ends, as another writer would. The box and the record say accepted; the
// mirror's fetch after it holds M, as the remote does. On round 6 the
// refs read back showed M, not N, and the push was recorded unknown
// (upstream.go:170).
func TestAcceptedStaysAcceptedWhenTheBranchMovesOn(t *testing.T) {
	u := newUpstream(t)
	work := u.repo(t)
	run(t, work, "checkout", "-q", "-b", "side")
	m := commit(t, work, "m.txt", "another writer's\n")
	run(t, work, "push", "-q", "up", "side")
	hook := filepath.Join(u.root, "o", "r.git", "hooks", "post-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ngit update-ref refs/heads/agent/x "+m+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := newBox(t, u)
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", b.url(), clone)
	run(t, clone, "checkout", "-q", "-b", "agent/x")
	n := commit(t, clone, "x.txt", "the push's\n")
	out, ok := try(t, clone, "push", "origin", "agent/x")
	if !ok {
		t.Fatalf("the box: %s", out)
	}
	if got := b.last(); got.Push != PushAccepted || got.Why != "" || got.Update == nil || got.Update.New != n {
		t.Fatalf("recorded as %+v", got)
	}
	if at := u.ref(t, "refs/heads/agent/x"); at != m {
		t.Fatalf("the remote's agent/x is %s, want M %s", at, m)
	}
	if at, _ := try(t, b.mirror("r"), "rev-parse", "refs/heads/agent/x"); strings.TrimSpace(at) != m {
		t.Fatalf("the mirror's agent/x is %s, want M %s, as the remote has it", at, m)
	}
}

// infoRefsAsked counts the remote's refs lists asked for, per repository.
func (u *upstream) infoRefsAsked() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	seen := map[string]bool{}
	for _, p := range u.asked {
		if strings.HasSuffix(p, "/info/refs") {
			seen[p] = true
		}
	}
	return len(seen)
}

// P2 (review 6): Forget races a first fetch. A clone's first fetch is held
// at the remote, the integration is forgotten, then the fetch ends: no
// mirror moves in, no staging is left, and the box is told why. On round 6
// the mirror moved in after Forget, under a removed integration.
func TestForgetDuringAFirstFetchLeavesNothing(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	b := newBox(t, u)
	gate := make(chan struct{})
	u.mu.Lock()
	u.gate = gate
	u.mu.Unlock()
	dir := t.TempDir()
	done := pushAsync(t, dir, "clone", "-q", b.url(), filepath.Join(dir, "c"))
	testwait.Until(t, "the first fetch reaches the remote", func() bool { return u.infoRefsAsked() == 1 })
	if err := b.m.Forget("it"); err != nil {
		t.Fatal(err)
	}
	u.mu.Lock()
	u.gate = nil
	u.mu.Unlock()
	close(gate)
	if got := testwait.Recv(t, "the clone ends", done); got.ok || !strings.Contains(got.out, whyGone) {
		t.Fatalf("the clone: %v %s", got.ok, got.out)
	}
	if _, err := os.Stat(filepath.Join(mirrorsDir(b.m), "it")); !os.IsNotExist(err) {
		t.Fatalf("a mirror moved in after Forget: %v", err)
	}
	if s := b.staged(t); len(s) != 0 {
		t.Fatalf("staging left %v", s)
	}
}

// P3 (review 6): the quota holds across repositories. 31 mirrors are kept
// of a limit of 32, and four first fetches of four more repositories run
// at once: one moves in, three are refused, and 32 are kept. On round 6
// each counted before it fetched, and all four moved in (store.go:229).
func TestFirstFetchesAtOnceKeepTheLimit(t *testing.T) {
	u := newUpstream(t)
	names := []string{"a", "b", "c", "d"}
	for _, n := range names {
		u.repoNamed(t, n)
	}
	b := newBox(t, u)
	for i := range MaxPerPrefix - 1 {
		kept := filepath.Join(mirrorsDir(b.m), "it", "o", fmt.Sprintf("kept%d.git", i))
		if err := errors.Join(os.MkdirAll(kept, 0o700), os.WriteFile(filepath.Join(kept, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	gate := make(chan struct{})
	u.mu.Lock()
	u.gate = gate
	u.mu.Unlock()
	dir := t.TempDir()
	var done []<-chan pushed
	for _, n := range names {
		done = append(done, pushAsync(t, dir, "clone", "-q", b.srv.URL+"/o/"+n+".git", filepath.Join(dir, n)))
	}
	testwait.Until(t, "four first fetches reach the remote", func() bool { return u.infoRefsAsked() == 4 })
	u.mu.Lock()
	u.gate = nil
	u.mu.Unlock()
	close(gate)
	made, full := 0, 0
	for _, ch := range done {
		got := testwait.Recv(t, "a clone ends", ch)
		switch {
		case got.ok:
			made++
		case strings.Contains(got.out, whyFull):
			full++
		default:
			t.Errorf("a clone: %s", got.out)
		}
	}
	kept, _ := os.ReadDir(filepath.Join(mirrorsDir(b.m), "it", "o"))
	if made != 1 || full != 3 || len(kept) != MaxPerPrefix {
		t.Fatalf("made %d, refused %d, kept %d", made, full, len(kept))
	}
}

// heapNow is the live heap, after the collector ran.
func heapNow() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// P2 (review 6): a push held for a person keeps its pack on disk and
// nothing of go-git's in memory. Eight pushes of 500 commits each are
// held at once; the live heap grows by less than 128 KiB for each
// (measured 2026-12-21: 29 KB each; 282 KB each with the staging store
// kept open while it waits). A ninth
// is refused, since an integration holds eight. On round 6 each held its
// staging store open, with its index and the commits the fast-forward
// check read cached (gitmirror.go:380), and nothing bounded how many.
func TestHeldPushesHoldNoStore(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	b := newBox(t, u)
	h := hold(b)
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", b.url(), clone)
	// Nine branches of 500 commits each, off main, by fast-import.
	var fi bytes.Buffer
	mark := 1
	for br := range MaxHeldPerPrefix + 1 {
		for i := range 500 {
			data := fmt.Sprintf("branch %d commit %d\n", br, i)
			fmt.Fprintf(&fi, "commit refs/heads/agent/h%d\nmark :%d\ncommitter t <t@t> %d +0000\ndata 2\nc\n", br, mark, 1700000000+i)
			if i == 0 {
				fmt.Fprintf(&fi, "from refs/remotes/origin/main^0\n")
			}
			fmt.Fprintf(&fi, "M 644 inline h%d.txt\ndata %d\n%s\n", br, len(data), data)
			mark++
		}
	}
	gitIn(t, clone, fi.Bytes(), "fast-import", "--quiet")
	tips := make([]string, MaxHeldPerPrefix+1)
	for br := range tips {
		tips[br] = strings.TrimSpace(run(t, clone, "rev-parse", "agent/h"+strconv.Itoa(br)))
	}
	before := heapNow()
	var done []<-chan pushed
	for br := range MaxHeldPerPrefix {
		done = append(done, pushAsync(t, clone, "push", "origin", "agent/h"+strconv.Itoa(br)))
		testwait.Until(t, "the push is held", h.arrived(br+1))
	}
	during := heapNow()
	grew := int64(during) - int64(before)
	t.Logf("live heap %d before, %d with %d held: %d each", before, during, MaxHeldPerPrefix, grew/MaxHeldPerPrefix)
	if grew > MaxHeldPerPrefix*(128<<10) {
		t.Errorf("%d held pushes grew the live heap by %d bytes", MaxHeldPerPrefix, grew)
	}
	out, ok := try(t, clone, "push", "origin", "agent/h"+strconv.Itoa(MaxHeldPerPrefix))
	if ok || !strings.Contains(out, whyHeld) {
		t.Fatalf("a push over the held limit: %v %s", ok, out)
	}
	for br := range MaxHeldPerPrefix {
		h.let(tips[br], nil)
	}
	for _, ch := range done {
		if got := testwait.Recv(t, "a held push ends", ch); !got.ok {
			t.Fatalf("a held push: %s", got.out)
		}
	}
	if s := b.staged(t); len(s) != 0 {
		t.Fatalf("staging left %v", s)
	}
}
