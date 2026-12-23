package isolation

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// monoRepo is the repo of #428: mono/, ignoring __pycache__/ and *.pyc,
// with services/api holding app/main.py, the tracked
// build/docker/Dockerfile, and an ignored .pyc. It answers the folder
// services/api.
func monoRepo(t *testing.T) (mono, folder string) {
	t.Helper()
	mono = t.TempDir()
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{
		".gitignore":                                        "__pycache__/\n*.pyc\n",
		"services/api/app/main.py":                          "x=1\n",
		"services/api/build/docker/Dockerfile":              "FROM python:3.12\n",
		"services/api/app/__pycache__/main.cpython-312.pyc": "v1",
	})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	return mono, filepath.Join(mono, "services", "api")
}

// issueTurn is the turn of #428, run in the copy's folder.
func issueTurn(t *testing.T, dir string) {
	fixture(t, dir, map[string]string{
		"app/main.py":                          "x=2\n",
		"app/__pycache__/main.cpython-312.pyc": "agent",
		"build/docker/Dockerfile":              "FROM python:3.13\n",
		"build/docker/entry.sh":                "exec uvicorn\n",
	})
}

// A Copy session on a folder inside a git repo takes that repo's word, as
// git does when it runs in that folder (#428): the repo tracks
// build/docker/Dockerfile, so it is the work under the built-in /build/
// rule, and so is a new entry.sh beside it; the repo's *.pyc rule leaves the
// .pyc out. Before, the changes held main.py and the .pyc, and Apply wrote
// the .pyc into the folder and left the Dockerfile as it was.
func TestFolderInsideRepoTakesTheRepo(t *testing.T) {
	_, folder := monoRepo(t)
	b, s := open(t, Copy, folder)
	issueTurn(t, s.Dir)
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	want := []string{"app/main.py", "build/docker/Dockerfile", "build/docker/entry.sh"}
	if got := changesetNames(t, s, "t1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	applied, err := applyIn(t, s, folder, Base, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(applied.Files, want) {
		t.Fatalf("applied %v, want %v", applied.Files, want)
	}
	for p, c := range map[string]string{
		"app/main.py":                          "x=2\n",
		"build/docker/Dockerfile":              "FROM python:3.13\n",
		"build/docker/entry.sh":                "exec uvicorn\n",
		"app/__pycache__/main.cpython-312.pyc": "v1",
	} {
		if got := read(t, filepath.Join(folder, filepath.FromSlash(p))); got != c {
			t.Errorf("folder %s: %q, want %q", p, got, c)
		}
	}
}

// The copy holds nothing of the enclosing repo's .git, and Apply writes
// nothing into it.
func TestFolderInsideRepoLeavesItsGitAlone(t *testing.T) {
	mono, folder := monoRepo(t)
	index := filepath.Join(mono, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	b, s := open(t, Copy, folder)
	if _, err := os.Lstat(filepath.Join(s.Dir, ".git")); err == nil {
		t.Fatal("the copy holds a .git")
	}
	issueTurn(t, s.Dir)
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	if _, err := applyIn(t, s, folder, Base, "t1"); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(index)
	if string(before) != string(after) {
		t.Fatal("the enclosing repo's index changed")
	}
}

// changedBy writes files into the copy as a turn, checkpoints it as name, and
// answers the changeset's paths.
func changedBy(t *testing.T, b Backend, s *Space, name string, files map[string]string) []string {
	t.Helper()
	fixture(t, s.Dir, files)
	if _, err := b.Checkpoint(s, name); err != nil {
		t.Fatal(err)
	}
	return changesetNames(t, s, name)
}

// An update reads the repo above the person's folder live, by the same rule:
// the person's edit of the tracked Dockerfile and a new file beside it come
// in; the person's .pyc, which the repo ignores, does not.
func TestFolderInsideRepoUpdate(t *testing.T) {
	_, folder := monoRepo(t)
	b, s := open(t, Copy, folder)
	changedBy(t, b, s, "t1", map[string]string{"app/main.py": "x=2\n"})
	fixture(t, folder, map[string]string{
		"build/docker/Dockerfile":              "FROM python:3.13\n",
		"build/docker/entry.sh":                "exec uvicorn\n",
		"app/__pycache__/main.cpython-312.pyc": "theirs",
	})
	res, err := b.UpdateFrom(s, "", at(folder), false)
	if err != nil || !res.Clean {
		t.Fatalf("update: %+v %v", res, err)
	}
	for p, c := range map[string]string{
		"app/main.py":                          "x=2\n",
		"build/docker/Dockerfile":              "FROM python:3.13\n",
		"build/docker/entry.sh":                "exec uvicorn\n",
		"app/__pycache__/main.cpython-312.pyc": "v1",
	} {
		if got := read(t, filepath.Join(s.Dir, filepath.FromSlash(p))); got != c {
			t.Errorf("copy %s: %q, want %q", p, got, c)
		}
	}
}

// An update keeps what the repo above tracks as theirs read it (Codex's
// review, 2026-12-13). The person force-adds an ignored .pyc after Open, and
// an update brings it in. The turn removes it, checkpoints, makes it again
// and checkpoints. The second checkpoint holds it, so the apply writes the
// turn's file. Before, the copy read the list kept at Open, which lacked the
// file: the checkpoint left it out, and the apply removed the person's file.
func TestFolderInsideRepoUpdateKeepsWhatTheRepoTracks(t *testing.T) {
	mono, folder := monoRepo(t)
	b, s := open(t, Copy, folder)
	fixture(t, folder, map[string]string{"app/x.pyc": "theirs"})
	gitDo(t, mono, "add", "-f", "services/api/app/x.pyc")
	res, err := b.UpdateFrom(s, "", at(folder), false)
	if err != nil || !res.Clean {
		t.Fatalf("update: %+v %v", res, err)
	}
	if got := read(t, filepath.Join(s.Dir, "app", "x.pyc")); got != "theirs" {
		t.Fatalf("the update brought %q", got)
	}
	if err := os.Remove(filepath.Join(s.Dir, "app", "x.pyc")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	if got, want := changedBy(t, b, s, "t2", map[string]string{"app/x.pyc": "again"}), []string{"app/x.pyc"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	if _, err := applyIn(t, s, folder, res.Theirs, "t2"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(folder, "app", "x.pyc")); got != "again" {
		t.Fatalf("folder app/x.pyc: %q, want %q", got, "again")
	}
}

// A fork from an update's theirs reads the list theirs was read with
// (Codex's review, 2026-12-13). The update brings in a .pyc the person
// force-added after Open; a fork is made at theirs, removes the file,
// checkpoints, makes it again and checkpoints. The second checkpoint holds
// it. Before, the list was kept for the merge only: the fork, whose line
// never reaches the merge, read Open's list, which lacked the file.
func TestFolderInsideRepoForkFromTheirs(t *testing.T) {
	mono, folder := monoRepo(t)
	b, s := open(t, Copy, folder)
	fixture(t, folder, map[string]string{"app/x.pyc": "theirs"})
	gitDo(t, mono, "add", "-f", "services/api/app/x.pyc")
	res, err := b.UpdateFrom(s, "", at(folder), false)
	if err != nil || !res.Clean {
		t.Fatalf("update: %+v %v", res, err)
	}
	fork, err := b.Open(Request{ID: "job_2", Workdir: s.Workdir, From: s, FromCheckpoint: res.Theirs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(fork) })
	if got := read(t, filepath.Join(fork.Dir, "app", "x.pyc")); got != "theirs" {
		t.Fatalf("the fork holds %q", got)
	}
	if err := os.Remove(filepath.Join(fork.Dir, "app", "x.pyc")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Checkpoint(fork, "t1"); err != nil {
		t.Fatal(err)
	}
	if got, want := changedBy(t, b, fork, "t2", map[string]string{"app/x.pyc": "again"}), []string{"app/x.pyc"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// The rules apply in git's order: the .gitignore files from the repo's top
// down (services/.gitignore between them), the folder's own over those
// above it (its !keep.log, its !gen/ over a folder rule above), then the
// repo's info/exclude and its core.excludesFile, relative to the repo's top.
func TestFolderInsideRepoRuleOrder(t *testing.T) {
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{
		".gitignore":               "*.tmp\n",
		".myignore":                "*.bak\n",
		"services/.gitignore":      "*.log\ngen/\n",
		"services/api/.gitignore":  "!keep.log\n!gen/\n",
		"services/api/app/main.py": "x=1\n",
	})
	gitDo(t, mono, "config", "core.excludesFile", ".myignore")
	if err := os.WriteFile(filepath.Join(mono, ".git", "info", "exclude"), []byte("secret.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	b, s := open(t, Copy, filepath.Join(mono, "services", "api"))
	got := changedBy(t, b, s, "t1", map[string]string{
		"a.log": "x", "keep.log": "x", "gen/x.txt": "x", "t.tmp": "x", "secret.txt": "x", "c.bak": "x", "build/out.o": "x",
	})
	// build/ is no folder the repo leaves out: the built-in list is not read.
	want := []string{"build/out.o", "gen/x.txt", "keep.log"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// A folder the repo itself leaves out: only what the repo tracks there is
// the work, as git status there shows no untracked file.
func TestFolderInsideRepoThatTheRepoIgnores(t *testing.T) {
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{".gitignore": "services/\n", "services/api/main.py": "x=1\n"})
	gitDo(t, mono, "add", ".gitignore")
	gitDo(t, mono, "add", "-f", "services/api/main.py")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	b, s := open(t, Copy, filepath.Join(mono, "services", "api"))
	got := changedBy(t, b, s, "t1", map[string]string{"main.py": "x=2\n", "new.py": "n"})
	if want := []string{"main.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// sparseCone makes mono's checkout sparse in cone mode on dir, with a
// sparse index, as git sparse-checkout set --cone --sparse-index dir does
// from git 2.35. It is built from the settings and git sparse-checkout
// reapply, which older git reads alike: git 2.34's set took --cone and
// --sparse-index as patterns, a checkout without cone mode or a sparse
// index (2026-12-23). The index must come out sparse.
func sparseCone(t testing.TB, mono, dir string) {
	t.Helper()
	gitDo(t, mono, "config", "core.sparseCheckout", "true")
	gitDo(t, mono, "config", "core.sparseCheckoutCone", "true")
	gitDo(t, mono, "config", "index.sparse", "true")
	patterns := "/*\n!/*/\n"
	parts := strings.Split(dir, "/")
	for i := range parts[:len(parts)-1] {
		above := strings.Join(parts[:i+1], "/")
		patterns += "/" + above + "/\n!/" + above + "/*/\n"
	}
	patterns += "/" + dir + "/\n"
	if err := os.WriteFile(filepath.Join(mono, ".git", "info", "sparse-checkout"), []byte(patterns), 0o644); err != nil {
		t.Fatal(err)
	}
	gitDo(t, mono, "sparse-checkout", "reapply")
	index, err := os.ReadFile(filepath.Join(mono, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(index), "sdir") {
		t.Fatal("the index is not sparse")
	}
}

// readsSparseIndex says whether the git here reads a sparse index
// unexpanded (ls-files --sparse, git 2.35). An older git's copy refuses
// a repo whose index can be sparse (errIndex), never reads part of it.
func readsSparseIndex(t *testing.T) bool {
	return privateGitAtLeast(t.Context(), 2, 35)
}

// openRefused fails the test unless a Copy session on folder is refused
// with errIndex.
func openRefused(t *testing.T, folder string) {
	t.Helper()
	b, _ := Get(Copy)
	ref, _ := lenderFor(t, folder)
	s, err := b.Open(Request{ID: "job_1", Workdir: filepath.Join(t.TempDir(), "worktrees"), Folder: folder, Ref: ref})
	if err == nil {
		b.Close(s)
		t.Fatal("the copy opened on part of the index")
	}
	if !errors.Is(err, errIndex) {
		t.Fatalf("open: %v, want errIndex", err)
	}
}

// A sparse checkout, with a sparse index, whose cone holds the folder: the
// index's entries git can list are found, a folder outside the cone is not
// on disk, and nothing fails for want of the repo's objects.
func TestFolderInsideSparseRepo(t *testing.T) {
	mono, folder := monoRepo(t)
	fixture(t, mono, map[string]string{"libs/other/x.py": "o\n"})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "libs")
	sparseCone(t, mono, "services/api")
	if _, err := os.Stat(filepath.Join(mono, "libs")); err == nil {
		t.Fatal("libs is still checked out")
	}
	if !readsSparseIndex(t) {
		openRefused(t, folder)
		return
	}
	b, s := open(t, Copy, folder)
	issueTurn(t, s.Dir)
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	want := []string{"app/main.py", "build/docker/Dockerfile", "build/docker/entry.sh"}
	if got := changesetNames(t, s, "t1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// A sparse checkout without cone mode whose patterns leave the repo's top
// .gitignore off the disk: git reads a skip-worktree .gitignore from the
// index, so it still leaves the turn's .pyc out, and so does the copy's
// checkpoint; the apply of that checkpoint leaves the person's .pyc as it
// was (an apply reads no rules). Before, the copy read the
// rules above the folder from the disk only and counted the .pyc as work
// (seen on git 2.34.1, whose sparse-checkout set took --cone as a pattern,
// 2026-12-23). Built with core.sparseCheckout and read-tree, which every
// git reads alike.
func TestFolderInsideSparseRepoRulesOffDisk(t *testing.T) {
	mono, folder := monoRepo(t)
	gitDo(t, mono, "config", "core.sparseCheckout", "true")
	if err := os.WriteFile(filepath.Join(mono, ".git", "info", "sparse-checkout"), []byte("/services/api/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitDo(t, mono, "read-tree", "-mu", "HEAD")
	if _, err := os.Lstat(filepath.Join(mono, ".gitignore")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the top .gitignore is on disk: %v", err)
	}
	pyc := filepath.Join(folder, "app", "__pycache__", "new.cpython-312.pyc")
	fixture(t, folder, map[string]string{"app/__pycache__/new.cpython-312.pyc": "p"})
	if err := gitCmd("-C", folder, "check-ignore", "-q", pyc).Run(); err != nil {
		t.Fatalf("git here does not leave the .pyc out: %v", err)
	}
	if err := os.Remove(pyc); err != nil {
		t.Fatal(err)
	}
	b, s := open(t, Copy, folder)
	issueTurn(t, s.Dir)
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	want := []string{"app/main.py", "build/docker/Dockerfile", "build/docker/entry.sh"}
	if got := changesetNames(t, s, "t1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	if _, err := applyIn(t, s, folder, Base, "t1"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(folder, "app", "__pycache__", "main.cpython-312.pyc")); got != "v1" {
		t.Fatalf("the apply wrote the .pyc: %q", got)
	}
}

// The folder named in another case than the disk lists it, and a disk that
// lists the folders above it in another case than the index holds them,
// where the disk and the repo take case as one name: the repo's files are
// found either way. The repo leaves build/ out, so only its index keeps the
// Dockerfile the work.
func TestFolderInsideRepoCaseSpelling(t *testing.T) {
	mono, _ := monoRepo(t)
	if _, err := os.Stat(filepath.Join(mono, "SERVICES")); err != nil {
		t.Skip("this disk tells case apart")
	}
	if err := os.WriteFile(filepath.Join(mono, ".gitignore"), []byte("__pycache__/\n*.pyc\nbuild/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The disk lists Services; the index holds services.
	if err := os.Rename(filepath.Join(mono, "services"), filepath.Join(mono, "s.tmp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(mono, "s.tmp"), filepath.Join(mono, "Services")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"services/API", "Services/api"} {
		t.Run(name, func(t *testing.T) {
			b, s := open(t, Copy, filepath.Join(mono, filepath.FromSlash(name)))
			issueTurn(t, s.Dir)
			if _, err := b.Checkpoint(s, "t1"); err != nil {
				t.Fatal(err)
			}
			want := []string{"app/main.py", "build/docker/Dockerfile"}
			if got := changesetNames(t, s, "t1"); !reflect.DeepEqual(got, want) {
				t.Fatalf("changeset: %v, want %v", got, want)
			}
		})
	}
}

// A folder above the folder named in decomposed Unicode on disk, which git
// holds composed where it composes names (macOS) and as written elsewhere:
// the repo's files are found either way. The repo leaves build/ out, so
// only its index keeps the Dockerfile the work.
func TestFolderInsideRepoUnicodeSpelling(t *testing.T) {
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	nfd := "cafe\u0301" // café, decomposed
	fixture(t, mono, map[string]string{
		".gitignore":                         "*.pyc\nbuild/\n",
		nfd + "/api/build/docker/Dockerfile": "FROM python:3.12\n",
		nfd + "/api/app/main.py":             "x=1\n",
	})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "add", "-f", nfd+"/api/build/docker/Dockerfile")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	b, s := open(t, Copy, filepath.Join(mono, nfd, "api"))
	got := changedBy(t, b, s, "t1", map[string]string{"build/docker/Dockerfile": "FROM python:3.13\n", "app/x.pyc": "p"})
	if want := []string{"build/docker/Dockerfile"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// What is read when: the copy's checkpoints read the repo's rules as they
// were at Open; the person's side of an update reads them as they are. A
// rule the person adds after Open leaves out their own new file from the
// update, and does not change what the turn's checkpoint holds.
func TestFolderInsideRepoOpenVersusLive(t *testing.T) {
	mono, folder := monoRepo(t)
	b, s := open(t, Copy, folder)
	if err := os.WriteFile(filepath.Join(mono, ".gitignore"), []byte("__pycache__/\n*.pyc\n*.gen\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := changedBy(t, b, s, "t1", map[string]string{"x.gen": "turn"}), []string{"x.gen"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	fixture(t, folder, map[string]string{"y.gen": "theirs", "y.txt": "theirs"})
	res, err := b.UpdateFrom(s, "", at(folder), false)
	if err != nil || !res.Clean {
		t.Fatalf("update: %+v %v", res, err)
	}
	if got := read(t, filepath.Join(s.Dir, "y.txt")) + "|" + read(t, filepath.Join(s.Dir, "y.gen")); got != "theirs|<missing>" {
		t.Fatalf("the update brought %q", got)
	}
}

// A folder inside a submodule: the submodule's repo decides, through its
// .git file, and none of the superproject's rules reaches into it.
func TestFolderInsideSubmodule(t *testing.T) {
	sub := t.TempDir()
	gitDo(t, sub, "init", "-q")
	fixture(t, sub, map[string]string{".gitignore": "*.pyc\n", "pkg/build/x.txt": "v1\n"})
	gitDo(t, sub, "add", "-A")
	gitDo(t, sub, "commit", "-q", "-m", "sub")
	super := t.TempDir()
	gitDo(t, super, "init", "-q")
	fixture(t, super, map[string]string{".gitignore": "*.txt\n"})
	gitDo(t, super, "add", "-A")
	gitDo(t, super, "submodule", "add", "-q", sub, "libs/sub")
	gitDo(t, super, "commit", "-q", "-m", "super")
	b, s := open(t, Copy, filepath.Join(super, "libs", "sub", "pkg"))
	got := changedBy(t, b, s, "t1", map[string]string{"build/x.txt": "v2\n", "new.txt": "n", "a.pyc": "p"})
	if want := []string{"build/x.txt", "new.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// A folder inside a linked worktree: the worktree's index and the main
// repo's info/exclude decide, through the worktree's .git file.
func TestFolderInsideWorktree(t *testing.T) {
	mono, _ := monoRepo(t)
	if err := os.WriteFile(filepath.Join(mono, ".git", "info", "exclude"), []byte("*.secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	gitDo(t, mono, "worktree", "add", "-q", "-b", "side", wt)
	folder := filepath.Join(wt, "services", "api")
	b, s := open(t, Copy, folder)
	issueTurn(t, s.Dir)
	fixture(t, s.Dir, map[string]string{"k.secret": "s"})
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	want := []string{"app/main.py", "build/docker/Dockerfile", "build/docker/entry.sh"}
	if got := changesetNames(t, s, "t1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	if _, err := applyIn(t, s, folder, Base, "t1"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(folder, "build", "docker", "Dockerfile")); got != "FROM python:3.13\n" {
		t.Fatalf("worktree Dockerfile: %q", got)
	}
}

// A repo below the folder keeps its own rules: the enclosing repo's *.pyc
// does not reach into it, and its own *.log does.
func TestFolderInsideRepoWithNestedRepo(t *testing.T) {
	mono, folder := monoRepo(t)
	lib := filepath.Join(folder, "vendor", "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	gitDo(t, lib, "init", "-q")
	fixture(t, lib, map[string]string{".gitignore": "*.log\n", "l.py": "1\n"})
	gitDo(t, lib, "add", "-A")
	gitDo(t, lib, "commit", "-q", "-m", "lib")
	_ = mono
	b, s := open(t, Copy, folder)
	got := changedBy(t, b, s, "t1", map[string]string{"vendor/lib/x.pyc": "p", "vendor/lib/y.log": "l", "app/z.pyc": "p"})
	if want := []string{"vendor/lib/x.pyc"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// In a copy of several folders, a folder inside a repo takes that repo's
// word, and a folder with no repo keeps the built-in list.
func TestFolderInsideRepoInSeveralFolders(t *testing.T) {
	_, folder := monoRepo(t)
	c := t.TempDir()
	fixture(t, c, map[string]string{"x.txt": "x1", "dist/out.js": "o1"})
	b, s := openPlacesT(t, []Place{{Name: "api", Folder: folder, Ref: "ra"}, {Name: "c", Folder: c, Ref: "rc"}})
	got := changedBy(t, b, s, "t1", map[string]string{
		"api/build/docker/Dockerfile": "FROM python:3.13\n", "api/build/docker/entry.sh": "e",
		"api/app/__pycache__/main.cpython-312.pyc": "agent", "c/x.txt": "x2", "c/dist/out.js": "o2",
	})
	want := []string{"api/build/docker/Dockerfile", "api/build/docker/entry.sh", "c/x.txt"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// The repo's core.excludesFile, a file in the repo outside the folder, is
// read as it was at Open by the copy's checkpoints: the person editing it
// after Open does not make a file the copy held since Open new.
func TestFolderInsideRepoExcludesFileKeptAtOpen(t *testing.T) {
	mono, folder := monoRepo(t)
	if err := os.WriteFile(filepath.Join(mono, ".myignore"), []byte("*.gen\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitDo(t, mono, "config", "core.excludesFile", ".myignore")
	fixture(t, folder, map[string]string{"x.gen": "made"})
	b, s := open(t, Copy, folder)
	if err := os.WriteFile(filepath.Join(mono, ".myignore"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := changedBy(t, b, s, "t1", map[string]string{"app/main.py": "x=2\n"}), []string{"app/main.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// A bare core.ignorecase (git reads it as true) beside core.excludesFile
// still leaves out what the excludes file names, at a repo's top and in a
// folder inside a repo.
func TestBareIgnorecaseKeepsExcludesFile(t *testing.T) {
	mono, folder := monoRepo(t)
	if err := os.WriteFile(filepath.Join(mono, ".myignore"), []byte("*.gen\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitDo(t, mono, "config", "core.excludesFile", ".myignore")
	f, err := os.OpenFile(filepath.Join(mono, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("[core]\n\tignorecase\n")
	f.Close()
	for name, dir := range map[string]string{"top": mono, "inside": folder} {
		t.Run(name, func(t *testing.T) {
			b, s := open(t, Copy, dir)
			if got := changedBy(t, b, s, "t1", map[string]string{"x.gen": "g", "y.txt": "y"}); !reflect.DeepEqual(got, []string{"y.txt"}) {
				t.Fatalf("changeset: %v, want [y.txt]", got)
			}
		})
	}
}

// A folder outside a sparse index's cone, whose tracked files the person
// has on disk anyway: the index holds the folder as one entry only the
// repo's objects expand. Its tracked file under an ignore rule is still the
// work, in the changes, the apply and the update. The repo's path may hold
// ':', which splits git's list of lent object folders, and '"' and '\',
// which its quoting reads.
func TestFolderOutsideSparseCone(t *testing.T) {
	for _, name := range []string{"mono", "mono:repo", `mono"q\\b`} {
		t.Run(name, func(t *testing.T) { outsideSparseCone(t, filepath.Join(t.TempDir(), name)) })
	}
}

func outsideSparseCone(t *testing.T, mono string) {
	if err := os.MkdirAll(mono, 0o755); err != nil {
		t.Fatal(err)
	}
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{".gitignore": "*.gen\n", "selected/a.txt": "a\n", "other/pkg/x.gen": "v1\n", "other/pkg/m.py": "1\n"})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "add", "-f", "other/pkg/x.gen")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	sparseCone(t, mono, "selected")
	folder := filepath.Join(mono, "other", "pkg")
	fixture(t, folder, map[string]string{"x.gen": "v1\n", "m.py": "1\n"})
	if !readsSparseIndex(t) {
		openRefused(t, folder)
		return
	}
	b, s := open(t, Copy, folder)
	if got, want := changedBy(t, b, s, "t1", map[string]string{"x.gen": "v2\n", "y.gen": "n"}), []string{"x.gen"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	fixture(t, folder, map[string]string{"m.py": "theirs\n"})
	res, err := b.UpdateFrom(s, "", at(folder), false)
	if err != nil || !res.Clean {
		t.Fatalf("update: %+v %v", res, err)
	}
	if got := read(t, filepath.Join(s.Dir, "m.py")); got != "theirs\n" {
		t.Fatalf("the update brought m.py %q", got)
	}
	if _, err := applyIn(t, s, folder, Base, "t1"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(folder, "x.gen")); got != "v2\n" {
		t.Fatalf("folder x.gen: %q", got)
	}
}

// A folder outside a sparse index's cone whose rules sit in a .gitignore
// above it that only the index's folder entry holds: git reads it from the
// repo's objects (checked on git 2.39.5, 2026-12-23), so y.gen is left out
// of the copy's changes as git check-ignore there leaves it out.
func TestFolderOutsideSparseConeRulesInEntry(t *testing.T) {
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{"selected/a.txt": "a\n", "other/.gitignore": "*.gen\n", "other/pkg/m.py": "1\n"})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	sparseCone(t, mono, "selected")
	folder := filepath.Join(mono, "other", "pkg")
	fixture(t, folder, map[string]string{"m.py": "1\n"})
	if _, err := os.Lstat(filepath.Join(mono, "other", ".gitignore")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("other/.gitignore is on disk: %v", err)
	}
	wantIgnored(t, folder, map[string]bool{"y.gen": true, "z.txt": false})
	if !readsSparseIndex(t) {
		openRefused(t, folder)
		return
	}
	b, s := open(t, Copy, folder)
	if got, want := changedBy(t, b, s, "t1", map[string]string{"m.py": "2\n", "y.gen": "n", "z.txt": "z"}), []string{"m.py", "z.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// A folder named in decomposed Unicode on disk, under a rule of the repo
// anchored to its composed name, where the repo's git composes names: git in
// that folder leaves x.gen out, and so does the copy.
func TestFolderInsideRepoUnicodeAnchoredRule(t *testing.T) {
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	sd, err := makeScratch(filepath.Join(t.TempDir(), "sd"), "")
	if err != nil {
		t.Fatal(err)
	}
	if v, set := configBool(t.Context(), sd, filepath.Join(mono, ".git", "config"), "core.precomposeunicode"); !set || !v {
		t.Skip("git here does not compose names")
	}
	nfd := "café"
	fixture(t, mono, map[string]string{".gitignore": "/café/api/*.gen\n", nfd + "/api/m.py": "1\n"})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	b, s := open(t, Copy, filepath.Join(mono, nfd, "api"))
	if got, want := changedBy(t, b, s, "t1", map[string]string{"x.gen": "g", "m.py": "2\n"}), []string{"m.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// A linked worktree with its own core.excludesFile (extensions.worktreeConfig,
// git config --worktree): a folder inside it leaves out what that file names.
func TestFolderInsideWorktreeOwnExcludes(t *testing.T) {
	mono, _ := monoRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	gitDo(t, mono, "worktree", "add", "-q", "-b", "side", wt)
	gitDo(t, wt, "config", "extensions.worktreeConfig", "true")
	gitDo(t, wt, "config", "--worktree", "core.excludesFile", ".wtignore")
	if err := os.WriteFile(filepath.Join(wt, ".wtignore"), []byte("*.gen\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, s := open(t, Copy, filepath.Join(wt, "services", "api"))
	if got, want := changedBy(t, b, s, "t1", map[string]string{"x.gen": "g", "app/main.py": "x=2\n"}), []string{"app/main.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// An update that does not land keeps the list the copy's checkpoints were
// made with (Codex's review, 2026-12-13). The repo tracks app/keep.pyc under
// its *.pyc rule at Open; the person then stops tracking it, keeping the
// file. The update fails as its refs move. The turn removes keep.pyc,
// checkpoints, makes it again and checkpoints: the second checkpoint holds
// it, so the apply writes the turn's file. Before, the failed update kept
// the person's newer list, the checkpoint left keep.pyc out, and the apply
// removed the person's file.
func TestFolderInsideRepoFailedUpdateKeepsTheList(t *testing.T) {
	mono, folder := monoRepo(t)
	fixture(t, folder, map[string]string{"app/keep.pyc": "k"})
	gitDo(t, mono, "add", "-f", "services/api/app/keep.pyc")
	gitDo(t, mono, "commit", "-q", "-m", "keep")
	b, s := open(t, Copy, folder)
	gitDo(t, mono, "rm", "-q", "--cached", "services/api/app/keep.pyc")
	// git takes a held lock as another writer's: the refs cannot move.
	lock := filepath.Join(s.gitShadowDir(), "refs", "heads", "main.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := b.UpdateFrom(s, "", at(folder), false); err == nil {
		t.Fatalf("the update landed with its refs locked: %+v", res)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.Dir, "app", "keep.pyc")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	if got, want := changedBy(t, b, s, "t2", map[string]string{"app/keep.pyc": "again"}), []string{"app/keep.pyc"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	if _, err := applyIn(t, s, folder, Base, "t2"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(folder, "app", "keep.pyc")); got != "again" {
		t.Fatalf("folder app/keep.pyc: %q, want %q", got, "again")
	}
}

// A discard back past an update reads the list its checkpoint was made
// with (Codex's review, 2026-12-13). The repo tracks app/keep.pyc under its
// *.pyc rule at Open; the person then stops tracking it, keeping the file,
// and an update lands. The turn is discarded back to Base, which holds
// keep.pyc; the next turn removes it, checkpoints, makes it again and
// checkpoints: the second checkpoint holds it, so the apply writes the
// turn's file. Before, the copy kept reading the update's list after the
// discard, the checkpoint left keep.pyc out, and the apply removed the
// person's file.
func TestFolderInsideRepoDiscardPastUpdateKeepsTheList(t *testing.T) {
	mono, folder := monoRepo(t)
	fixture(t, folder, map[string]string{"app/keep.pyc": "k"})
	gitDo(t, mono, "add", "-f", "services/api/app/keep.pyc")
	gitDo(t, mono, "commit", "-q", "-m", "keep")
	b, s := open(t, Copy, folder)
	gitDo(t, mono, "rm", "-q", "--cached", "services/api/app/keep.pyc")
	if res, err := b.UpdateFrom(s, "", at(folder), false); err != nil || !res.Clean {
		t.Fatalf("update: %+v %v", res, err)
	}
	if err := b.RestoreTo(s, Base); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(s.Dir, "app", "keep.pyc")); got != "k" {
		t.Fatalf("the discard left app/keep.pyc as %q", got)
	}
	if err := os.Remove(filepath.Join(s.Dir, "app", "keep.pyc")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	if got, want := changedBy(t, b, s, "t2", map[string]string{"app/keep.pyc": "again"}), []string{"app/keep.pyc"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	if _, err := applyIn(t, s, folder, Base, "t2"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(folder, "app", "keep.pyc")); got != "again" {
		t.Fatalf("folder app/keep.pyc: %q, want %q", got, "again")
	}
	if des, _ := os.ReadDir(filepath.Join(s.state(), "folder-git", "up", "at")); len(des) != 0 {
		t.Fatalf("the discarded update's list is still kept: %d", len(des))
	}
}

// A sparse index whose folder entry names a tree the repo's objects lack (a
// partial clone): plain ls-files lists the rest and exits 0. The copy does
// not open on that part of the index, which would leave the folder's
// tracked files out of its checkpoints.
func TestFolderOutsideSparseConeMissingTree(t *testing.T) {
	mono := t.TempDir()
	gitDo(t, mono, "init", "-q")
	fixture(t, mono, map[string]string{"selected/a.txt": "a\n", "other/pkg/m.py": "1\n"})
	gitDo(t, mono, "add", "-A")
	gitDo(t, mono, "commit", "-q", "-m", "init")
	// other/ leaves the disk whole, so the index holds it as one entry.
	sparseCone(t, mono, "selected")
	folder := filepath.Join(mono, "other", "pkg")
	fixture(t, folder, map[string]string{"m.py": "1\n"})
	out, err := gitCmd("-C", mono, "rev-parse", "HEAD:other").Output()
	if err != nil {
		t.Fatal(err)
	}
	tree := strings.TrimSpace(string(out))
	if err := os.Remove(filepath.Join(mono, ".git", "objects", tree[:2], tree[2:])); err != nil {
		t.Fatal(err)
	}
	openRefused(t, folder)
}

// A git program that writes on its error stream and succeeds (Apple's git
// shim, which cannot cache inside a wall) still reads the repo above:
// only exit codes count (Codex's review, 2026-12-13).
func TestFolderInsideRepoGitWritesErrors(t *testing.T) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on PATH")
	}
	shim := filepath.Join(t.TempDir(), "git")
	script := "#!/bin/sh\necho \"git: error: couldn't create cache file\" >&2\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	was := privateGitProgram.Load()
	UsePrivateGit(shim, nil)
	t.Cleanup(func() { privateGitProgram.Store(was) })
	_, folder := monoRepo(t)
	b, s := open(t, Copy, folder)
	issueTurn(t, s.Dir)
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	want := []string{"app/main.py", "build/docker/Dockerfile", "build/docker/entry.sh"}
	if got := changesetNames(t, s, "t1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
}

// An update reads the repo above the folder once, for its theirs and for
// the list the copy keeps (Codex's review, 2026-12-13). The person
// force-adds app/x.pyc, new since Open, and stops tracking it while the
// update runs, after the repo is read. Theirs brings the file in by that
// read, and the copy's later checkpoints read the same list: the turn
// removes the file, checkpoints, makes it again and checkpoints, and the
// apply writes the turn's file. Before, theirs read the repo a second
// time, live; a file tracked at one read and not at the other came in
// with theirs, was left out of the kept list, and the apply removed the
// person's file.
func TestFolderInsideRepoUpdateReadsTheRepoOnce(t *testing.T) {
	mono, folder := monoRepo(t)
	b, s := open(t, Copy, folder)
	fixture(t, folder, map[string]string{"app/x.pyc": "theirs"})
	gitDo(t, mono, "add", "-f", "services/api/app/x.pyc")
	testAfterEnclosingRead = func() {
		testAfterEnclosingRead = nil
		gitDo(t, mono, "rm", "-q", "--cached", "services/api/app/x.pyc")
	}
	t.Cleanup(func() { testAfterEnclosingRead = nil })
	res, err := b.UpdateFrom(s, "", at(folder), false)
	if err != nil || !res.Clean {
		t.Fatalf("update: %+v %v", res, err)
	}
	if got := read(t, filepath.Join(s.Dir, "app", "x.pyc")); got != "theirs" {
		t.Fatalf("the update brought %q", got)
	}
	if err := os.Remove(filepath.Join(s.Dir, "app", "x.pyc")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	if got, want := changedBy(t, b, s, "t2", map[string]string{"app/x.pyc": "again"}), []string{"app/x.pyc"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changeset: %v, want %v", got, want)
	}
	if _, err := applyIn(t, s, folder, res.Theirs, "t2"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(folder, "app", "x.pyc")); got != "again" {
		t.Fatalf("folder app/x.pyc: %q, want %q", got, "again")
	}
}
