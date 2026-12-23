//go:build integration

package gitmirror

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Repositories whose names differ only in case are three at the remote, and
// three mirrors here: each with its own folder, objects, word, place among
// the limit and pushes. Without folder it fails on every disk: one that
// ignores case has one folder for the three, one that does not has folders
// named in upper case.
func TestNamesThatDifferInCaseAreTheirOwn(t *testing.T) {
	u := newUpstream(t)
	// The remote's own disk may ignore case, so there each has another name.
	at := map[string]string{"/o/r.git": "low", "/o/R.git": "repo", "/O/r.git": "owner", "/o/fourth.git": "fourth"}
	head := map[string]string{}
	for p, name := range at {
		work := u.repoNamed(t, name)
		head[p] = commit(t, work, "who.txt", name+"\n")
		run(t, work, "push", "-q", "up", "main")
	}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for p, name := range at {
			if rest, ok := strings.CutPrefix(r.URL.Path, p); ok {
				r.URL.Path = "/o/" + name + ".git" + rest
				u.srv.Config.Handler.ServeHTTP(w, r)
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(front.Close)
	u.srv.URL = front.URL
	b := newBoxWith(t, u, func(m *Mirrors) { m.limit = 3 })
	d := direct{m: b.m, u: u}
	names := func(parts ...string) []string {
		t.Helper()
		es, err := os.ReadDir(filepath.Join(append([]string{mirrorsDir(b.m)}, parts...)...))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range es {
			out = append(out, e.Name())
		}
		return out
	}
	onDisk := func(owner string, want ...string) {
		t.Helper()
		if got := names("it", owner); !slices.Equal(got, want) {
			t.Errorf("the folders in it/%s: %q, want %q", owner, got, want)
		}
	}

	dir := t.TempDir()
	clones := map[string]string{}
	for i, p := range []string{"/o/r.git", "/o/R.git", "/O/r.git"} {
		clones[p] = filepath.Join(dir, string(rune('a'+i)))
		run(t, dir, "clone", "-q", b.srv.URL+p, clones[p])
		if got := run(t, clones[p], "rev-parse", "HEAD"); got != head[p] {
			t.Errorf("a clone of %s is at %s, the remote's at %s", p, got, head[p])
		}
	}
	if got := names("it"); !slices.Equal(got, []string{"!o", "o"}) {
		t.Errorf("the owners' folders: %q", got)
	}
	onDisk("o", "!r.git", "r.git")
	onDisk("!o", "r.git")
	if !served(d.pack("r", head["/o/r.git"])) || !served(d.pack("R", head["/o/R.git"])) {
		t.Error("a repository's own commit is not served")
	}
	if served(d.pack("R", head["/o/r.git"])) || served(d.pack("r", head["/o/R.git"])) {
		t.Error("a repository was served as the other")
	}
	if w := d.refs("fourth"); w.Code != http.StatusInsufficientStorage {
		t.Errorf("a fourth mirror past the limit of 3: %d", w.Code)
	}

	// A new branch, then a fast-forward of it: read from R's own mirror
	// through the staging store.
	run(t, clones["/o/R.git"], "checkout", "-q", "-b", "agent/x")
	for _, f := range []string{"one.txt", "two.txt"} {
		commit(t, clones["/o/R.git"], f, f)
		if out, ok := try(t, clones["/o/R.git"], "push", "origin", "agent/x"); !ok {
			t.Fatalf("a push to R: %s", out)
		}
	}
	if left := b.staged(t); len(left) != 0 {
		t.Errorf("staging holds %q", left)
	}
	if out := run(t, clones["/o/r.git"], "ls-remote", "origin", "refs/heads/agent/x"); out != "" {
		t.Errorf("the push to R is in r: %s", out)
	}

	// The remote refuses r alone: r makes room, and R stays.
	u.answerWith(403)
	d.refs("r")
	u.answerWith(0)
	d.refs("R")
	if w := d.refs("fourth"); w.Code != 200 {
		t.Errorf("a new mirror with r closed: %d", w.Code)
	}
	onDisk("o", "!r.git", "fourth.git")
	p := b.m.prefixOf("it")
	p.mu.Lock()
	for key := range p.words {
		if owner, repo := filepath.Split(strings.TrimPrefix(key, "it/")); !slices.Contains(names("it", owner), repo) {
			t.Errorf("%s is tracked, and no folder has that name", key)
		}
	}
	p.mu.Unlock()

	if err := b.m.Forget("it"); err != nil {
		t.Fatal(err)
	}
	if got := names(); slices.Contains(got, "it") {
		t.Errorf("after Forget: %q", got)
	}
	if w := d.pack("R", head["/o/R.git"]); w.Code != http.StatusConflict {
		t.Errorf("a pack of R after Forget: %d", w.Code)
	}
}
