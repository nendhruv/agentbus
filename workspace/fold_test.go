package workspace

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// many is n files of folder dir, each changed the same way.
func many(dir, change string, n int) []Change {
	out := make([]Change, n)
	for i := range out {
		out[i] = Change{Path: fmt.Sprintf("%sf%03d.x", dir, i), Change: change}
	}
	return out
}

func foldText(files []Change, room int, whole bool) []string {
	lines, rest := Fold(files, room, whole)
	var out []string
	for _, l := range lines {
		out = append(out, l.Text(strings.TrimSpace))
	}
	if rest.Files > 0 {
		out = append(out, rest.Text(strings.TrimSpace))
	}
	return out
}

// The shapes are of real changes (400 commits and what git writes in its own
// folder, 2026-12-23), with made-up names.
func TestFold(t *testing.T) {
	t.Parallel()
	objects := []Change{{Path: ".store/HEAD", Change: "modified"}, {Path: ".store/index", Change: "modified"}}
	for i := range 90 {
		objects = append(objects, Change{Path: fmt.Sprintf(".store/objects/%02x/%038d", i, i), Change: "added"})
	}
	for _, c := range []struct {
		name  string
		files []Change
		room  int
		part  bool
		want  []string
	}{
		{"a short list stays as it is", []Change{{Path: "b.go", Change: "modified"}, {Path: "a/c.go", Change: "added"}, {Path: "a/d.go", Change: "deleted"}}, 3, false,
			[]string{"b.go (modified)", "a/c.go (added)", "a/d.go (deleted)"}},
		{"only the busiest folder folds", slices.Concat(many("kitchen/", "modified", 9), many("garden/", "added", 3)), 6, false,
			[]string{"garden/f000.x (added)", "garden/f001.x (added)", "garden/f002.x (added)", "kitchen/ (9 files: 9 modified)"}},
		{"a few deleted files are named", slices.Concat(many("kitchen/", "added", 8), many("kitchen/m", "modified", 30), []Change{{Path: "kitchen/old.go", Change: "deleted"}}), 5, false,
			[]string{"kitchen/ (39 files: 8 added, 30 modified, 1 deleted: kitchen/old.go)"}},
		{"many deleted files are counted", slices.Concat(many("notes/", "deleted", 58), []Change{{Path: "LOG.md", Change: "modified"}}), 20, false,
			[]string{"LOG.md (modified)", "notes/ (58 files: 58 deleted)"}},
		{"many small folders fold at their parent", objects, 20, false,
			[]string{".store/HEAD (modified)", ".store/index (modified)", ".store/objects/ (90 files: 90 added)"}},
		{"a deep folder folds, not the one above it", slices.Concat(many("src/app/pages/", "added", 25), []Change{{Path: "src/app/main.go", Change: "modified"}, {Path: "src/go.mod", Change: "modified"}}), 20, false,
			[]string{"src/app/main.go (modified)", "src/app/pages/ (25 files: 25 added)", "src/go.mod (modified)"}},
		{"of two equal sizes the deeper folds first", slices.Concat(many("cache/x/", "added", 900), many("src/p0/", "modified", 5), many("src/p1/", "modified", 5), many("src/p2/", "modified", 5), many("src/p3/", "modified", 5), many("src/p4/", "modified", 5)), 20, false,
			[]string{"cache/x/ (900 files: 900 added)", "src/p0/ (5 files: 5 modified)", "src/p1/ (5 files: 5 modified)", "src/p2/ (5 files: 5 modified)", "src/p3/ (5 files: 5 modified)", "src/p4/ (5 files: 5 modified)"}},
		{"folders of one size fold together", slices.Concat(many("a/", "added", 3), many("b/", "added", 3)), 5, false,
			[]string{"a/ (3 files: 3 added)", "b/ (3 files: 3 added)"}},
		{"what still does not fit is counted, and the largest stay", slices.Concat([]Change{{Path: "a.go", Change: "deleted"}, {Path: "b/x.go", Change: "added"}}, many("c/", "modified", 4), many("d/", "modified", 2)), 2, false,
			[]string{"c/ (4 files: 4 modified)", "d/ (2 files: 2 modified)", "2 more files: 1 added, 1 deleted: a.go"}},
		{"a list that is not whole says at least", many("c/", "modified", 4), 2, true,
			[]string{"c/ (at least 4 files: 4 modified)"}},
		{"a file that became a folder", []Change{{Path: "a", Change: "deleted"}, {Path: "a/b", Change: "added"}, {Path: "a/c", Change: "added"}}, 2, false,
			[]string{"a (deleted)", "a/ (2 files: 2 added)"}},
		{"no kind of change", many("c/", "", 4), 2, false, []string{"c/ (4 files)"}},
	} {
		if got := foldText(c.files, c.room, !c.part); !slices.Equal(got, c.want) {
			t.Errorf("%s:\n%s\nwant\n%s", c.name, strings.Join(got, "\n"), strings.Join(c.want, "\n"))
		}
	}
}

// Whatever the list: the lines fit, every file is counted once with its kind,
// the order it came in does not matter once it folds, and Fold leaves the
// list as it was.
func TestFoldCountsEveryFile(t *testing.T) {
	t.Parallel()
	rnd := rand.New(rand.NewSource(1))
	kinds := []string{"added", "modified", "deleted"}
	for range 500 {
		var files []Change
		want := map[string]int{}
		var gone []string
		for i := range 1 + rnd.Intn(120) {
			p := ""
			for range rnd.Intn(4) {
				p += string(rune('a'+rnd.Intn(5))) + "/"
			}
			f := Change{Path: fmt.Sprintf("%sf%d", p, i), Change: kinds[rnd.Intn(3)]}
			files = append(files, f)
			want[f.Change]++
			if f.Change == "deleted" {
				gone = append(gone, f.Path)
			}
		}
		room := 1 + rnd.Intn(20)
		before := slices.Clone(files)
		lines, rest := Fold(files, room, true)
		if !reflect.DeepEqual(files, before) {
			t.Fatal("Fold changed its list")
		}
		if len(lines) > room {
			t.Fatalf("%d lines for a room of %d", len(lines), room)
		}
		got, n := map[string]int{}, 0
		var named []string
		for _, l := range append(slices.Clone(lines), rest) {
			n += l.Files
			for c, k := range l.Changes {
				got[c] += k
			}
			named = append(named, l.Deleted...)
		}
		slices.Sort(named)
		slices.Sort(gone)
		if n != len(files) || !reflect.DeepEqual(got, want) || !slices.Equal(named, gone) {
			t.Fatalf("%d files %v counted as %d %v", len(files), want, n, got)
		}
		if len(files) > room {
			rnd.Shuffle(len(files), func(i, j int) { files[i], files[j] = files[j], files[i] })
			if again, r := Fold(files, room, true); !reflect.DeepEqual(again, lines) || !reflect.DeepEqual(r, rest) {
				t.Fatal("another order gave other lines")
			}
		}
	}
}

// BenchmarkFoldDeep folds 1000 files under a folder 2000 levels down.
func BenchmarkFoldDeep(b *testing.B) {
	files := many(strings.Repeat("a/", 2000), "added", 1000)
	for b.Loop() {
		Fold(files, 20, true)
	}
}
