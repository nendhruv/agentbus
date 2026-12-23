//go:build integration

package isolation

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// needsPacking skips a test of packed staging where the private git is
// older than 2.37, which stages loose objects (staging), as a PATH git on
// Ubuntu 22.04 (2.34.1) does. TestStagingInAPackNeedsGit237 covers that path.
func needsPacking(t *testing.T) {
	t.Helper()
	if !privateGitAtLeast(context.Background(), 2, 37) {
		t.Skip("the private git is older than 2.37: it stages loose objects")
	}
}

// looseObject is a loose object's file under a git dir's objects folder.
var looseObject = regexp.MustCompile(`/objects/[0-9a-f]{2}/[0-9a-f]{38,62}$`)

// loose counts the loose objects of the private git at gitDir.
func loose(t *testing.T, gitDir string) int {
	t.Helper()
	n := 0
	filepath.WalkDir(filepath.Join(gitDir, "objects"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && looseObject.MatchString(filepath.ToSlash(p)) {
			n++
		}
		return nil
	})
	return n
}

// A copy's private git keeps the blobs a staging writes in one pack, not a
// file each: a Base of 300 files, a checkpoint of 60 edits and a fork leave
// loose only the trees (one per folder) and the commits. Each loose file is
// written beside the copy and removed again on close, a file event for each
// (fseventsd, 2026-12-01). The packed objects read back as before: the diff
// carries each edit's content, and git finds nothing missing.
func TestCopyStagesBlobsInAPack(t *testing.T) {
	needsPacking(t)
	folder := t.TempDir()
	files := map[string]string{}
	for i := 0; i < 300; i++ {
		files[fmt.Sprintf("d%d/f%03d.txt", i%3, i)] = fmt.Sprintf("file %d\n", i)
	}
	fixture(t, folder, files)
	b, s := open(t, Copy, folder)
	// Three folders and the top: four trees, and the Base commit.
	if n := loose(t, s.gitShadowDir()); n > 5 {
		t.Fatalf("Base left %d loose objects, want the 4 trees and the commit", n)
	}
	edits := map[string]string{}
	for i := 0; i < 60; i++ {
		edits[fmt.Sprintf("d%d/f%03d.txt", i%3, i)] = fmt.Sprintf("edited %d\n", i)
	}
	fixture(t, s.Dir, edits)
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	if n := loose(t, s.gitShadowDir()); n > 10 {
		t.Fatalf("a checkpoint of 60 edits left %d loose objects in all, want 4 more trees and a commit", n)
	}
	c, err := b.Diff(s, Base, "t1")
	if err != nil || len(c.Files) != 60 {
		t.Fatalf("diff: %d files (%v)", len(c.Files), err)
	}
	for _, f := range c.Files {
		if f.Diff == nil {
			t.Fatalf("%s has no diff: its content was not read back", f.Path)
		}
	}
	if _, err := s.shadowGit(context.Background(), "fsck", "--no-progress", "--no-dangling"); err != nil {
		t.Fatalf("fsck: %v", err)
	}
	fork, err := b.Open(Request{ID: "job_2", Workdir: s.Workdir, From: s, FromCheckpoint: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(fork) })
	if n := loose(t, fork.gitShadowDir()); n > 10 {
		t.Fatalf("the fork's private git holds %d loose objects", n)
	}
	if got := read(t, filepath.Join(fork.Dir, "d0/f000.txt")); got != "edited 0\n" {
		t.Fatalf("fork d0/f000.txt = %q", got)
	}
}

// manyEdits writes n edited files into dir, in three folders.
func manyEdits(t *testing.T, dir string, n int, tag string) {
	t.Helper()
	edits := map[string]string{}
	for i := 0; i < n; i++ {
		edits[fmt.Sprintf("d%d/f%03d.txt", i%3, i)] = fmt.Sprintf("%s %d\n", tag, i)
	}
	fixture(t, dir, edits)
}

// A copy made before 0.6.6 stages with git add -A, a checkpoint in the copy
// and an update from the person's folder alike: those blobs go into a pack
// too.
func TestLegacyCopyStagesBlobsInAPack(t *testing.T) {
	needsPacking(t)
	folder := t.TempDir()
	manyEdits(t, folder, 300, "file")
	b, s := open(t, Copy, folder)
	s.Nested = false // as space.json reads for a copy made before
	before := loose(t, s.gitShadowDir())
	manyEdits(t, s.Dir, 60, "copy")
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	if n := loose(t, s.gitShadowDir()) - before; n > 5 {
		t.Fatalf("a checkpoint of 60 edits made %d loose objects, want 4 trees and a commit", n)
	}
	before = loose(t, s.gitShadowDir())
	for i := 100; i < 160; i++ {
		fixture(t, folder, map[string]string{fmt.Sprintf("d%d/f%03d.txt", i%3, i): fmt.Sprintf("person %d\n", i)})
	}
	res, err := b.UpdateFrom(s, "", func(string) (string, bool) { return folder, true }, false)
	if err != nil || !res.Clean {
		t.Fatalf("update: %+v %v", res, err)
	}
	if n := loose(t, s.gitShadowDir()) - before; n > 12 {
		t.Fatalf("an update of 60 files made %d loose objects, want trees and commits only", n)
	}
	if got := read(t, filepath.Join(s.Dir, "d1/f100.txt")); got != "person 100\n" {
		t.Fatalf("d1/f100.txt = %q after the update", got)
	}
}

// Every git stages in a pack: the blobs go through fast-import, which every
// version has, never through update-index reading the copy's files (before
// 2.37 it closed the pack after each blob). A stand-in git answers the
// version and runs the real one.
func TestStagingInAPackOnEveryGit(t *testing.T) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on PATH")
	}
	for _, tc := range []struct {
		version string
		packs   bool
	}{{"2.34.1", true}, {"2.36.6", true}, {"2.37.0", true}, {"3.0.0", true}} {
		dir := t.TempDir()
		notes := filepath.Join(dir, "runs")
		program := filepath.Join(dir, "git-"+tc.version)
		script := "#!/bin/sh\ncase \"$*\" in *--version) echo 'git version " + tc.version + "'; exit 0;; esac\n" +
			"printf '%s\\n' \"$*\" >> '" + notes + "'\nexec '" + real + "' \"$@\"\n"
		if err := os.WriteFile(program, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Run(tc.version, func(t *testing.T) {
			was := privateGitProgram.Load()
			UsePrivateGit(program, nil)
			t.Cleanup(func() { privateGitProgram.Store(was) })
			folder := t.TempDir()
			manyEdits(t, folder, 30, "file")
			open(t, Copy, folder)
			ran, _ := os.ReadFile(notes)
			if got := strings.Contains(string(ran), "fastimport.unpackLimit=1 fast-import"); got != tc.packs {
				t.Errorf("git %s: staged in a pack %v, want %v", tc.version, got, tc.packs)
			}
		})
	}
}

// A fork's reset writes only the files that differ from its checkpoint: the
// rest stay the clone's, never written again (two file events each, and the
// clone's shared blocks lost). A file is written again when its time is no
// longer the old one every file was given. A file the source changed after
// the checkpoint is still put back to it. On a git before 2.37 too, which
// stages loose objects: the stand-in answers its version and runs the real
// git.
func TestForkWritesOnlyWhatDiffers(t *testing.T) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on PATH")
	}
	for _, version := range []string{"", "2.34.1"} {
		t.Run("git"+version, func(t *testing.T) {
			if version != "" {
				program := filepath.Join(t.TempDir(), "git")
				script := "#!/bin/sh\ncase \"$*\" in *--version) echo 'git version " + version + "'; exit 0;; esac\nexec '" + real + "' \"$@\"\n"
				if err := os.WriteFile(program, []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
				was := privateGitProgram.Load()
				UsePrivateGit(program, nil)
				t.Cleanup(func() { privateGitProgram.Store(was) })
			}
			folder := t.TempDir()
			manyEdits(t, folder, 60, "file")
			old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
			filepath.WalkDir(folder, func(p string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					os.Chtimes(p, old, old)
				}
				return nil
			})
			b, src := open(t, Copy, folder)
			fixture(t, src.Dir, map[string]string{"d0/f000.txt": "turn 1\n"})
			if _, err := b.Checkpoint(src, "t1"); err != nil {
				t.Fatal(err)
			}
			// After the checkpoint: the fork must not see this edit.
			fixture(t, src.Dir, map[string]string{"d1/f001.txt": "later\n"})
			fork, err := b.Open(Request{ID: "job_2", Workdir: src.Workdir, From: src, FromCheckpoint: "t1"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { b.Close(fork) })
			if got := read(t, filepath.Join(fork.Dir, "d0/f000.txt")); got != "turn 1\n" {
				t.Fatalf("d0/f000.txt = %q, want the checkpoint's", got)
			}
			if got := read(t, filepath.Join(fork.Dir, "d1/f001.txt")); got != "file 1\n" {
				t.Fatalf("d1/f001.txt = %q, want the checkpoint's", got)
			}
			var written []string
			for i := 2; i < 60; i++ {
				p := fmt.Sprintf("d%d/f%03d.txt", i%3, i)
				fi, err := os.Stat(filepath.Join(fork.Dir, p))
				if err != nil {
					t.Fatal(err)
				}
				if !fi.ModTime().Equal(old) {
					written = append(written, p)
				}
			}
			if len(written) > 0 {
				t.Fatalf("the fork wrote %d unchanged files again, %v first", len(written), written[0])
			}
		})
	}
}
