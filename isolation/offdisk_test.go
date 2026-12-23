package isolation

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// gitIgnores is git's own word on whether the files rels, made in the
// person's folder dir for the question and removed after it with every
// folder made for them, are ignored there: git check-ignore, run in dir.
func gitIgnores(t *testing.T, dir string, rels ...string) map[string]bool {
	t.Helper()
	var made []string
	for _, rel := range rels {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		for d := filepath.Dir(p); d != dir; d = filepath.Dir(d) {
			if _, err := os.Lstat(d); err != nil {
				made = append(made, d)
			} else {
				break
			}
		}
		if _, err := os.Lstat(p); err == nil {
			t.Fatalf("%s is there already", rel)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("q"), 0o644); err != nil {
			t.Fatal(err)
		}
		made = append(made, p)
	}
	got := map[string]bool{}
	for _, rel := range rels {
		err := gitCmd("-C", dir, "check-ignore", "-q", rel).Run()
		var ee *exec.ExitError
		switch {
		case err == nil:
			got[rel] = true
		case errors.As(err, &ee) && ee.ExitCode() == 1:
		default:
			t.Fatalf("git check-ignore %s: %v", rel, err)
		}
	}
	// Files first, then the folders made for them, deepest first.
	for i := len(made) - 1; i >= 0; i-- {
		if !strings.HasPrefix(made[i], dir+string(filepath.Separator)) {
			t.Fatalf("not under the folder: %s", made[i])
		}
	}
	for _, p := range made {
		if fi, err := os.Lstat(p); err == nil && !fi.IsDir() {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := len(made) - 1; i >= 0; i-- {
		if fi, err := os.Lstat(made[i]); err == nil && fi.IsDir() {
			if err := os.RemoveAll(made[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	return got
}

// wantIgnored fails the test unless git leaves out exactly the files of
// want marked true.
func wantIgnored(t *testing.T, dir string, want map[string]bool) {
	t.Helper()
	var rels []string
	for r := range want {
		rels = append(rels, r)
	}
	got := gitIgnores(t, dir, rels...)
	for r, w := range want {
		if got[r] != w {
			t.Fatalf("git ignores %s: %v, the test assumes %v", r, got[r], w)
		}
	}
}

// sparsePatterns makes mono's checkout sparse without cone mode on
// patterns, by core.sparseCheckout and read-tree, which every git reads
// alike.
func sparsePatterns(t *testing.T, mono string, patterns ...string) {
	t.Helper()
	gitDo(t, mono, "config", "core.sparseCheckout", "true")
	if err := os.WriteFile(filepath.Join(mono, ".git", "info", "sparse-checkout"), []byte(strings.Join(patterns, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitDo(t, mono, "read-tree", "-mu", "HEAD")
}

// offDiskAt asserts the file rel of mono is not on disk.
func offDiskAt(t *testing.T, mono, rel string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(mono, filepath.FromSlash(rel))); err == nil {
		t.Fatalf("%s is on disk", rel)
	}
}

// dropObject removes the loose object rev names from mono's store, as a
// partial clone lacks a blob it never fetched.
func dropObject(t *testing.T, mono, rev string) {
	t.Helper()
	out, err := gitCmd("-C", mono, "rev-parse", rev).Output()
	if err != nil {
		t.Fatal(err)
	}
	oid := strings.TrimSpace(string(out))
	if err := os.Remove(filepath.Join(mono, ".git", "objects", oid[:2], oid[2:])); err != nil {
		t.Fatal(err)
	}
}

// openErr is the error of opening a Copy session on folder, the session
// closed when one opened.
func openErr(t *testing.T, folder string) error {
	t.Helper()
	b, _ := Get(Copy)
	ref, _ := lenderFor(t, folder)
	s, err := b.Open(Request{ID: "job_1", Workdir: filepath.Join(t.TempDir(), "worktrees"), Folder: folder, Ref: ref})
	if err == nil {
		b.Close(s)
	}
	return err
}

// ownRepo is a repo whose folder services/api has a .gitignore of its own
// (*.own) and one in gen/ (*.sub), both off the disk by the patterns
// /services/api/src/; services/web holds *.web in its own.
func ownRepo(t *testing.T) (mono, folder string) {
	t.Helper()
	mono = t.TempDir()
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{
		"services/api/.gitignore":     "*.own\n",
		"services/api/gen/.gitignore": "*.sub\n",
		"services/api/gen/g.py":       "g\n",
		"services/api/src/a.py":       "a\n",
		"services/web/.gitignore":     "*.web\n",
		"services/web/w.py":           "w\n",
	})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	sparsePatterns(t, mono, "/services/api/src/")
	offDiskAt(t, mono, "services/api/.gitignore")
	offDiskAt(t, mono, "services/api/gen")
	return mono, filepath.Join(mono, "services", "api")
}

// The folder's own .gitignore and one below it, both off the disk: git
// reads them from the index, so the turn's src/b.own and gen/c.sub are left
// out, and so does the copy. A .gitignore the turn writes in gen/ wins over
// the index's, as in git. Before, the copy read only the tree's, and took
// both as the work.
func TestOffDiskOwnAndBelow(t *testing.T) {
	_, folder := ownRepo(t)
	wantIgnored(t, folder, map[string]bool{"src/b.own": true, "gen/c.sub": true, "src/x.py": false})
	b, s := open(t, Copy, folder)
	got := changedBy(t, b, s, "t1", map[string]string{"src/b.own": "o", "gen/c.sub": "c", "src/x.py": "x"})
	if want := []string{"src/x.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	// The turn's own gen/.gitignore, which leaves nothing out: git reads it,
	// not the index's.
	fixture(t, folder, map[string]string{"gen/.gitignore": "\n"})
	wantIgnored(t, folder, map[string]bool{"gen/c.sub": false, "gen/d.sub": false})
	if err := os.RemoveAll(filepath.Join(folder, "gen")); err != nil {
		t.Fatal(err)
	}
	got = changedBy(t, b, s, "t2", map[string]string{"gen/.gitignore": "\n", "gen/d.sub": "d"})
	// From Base: the turn's .gitignore leaves gen/c.sub in now too.
	if want := []string{"gen/.gitignore", "gen/c.sub", "gen/d.sub", "src/x.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// A session on services, a sparse index's cone on services/api: a turn
// writes under services/web, which the index holds as one folder entry
// with its .gitignore (*.web) in it. git reads that from the repo's
// objects, and so does the copy.
func TestOffDiskConeBelowFolder(t *testing.T) {
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{
		"services/api/a.py":       "a\n",
		"services/web/.gitignore": "*.web\n",
		"services/web/w.py":       "w\n",
	})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	sparseCone(t, mono, "services/api")
	offDiskAt(t, mono, "services/web")
	folder := filepath.Join(mono, "services")
	wantIgnored(t, folder, map[string]bool{"web/c.web": true, "web/n.py": false})
	if !readsSparseIndex(t) {
		openRefused(t, folder)
		return
	}
	b, s := open(t, Copy, folder)
	got := changedBy(t, b, s, "t1", map[string]string{"web/c.web": "c", "web/n.py": "n"})
	if want := []string{"web/n.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// topRepo is monoRepo checked out sparse on /services/api/ without cone
// mode, so the top .gitignore (__pycache__/, *.pyc) is off the disk.
func topRepo(t *testing.T) string {
	t.Helper()
	mono, _ := monoRepo(t)
	sparsePatterns(t, mono, "/services/api/")
	offDiskAt(t, mono, ".gitignore")
	return mono
}

// A session on the repository's top, whose .gitignore a sparse checkout
// leaves off the disk: git reads it from the index, so the turn's .pyc is
// left out, and so does the copy.
func TestOffDiskTop(t *testing.T) {
	mono := topRepo(t)
	wantIgnored(t, mono, map[string]bool{"services/api/app/n.pyc": true, "services/api/n.py": false})
	b, s := open(t, Copy, mono)
	got := changedBy(t, b, s, "t1", map[string]string{"services/api/app/n.pyc": "p", "services/api/n.py": "n"})
	if want := []string{"services/api/n.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// An update of a session on the repository's top, whose .gitignore is off
// the disk: the person's new .pyc stays out of theirs, so out of the copy,
// and the person's new file comes in.
func TestOffDiskTopUpdate(t *testing.T) {
	mono := topRepo(t)
	b, s := open(t, Copy, mono)
	fixture(t, mono, map[string]string{"services/api/app/p.pyc": "p", "services/api/p.py": "p"})
	if got := gitIgnores(t, mono, "services/api/app/q.pyc"); !got["services/api/app/q.pyc"] {
		t.Fatal("git here does not leave the .pyc out")
	}
	res, err := b.UpdateFrom(s, "", at(mono), false)
	if err != nil || !res.Clean {
		t.Fatalf("update: %+v %v", res, err)
	}
	if got := read(t, filepath.Join(s.Dir, "services", "api", "p.py")); got != "p" {
		t.Fatalf("the update brought p.py %q", got)
	}
	if _, err := os.Lstat(filepath.Join(s.Dir, "services", "api", "app", "p.pyc")); err == nil {
		t.Fatal("the update brought the person's .pyc")
	}
}

// An update of a folder inside a repo whose own .gitignore is off the disk:
// the person's new .own stays out of theirs, so out of the copy.
func TestOffDiskOwnUpdate(t *testing.T) {
	_, folder := ownRepo(t)
	b, s := open(t, Copy, folder)
	fixture(t, folder, map[string]string{"src/p.own": "p", "src/p.py": "p"})
	wantIgnored(t, folder, map[string]bool{"src/q.own": true})
	res, err := b.UpdateFrom(s, "", at(folder), false)
	if err != nil || !res.Clean {
		t.Fatalf("update: %+v %v", res, err)
	}
	if got := read(t, filepath.Join(s.Dir, "src", "p.py")); got != "p" {
		t.Fatalf("the update brought p.py %q", got)
	}
	if _, err := os.Lstat(filepath.Join(s.Dir, "src", "p.own")); err == nil {
		t.Fatal("the update brought the person's .own")
	}
}

// A blob the repo's objects lack, as in a partial clone. Where git needs
// it (its folder on disk, nothing at its path) the copy is refused with
// errIgnoreMissing. Where the disk has the .gitignore nothing is read. Where
// its folder is not on disk nothing is kept, and a turn that makes the
// folder has its files counted, never its checkpoint refused (the limit,
// offdisk.go). An open session that meets a needed missing blob at an
// update keeps its copy as it was.
func TestOffDiskMissingBlob(t *testing.T) {
	t.Run("needed", func(t *testing.T) {
		mono, folder := ownRepo(t)
		dropObject(t, mono, "HEAD:services/api/.gitignore")
		if err := openErr(t, folder); !errors.Is(err, errIgnoreMissing) {
			t.Fatalf("open: %v, want errIgnoreMissing", err)
		}
	})
	t.Run("on disk", func(t *testing.T) {
		mono, folder := ownRepo(t)
		fixture(t, folder, map[string]string{".gitignore": "*.own\n"})
		dropObject(t, mono, "HEAD:services/api/.gitignore")
		if err := openErr(t, folder); err != nil {
			t.Fatalf("open: %v", err)
		}
	})
	t.Run("folder not on disk", func(t *testing.T) {
		mono, folder := ownRepo(t)
		dropObject(t, mono, "HEAD:services/api/gen/.gitignore")
		b, s := open(t, Copy, folder)
		fixture(t, s.Dir, map[string]string{"src/x.py": "x"})
		if _, err := b.Checkpoint(s, "t1"); err != nil {
			t.Fatal(err)
		}
		if got, want := changedBy(t, b, s, "t2", map[string]string{"gen/c.sub": "c"}), []string{"gen/c.sub", "src/x.py"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("changeset: %v, want %v", got, want)
		}
	})
	t.Run("update", func(t *testing.T) {
		mono, folder := ownRepo(t)
		b, s := open(t, Copy, folder)
		dropObject(t, mono, "HEAD:services/api/gen/.gitignore")
		fixture(t, folder, map[string]string{"gen/n.py": "n"})
		if _, err := b.UpdateFrom(s, "", at(folder), false); !errors.Is(err, errIgnoreMissing) {
			t.Fatalf("update: %v, want errIgnoreMissing", err)
		}
		if _, err := os.Lstat(filepath.Join(s.Dir, "gen", "n.py")); err == nil {
			t.Fatal("the refused update brought gen/n.py")
		}
		if got := changedBy(t, b, s, "t1", map[string]string{"src/x.py": "x"}); !reflect.DeepEqual(got, []string{"src/x.py"}) {
			t.Fatalf("changeset after the refused update: %v", got)
		}
	})
}

// A partial clone (--filter=blob:none) whose services/web/.gitignore was
// never fetched, services/web made on disk by the person: the copy of
// services/web is refused, and git status there fetches the blob, as the
// refusal says; the copy then opens and leaves out what it names.
func TestOffDiskPartialClone(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	gitDo(t, src, "init", "-q")
	fixture(t, src, map[string]string{
		"services/api/a.py":       "a\n",
		"services/web/.gitignore": "*.web\n",
		"services/web/w.py":       "w\n",
	})
	gitDo(t, src, "add", "-A")
	gitDo(t, src, "commit", "-q", "-m", "init")
	gitDo(t, src, "config", "uploadpack.allowFilter", "true")
	gitDo(t, src, "config", "uploadpack.allowAnySHA1InWant", "true")
	mono := filepath.Join(t.TempDir(), "mono")
	gitDo(t, filepath.Dir(mono), "clone", "-q", "--no-checkout", "--filter=blob:none", "file://"+src, mono)
	sparsePatterns(t, mono, "/services/api/")
	folder := filepath.Join(mono, "services", "web")
	fixture(t, folder, map[string]string{"n.py": "n\n"})
	if err := openErr(t, folder); !errors.Is(err, errIgnoreMissing) {
		t.Fatalf("open: %v, want errIgnoreMissing", err)
	}
	status := gitCmd("-C", folder, "-c", "protocol.file.allow=always", "status", "--porcelain")
	if out, err := status.CombinedOutput(); err != nil {
		t.Fatalf("git status: %v %s", err, out)
	}
	wantIgnored(t, folder, map[string]bool{"c.web": true})
	b, s := open(t, Copy, folder)
	if got := changedBy(t, b, s, "t1", map[string]string{"c.web": "c", "m.py": "m"}); !reflect.DeepEqual(got, []string{"m.py"}) {
		t.Fatalf("changeset: %v, want [m.py]", got)
	}
}

// The folders above the folder spelled in another case on the disk than in
// the index, where the repo takes case as one name (core.ignorecase): git
// looks a .gitignore up in its index byte for byte, so services/.gitignore
// off the disk does not reach Services/api, and the copy does not read it
// either; the tracked files are still found by folding.
func TestOffDiskCaseExact(t *testing.T) {
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{
		"services/.gitignore":  "*.gen\n",
		"services/api/m.py":    "1\n",
		"services/api/b/t.gen": "t\n",
	})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "add", "-f", "services/api/b/t.gen")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	sparsePatterns(t, mono, "/services/api/")
	offDiskAt(t, mono, "services/.gitignore")
	gitDo(t, mono, "config", "core.ignorecase", "true")
	if err := os.Rename(filepath.Join(mono, "services"), filepath.Join(mono, "Services")); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(mono, "Services", "api")
	if _, err := os.Stat(filepath.Join(mono, "services")); err == nil {
		t.Skip("this disk does not tell case apart")
	}
	wantIgnored(t, folder, map[string]bool{"x.gen": false})
	b, s := open(t, Copy, folder)
	got := changedBy(t, b, s, "t1", map[string]string{"x.gen": "x", "b/t.gen": "t2\n"})
	if want := []string{"b/t.gen", "x.gen"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// git older than 2.35, forced: a repo whose index is sparse is refused
// (errIndex), and a sparse checkout without a sparse index still reads its
// .gitignore off the disk. CI's git is newer, so only this test runs that
// branch there.
func TestOffDiskOldGit(t *testing.T) {
	testOldGit.Store(true)
	t.Cleanup(func() { testOldGit.Store(false) })
	t.Run("sparse index", func(t *testing.T) {
		mono, folder := monoRepo(t)
		sparseCone(t, mono, "services/api")
		openRefused(t, folder)
	})
	t.Run("off disk", func(t *testing.T) {
		_, folder := ownRepo(t)
		wantIgnored(t, folder, map[string]bool{"src/b.own": true, "gen/c.sub": true})
		b, s := open(t, Copy, folder)
		got := changedBy(t, b, s, "t1", map[string]string{"src/b.own": "o", "gen/c.sub": "c", "src/x.py": "x"})
		if want := []string{"src/x.py"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("changeset: %v, want %v", got, want)
		}
	})
	// A repo's top with a sparse index opened before and still does, with
	// nothing kept: web/c.web, which a newer git leaves out by the
	// .gitignore inside the sparse folder entry (TestOffDiskConeTop),
	// counts, as it did.
	t.Run("top", func(t *testing.T) {
		mono := coneTop(t)
		b, s := open(t, Copy, mono)
		got := changedBy(t, b, s, "t1", map[string]string{"web/c.web": "c", "web/n.py": "n"})
		if want := []string{"web/c.web", "web/n.py"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("changeset: %v, want %v", got, want)
		}
	})
}

// coneTop is a repo checked out in cone mode on api, with a sparse index:
// web/ is one folder entry, its .gitignore (*.web) in it.
func coneTop(t *testing.T) string {
	t.Helper()
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{"api/a.py": "a\n", "web/.gitignore": "*.web\n", "web/w.py": "w\n"})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	sparseCone(t, mono, "api")
	offDiskAt(t, mono, "web")
	return mono
}

// A session on a repo's top in cone mode with a sparse index: a turn
// writes under web/, which the index holds as one folder entry with its
// .gitignore in it. git reads that from the repo's objects, and so does
// the copy.
func TestOffDiskConeTop(t *testing.T) {
	mono := coneTop(t)
	wantIgnored(t, mono, map[string]bool{"web/c.web": true, "web/n.py": false})
	if !readsSparseIndex(t) {
		t.Skip("an older git keeps nothing at a top with a sparse index (TestOffDiskOldGit)")
	}
	b, s := open(t, Copy, mono)
	got := changedBy(t, b, s, "t1", map[string]string{"web/c.web": "c", "web/n.py": "n"})
	if want := []string{"web/n.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// partialClone clones a repo of api/a.py, pk1/.gitignore (*.web) and
// pk1/sub/w.py by filter, its objects fetched from a repo of the test's
// own. Blobless, it is checked out sparse on api by patterns without cone
// mode. Treeless (tree:0), it fetches no tree, and its index is the
// source's own sparse index in cone mode on api, api/a.py written by hand:
// every checkout git does reads the trees outside the cone too (git 2.34.1
// and 2.39.5, 2026-12-23), so only so does a tree outside the cone stay
// missing.
func partialClone(t *testing.T, filter string) (mono, src string) {
	t.Helper()
	src = filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	gitDo(t, src, "init", "-q")
	fixture(t, src, map[string]string{"api/a.py": "a\n", "pk1/.gitignore": "*.web\n", "pk1/sub/w.py": "w\n"})
	gitDo(t, src, "add", "-A")
	gitDo(t, src, "commit", "-q", "-m", "init")
	gitDo(t, src, "config", "uploadpack.allowFilter", "true")
	gitDo(t, src, "config", "uploadpack.allowAnySHA1InWant", "true")
	mono = filepath.Join(t.TempDir(), "mono")
	gitDo(t, filepath.Dir(mono), "clone", "-q", "--no-checkout", "--filter="+filter, "file://"+src, mono)
	if filter != "tree:0" {
		sparsePatterns(t, mono, "/api/")
		offDiskAt(t, mono, "pk1")
		return mono, src
	}
	sparseCone(t, src, "api")
	for _, k := range []string{"core.sparseCheckout", "core.sparseCheckoutCone", "index.sparse"} {
		gitDo(t, mono, "config", k, "true")
	}
	for _, f := range []string{"index", "info/sparse-checkout"} {
		b, err := os.ReadFile(filepath.Join(src, ".git", filepath.FromSlash(f)))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mono, ".git", filepath.FromSlash(f)), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fixture(t, mono, map[string]string{"api/a.py": "a\n"})
	return mono, src
}

// A blobless sparse clone, a session on its top, and a turn that writes
// pk1/n.md and pk1/x.web outside the checkout, whose pk1/.gitignore was
// never fetched: nothing is kept for pk1, the checkpoint is not refused,
// and both files count as changes (the limit, offdisk.go; Fable's P1).
func TestOffDiskBloblessTop(t *testing.T) {
	mono, _ := partialClone(t, "blob:none")
	b, s := open(t, Copy, mono)
	got := changedBy(t, b, s, "t1", map[string]string{"pk1/n.md": "n", "pk1/x.web": "x"})
	if want := []string{"pk1/n.md", "pk1/x.web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// A treeless clone (--filter=tree:0) in cone mode with a sparse index: the
// tree of pk1, outside the cone, was never fetched. A session on the top
// opens and keeps nothing under pk1. Once the person makes pk1 on disk,
// git needs that tree, and the copy is refused; git status in pk1 fetches
// it, as the refusal says, and the copy then opens and leaves out what
// pk1/.gitignore names. An older git keeps nothing at a top with a sparse
// index, and refuses nothing.
func TestOffDiskMissingTreeTop(t *testing.T) {
	mono, src := partialClone(t, "tree:0")
	if !missingObject(t, mono, src, "HEAD:pk1") {
		t.Fatal("the clone holds pk1's tree")
	}
	b, s := open(t, Copy, mono)
	got := changedBy(t, b, s, "t1", map[string]string{"pk1/n.md": "n", "pk1/x.web": "x"})
	if want := []string{"pk1/n.md", "pk1/x.web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	pk1 := filepath.Join(mono, "pk1")
	fixture(t, pk1, map[string]string{"m.py": "m\n"})
	if !readsSparseIndex(t) {
		if err := openErr(t, mono); err != nil {
			t.Fatalf("open: %v", err)
		}
		return
	}
	if err := openErr(t, mono); !errors.Is(err, errIgnoreMissing) {
		t.Fatalf("open: %v, want errIgnoreMissing", err)
	}
	status := gitCmd("-C", pk1, "-c", "protocol.file.allow=always", "status", "--porcelain")
	if out, err := status.CombinedOutput(); err != nil {
		t.Fatalf("git status: %v %s", err, out)
	}
	wantIgnored(t, mono, map[string]bool{"pk1/c.web": true})
	b2, s2 := open(t, Copy, mono)
	if got := changedBy(t, b2, s2, "t1", map[string]string{"pk1/c.web": "c", "pk1/k.py": "k"}); !reflect.DeepEqual(got, []string{"pk1/k.py"}) {
		t.Fatalf("changeset: %v, want [pk1/k.py]", got)
	}
}

// missingObject says whether mono's objects lack the object rev names in
// src, asked of a scratch repo that borrows mono's objects and names no
// promisor remote, so nothing is fetched.
func missingObject(t *testing.T, mono, src, rev string) bool {
	t.Helper()
	out, err := gitCmd("-C", src, "rev-parse", rev).Output()
	if err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(t.TempDir(), "scratch.git")
	gitDo(t, filepath.Dir(scratch), "init", "-q", "--bare", scratch)
	if err := os.WriteFile(filepath.Join(scratch, "objects", "info", "alternates"), []byte(filepath.Join(mono, ".git", "objects")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := gitCmd("--git-dir="+scratch, "cat-file", "--batch-check")
	cmd.Stdin = strings.NewReader(string(out))
	b, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.HasSuffix(strings.TrimSpace(string(b)), " missing")
}

// A kept file is found by its folder's exact key, never through the disk:
// on a disk that takes case as one name, a file kept for Gen/ would
// otherwise be found for gen/ (Fable's P3 4). Kept files live in one file
// by key, and the lookup needs the exact key.
func TestOffDiskKeptExactKey(t *testing.T) {
	dst := t.TempDir()
	if err := keepOffDisk(dst, offDiskRead{own: map[string][]byte{"Gen": []byte("*.sub\n")}}, false); err != nil {
		t.Fatal(err)
	}
	o, err := readOffDisk(dst)
	if err != nil || o == nil {
		t.Fatalf("read: %v %v", o, err)
	}
	if _, ok := o.kept("Gen"); !ok {
		t.Fatal("Gen's file is not found")
	}
	if _, ok := o.kept("gen"); ok {
		t.Fatal("gen took Gen's file")
	}
	at := t.TempDir()
	if err := o.or(func(string, string) (bool, error) { return false, nil })("gen", at); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(at, ".gitignore")); err == nil {
		t.Fatal("gen got Gen's rules")
	}
}

// The same through a session: the index holds Gen/.gitignore (*.sub) off
// the disk; a turn makes gen/c.sub. git looks gen/.gitignore up byte for
// byte and finds none, so c.sub is the work, in the copy too, on any disk.
func TestOffDiskKeptCase(t *testing.T) {
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{"api/src/a.py": "a\n", "api/Gen/.gitignore": "*.sub\n", "api/Gen/g.py": "g\n"})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	sparsePatterns(t, mono, "/api/src/")
	offDiskAt(t, mono, "api/Gen")
	folder := filepath.Join(mono, "api")
	wantIgnored(t, folder, map[string]bool{"gen/c.sub": false})
	b, s := open(t, Copy, folder)
	if got := changedBy(t, b, s, "t1", map[string]string{"gen/c.sub": "c"}); !reflect.DeepEqual(got, []string{"gen/c.sub"}) {
		t.Fatalf("changeset: %v, want [gen/c.sub]", got)
	}
}

// Anything at a .gitignore's path, a link or a folder, reads no rules from
// the index: git 2.37.1 and 2.39.5 say so (git 2.34.1 still read them under
// a link; the newer is followed, so git's word on a link is asked only
// from 2.37). On the person's disk at Open, and made by a turn in the copy.
func TestOffDiskSomethingAtThePath(t *testing.T) {
	newer := privateGitAtLeast(t.Context(), 2, 37)
	for _, kind := range []string{"link", "folder"} {
		t.Run(kind, func(t *testing.T) {
			make := func(p string) {
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				var err error
				if kind == "link" {
					err = os.Symlink("nowhere", p)
				} else {
					err = os.Mkdir(p, 0o755)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			_, folder := ownRepo(t)
			make(filepath.Join(folder, ".gitignore"))
			if kind == "folder" || newer {
				wantIgnored(t, folder, map[string]bool{"src/b.own": false})
			}
			b, s := open(t, Copy, folder)
			make(filepath.Join(s.Dir, "gen", ".gitignore"))
			if kind == "folder" || newer {
				make(filepath.Join(folder, "gen", ".gitignore"))
				wantIgnored(t, folder, map[string]bool{"gen/c.sub": false})
				if err := os.RemoveAll(filepath.Join(folder, "gen")); err != nil {
					t.Fatal(err)
				}
			}
			got := changedBy(t, b, s, "t1", map[string]string{"src/b.own": "o", "gen/c.sub": "c"})
			want := []string{"gen/c.sub", "src/b.own"}
			if kind == "link" {
				want = []string{"gen/.gitignore", "gen/c.sub", "src/b.own"}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("changeset: %v, want %v", got, want)
			}
		})
	}
}

// manyFolders is a repo of n folders d0..dn-1, each with a file and a
// .gitignore, checked out in cone mode on d0 with a sparse index.
func manyFolders(t testing.TB, n int) string {
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	files := map[string]string{}
	for i := range n {
		d := "d" + strconv.Itoa(i)
		files[d+"/f.txt"] = d + "\n"
		files[d+"/.gitignore"] = "*.gen" + strconv.Itoa(i) + "\n"
	}
	fixture(t, mono, files)
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	sparseCone(t, mono, "d0")
	return mono
}

// Neither Open nor an update of a session on a repo's top writes anything
// under the person's .git: every file keeps its content and its time, with
// a sparse index and with a whole one under the sparse settings (from git
// 2.36, a read under them that made the index sparse freshened the
// person's objects).
func TestOffDiskKeepsThePersonsTimes(t *testing.T) {
	for _, sparse := range []bool{true, false} {
		t.Run(map[bool]string{true: "sparse index", false: "whole index"}[sparse], func(t *testing.T) {
			mono := manyFolders(t, 40)
			if !sparse {
				gitDo(t, mono, "config", "index.sparse", "false")
				gitDo(t, mono, "sparse-checkout", "reapply")
			}
			before := stateUnder(t, filepath.Join(mono, ".git"))
			b, s := open(t, Copy, mono)
			fixture(t, mono, map[string]string{"d0/p.txt": "p"})
			if res, err := b.UpdateFrom(s, "", at(mono), false); err != nil || !res.Clean {
				t.Fatalf("update: %+v %v", res, err)
			}
			sameTree(t, "the person's .git", filepath.Join(mono, ".git"), before)
		})
	}
}

// What Open reads at a repo's top of 3,000 folders outside the cone, each
// with a .gitignore: its time is the one reported (offdisk.go's reader).
func BenchmarkTopOffDisk3000(b *testing.B) {
	mono := manyFolders(b, 3000)
	for i := 0; b.Loop(); i++ {
		if err := saveTopOffDisk(mono, filepath.Join(b.TempDir(), "up"+strconv.Itoa(i))); err != nil {
			b.Fatal(err)
		}
	}
}

// sparseIndexFile finds the sdir extension past the entries of an index of
// each version git writes (3 holds skip-worktree's extended flags, 4
// compresses names), and none in a whole index, as git's own file says.
func TestSparseIndexFileVersions(t *testing.T) {
	for _, sparse := range []bool{false, true} {
		mono, _ := monoRepo(t)
		fixture(t, mono, map[string]string{"libs/x/sdir": "s\n", "libs/y.txt": "y\n"})
		gitDo(t, mono, "add", "-A")
		gitDo(t, mono, "commit", "-q", "-m", "libs")
		if sparse {
			sparseCone(t, mono, "services/api")
		}
		for _, v := range []string{"2", "3", "4"} {
			gitDo(t, mono, "update-index", "--index-version", v)
			index := filepath.Join(mono, ".git", "index")
			b, err := os.ReadFile(index)
			if err != nil {
				t.Fatal(err)
			}
			has := strings.Contains(string(b), "sdir\x00\x00\x00\x00")
			if sparse && !has {
				t.Fatalf("version %s: git wrote no sparse index", v)
			}
			got, err := sparseIndexFile(index, 20)
			if err != nil || got != sparse {
				t.Fatalf("version %s, sparse %v: %v %v", v, sparse, got, err)
			}
		}
	}
}

// offdisk.json is read once per gitWork and top, not once for each level
// of folders a checkpoint asks git about (Fable's finding 2): a turn that
// writes eight levels deep under a top that keeps rules off its disk.
func TestOffDiskReadOnce(t *testing.T) {
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{"api/a.py": "a\n", "web/.gitignore": "*.web\n", "web/w.py": "w\n"})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	sparsePatterns(t, mono, "/api/")
	offDiskAt(t, mono, "web")
	b, s := open(t, Copy, mono)
	deep := "web/l1/l2/l3/l4/l5/l6/l7/l8"
	before := testOffDiskReads.Load()
	got := changedBy(t, b, s, "t1", map[string]string{deep + "/c.web": "c", deep + "/n.py": "n"})
	reads := testOffDiskReads.Load() - before
	t.Logf("offdisk.json read %d times in one checkpoint", reads)
	if want := []string{deep + "/n.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	if reads != 1 {
		t.Fatalf("offdisk.json read %d times in one checkpoint, want 1", reads)
	}
}

// A treeless clone (--filter=tree:0) in cone mode on a, with a sparse
// index, and a session on b/c/d, which the person made on disk: the index
// holds b/ as one folder entry, and the clone has the trees on the
// folder's path (b, b/c, b/c/d) but not b/x's, which nothing of the folder
// needs. The copy opens, and still follows b/c/d whole: its tracked file is
// no change, a new one is (Fable's finding 4). An older git cannot read
// the sparse index and refuses, as for every folder inside one.
func TestFolderSiblingTreeMissing(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	gitDo(t, src, "init", "-q")
	fixture(t, src, map[string]string{"a/a.py": "a\n", "b/c/d/f.py": "f\n", "b/c/.gitignore": "*.gen\n", "b/x/y.py": "y\n"})
	gitDo(t, src, "add", "-A")
	gitDo(t, src, "commit", "-q", "-m", "init")
	gitDo(t, src, "config", "uploadpack.allowFilter", "true")
	gitDo(t, src, "config", "uploadpack.allowAnySHA1InWant", "true")
	sparseCone(t, src, "a")
	mono := filepath.Join(t.TempDir(), "mono")
	gitDo(t, filepath.Dir(mono), "clone", "-q", "--no-checkout", "--filter=tree:0", "file://"+src, mono)
	for _, k := range []string{"core.sparseCheckout", "core.sparseCheckoutCone", "index.sparse"} {
		gitDo(t, mono, "config", k, "true")
	}
	for _, f := range []string{"index", "info/sparse-checkout"} {
		b, err := os.ReadFile(filepath.Join(src, ".git", filepath.FromSlash(f)))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mono, ".git", filepath.FromSlash(f)), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The trees on the folder's path, and the blob of b/c/.gitignore, as a
	// git status in b/c/d would have fetched them; b/x's tree stays out.
	for _, rev := range []string{"HEAD:b", "HEAD:b/c", "HEAD:b/c/d", "HEAD:b/c/.gitignore"} {
		typ, err := gitCmd("-C", src, "cat-file", "-t", rev).Output()
		if err != nil {
			t.Fatal(err)
		}
		body, err := gitCmd("-C", src, "cat-file", strings.TrimSpace(string(typ)), rev).Output()
		if err != nil {
			t.Fatal(err)
		}
		w := gitCmd("-C", mono, "hash-object", "-w", "-t", strings.TrimSpace(string(typ)), "--stdin")
		w.Stdin = bytes.NewReader(body)
		if out, err := w.CombinedOutput(); err != nil {
			t.Fatalf("hash-object: %v %s", err, out)
		}
	}
	fixture(t, mono, map[string]string{"a/a.py": "a\n", "b/c/d/f.py": "f\n"})
	if !missingObject(t, mono, src, "HEAD:b/x") || missingObject(t, mono, src, "HEAD:b/c/d") {
		t.Fatal("the clone does not lack b/x's tree alone")
	}
	folder := filepath.Join(mono, "b", "c", "d")
	if !readsSparseIndex(t) {
		openRefused(t, folder)
		return
	}
	b, s := open(t, Copy, folder)
	// git's own word, asked only now: git in the clone fetches what it
	// lacks, b/x's tree too.
	wantIgnored(t, folder, map[string]bool{"k.gen": true})
	got := changedBy(t, b, s, "t1", map[string]string{"n.py": "n", "k.gen": "k"})
	if want := []string{"n.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// Asking git's version makes no folder where the process runs: an empty
// Space's private-repo arguments made .isolation/no-work there.
func TestGitVersionMakesNoFolder(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	gitVersions.Clear()
	privateGitAtLeast(t.Context(), 2, 35)
	(&Space{}).privateGitAtLeast(t.Context(), 2, 35)
	if des, err := os.ReadDir(dir); err != nil || len(des) != 0 {
		t.Fatalf("the process's folder holds %v (%v)", des, err)
	}
}
