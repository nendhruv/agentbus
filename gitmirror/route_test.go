package gitmirror

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Only git's smart HTTP on a repository of two plain parts is served.
func TestRouteOf(t *testing.T) {
	for _, c := range []struct {
		method, path, query string
		want                Route
		ok                  bool
	}{
		{"GET", "o/r.git/info/refs", "service=git-upload-pack", Route{Repo: "o/r.git", Advertise: true}, true},
		{"GET", "o/r.git/info/refs", "service=git-receive-pack", Route{Repo: "o/r.git", Advertise: true, Push: true}, true},
		{"POST", "o/r.git/git-upload-pack", "", Route{Repo: "o/r.git"}, true},
		{"POST", "o/r.git/git-receive-pack", "", Route{Repo: "o/r.git", Push: true}, true},
		{"GET", "o/r.git/info/refs", "", Route{}, false},          // the dumb protocol
		{"GET", "o/r.git/objects/info/packs", "", Route{}, false}, // the dumb protocol
		{"GET", "o/r.git/git-upload-pack", "", Route{}, false},    // a POST
		{"POST", "o/r/git-upload-pack", "", Route{}, false},       // no .git
		{"POST", "../r.git/git-upload-pack", "", Route{}, false},  // out of the folder
		{"POST", "o/..git/git-upload-pack", "", Route{}, false},   // out of the folder
		{"POST", "o/a/r.git/git-upload-pack", "", Route{}, false}, // three parts
		{"POST", "o/.git/git-upload-pack", "", Route{}, false},    // no name
		{"GET", "o/r.git/info/refs", "service=git-upload-archive", Route{}, false},
	} {
		got, ok := RouteOf(c.method, c.path, c.query)
		if ok != c.ok || got != c.want {
			t.Errorf("%s %s?%s: %+v %v", c.method, c.path, c.query, got, ok)
		}
	}
	for _, k := range []string{"github/o/r.git", "a"} {
		if !keyOK(k) {
			t.Errorf("%s refused", k)
		}
	}
	for _, k := range []string{"", "/a", "a/../b", "a//b", "../a", "a/", "it/o/!r.git", "it/!o/r.git", "!it"} {
		if keyOK(k) {
			t.Errorf("%s taken", k)
		}
	}
}

// Each spelling of a name has a folder of its own on every disk: no two are
// alike once case is ignored, none is a name a key may have but its own, and
// each stays as many parts deep, in its integration's folder.
func TestFolderSaysTheCase(t *testing.T) {
	seen := map[string]string{}
	for _, k := range []string{"it/o/r.git", "it/o/R.git", "it/O/r.git", "it/O/R.git", "it/o/rR.git", "it/o/Rr.git", "it/o/RR.git", "it/o/rr.git", "it/o/r-R_.x.git"} {
		if !keyOK(k) {
			t.Fatalf("%s refused", k)
		}
		f := folder(k)
		if other, ok := seen[strings.ToLower(f)]; ok {
			t.Errorf("%s and %s share the folder %s", k, other, f)
		}
		seen[strings.ToLower(f)] = k
		if f != strings.ToLower(f) || (f != k && keyOK(f)) || !filepath.IsLocal(f) ||
			strings.Count(f, "/") != strings.Count(k, "/") || !strings.HasPrefix(f, "it/") || !strings.HasSuffix(f, ".git") {
			t.Errorf("%s has the folder %s", k, f)
		}
	}
	if got := folder("it/Own/Repo.git"); got != "it/!own/!repo.git" {
		t.Errorf("it/Own/Repo.git has the folder %s", got)
	}
}

// Forget takes the folder of the name as it is on the disk.
func TestForgetTakesTheFolder(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"!it/o/r.git", "it/o/r.git"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	m, err := New(root, still, never)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Forget("It"); err != nil {
		t.Fatal(err)
	}
	es, err := os.ReadDir(dir)
	if err != nil || len(es) != 1 || es[0].Name() != "it" {
		t.Fatalf("after Forget(It): %v %v, want it alone", es, err)
	}
}

// New removes what a stop cut short: a staging store, which may hold a
// push's objects that never landed, and forgotten mirrors; a mirror stays.
func TestNewClearsWhatAStopLeft(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{".staging/abc/objects", ".forgotten-1/o/r.git", "it/o/r.git"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := New(root, still, never); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{".staging": false, ".forgotten-1": false, "it/o/r.git": true} {
		if _, err := os.Stat(filepath.Join(dir, p)); (err == nil) != want {
			t.Errorf("%s: there %v, want %v", p, err == nil, want)
		}
	}
}

// still is a clock that never moves, for the tests that need no time.
func still() time.Time { return time.Unix(1_800_000_000, 0) }
