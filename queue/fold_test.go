package queue

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/staysup/agentbus/workspace"
)

func changed(dir, change string, n int) []workspace.Change {
	out := make([]workspace.Change, n)
	for i := range out {
		out[i] = workspace.Change{Path: fmt.Sprintf("%sf%03d.go", dir, i), Change: change}
	}
	return out
}

func resultWith(c *workspace.Changes) string {
	p := ResultPrompt(Job{Kind: KindTurn, Turn: "t_1", State: Finished, Result: json.RawMessage(`{"session":"s"}`)}, c, "", 0, nil)
	_, list, _ := strings.Cut(p, "Changed files: ")
	return list
}

// A delivered result lists up to MaxResultFiles files one by one, as it
// always did, and folds a longer list, saying where every file is.
func TestResultPromptFoldsALongList(t *testing.T) {
	short := changed("web/", "added", MaxResultFiles)
	want := fmt.Sprintf("%d\n", MaxResultFiles)
	for _, f := range short {
		want += "- " + f.Path + " (added)\n"
	}
	if got := resultWith(&workspace.Changes{Files: short, Count: len(short)}); got != want {
		t.Errorf("a short list:\n%s\nwant\n%s", got, want)
	}
	if got := resultWith(&workspace.Changes{Files: short, Count: 900, Truncated: true}); got != strings.Replace(want, "20\n", "900\n", 1)+"- (more; the list stops here)\n" {
		t.Errorf("a short list that was cut:\n%s", got)
	}

	long := append(changed("web/", "modified", 300), workspace.Change{Path: "web/z.go", Change: "deleted"}, workspace.Change{Path: "a.md", Change: "added"})
	const head = "(folders with many are one line; GET /api/v0/turns/t_1/changes lists each file)\n- a.md (added)\n"
	if got, want := resultWith(&workspace.Changes{Files: long, Count: len(long)}),
		"302 "+head+"- web/ (301 files: 300 modified, 1 deleted: web/z.go)\n"; got != want {
		t.Errorf("a long list:\n%s\nwant\n%s", got, want)
	}
	if got, want := resultWith(&workspace.Changes{Files: long, Count: 2000, Truncated: true}),
		"2000 "+strings.Replace(head, "each file", "the first 302 files", 1)+"- web/ (at least 301 files: 300 modified, 1 deleted: web/z.go)\n- (more; the list stops here)\n"; got != want {
		t.Errorf("a long list that was cut:\n%s\nwant\n%s", got, want)
	}
}

// What does not fit once every folder is folded is counted on a last line, so
// a deleted file is never dropped without a word; and a path with a newline,
// or a long one, stays on its line.
func TestResultPromptCountsTheRest(t *testing.T) {
	gone := changed("", "deleted", MaxResultFiles+10)
	got := strings.Split(strings.TrimSpace(resultWith(&workspace.Changes{Files: gone, Count: len(gone)})), "\n")
	if len(got) != MaxResultFiles+2 || got[1] != "- f000.go (deleted)" || got[len(got)-1] != "- 10 more files: 10 deleted" {
		t.Errorf("the rest of a list:\n%s", strings.Join(got, "\n"))
	}

	odd := append(changed("a\nb/", "added", 30), workspace.Change{Path: "a\nb/" + strings.Repeat("x", 2*MaxResultLine), Change: "deleted"})
	got = strings.Split(strings.TrimSpace(resultWith(&workspace.Changes{Files: odd, Count: len(odd)})), "\n")
	if len(got) != 2 || !strings.HasPrefix(got[1], "- a b/ (31 files: 30 added, 1 deleted: a b/xxx") || len(got[1]) > MaxResultLine+100 {
		t.Errorf("odd paths:\n%s", strings.Join(got, "\n"))
	}
}

// The note of a moved folder folds its files the same way, under the name
// the turn's copy has for the folder.
func TestFolderMovedTextFolds(t *testing.T) {
	const ask = " Call update_files when you are ready, to take the changes into your files."
	files := []string{"a.md"}
	for _, f := range changed("web/", "", 30) {
		files = append(files, f.Path)
	}
	for _, c := range []struct {
		m    folderMove
		want string
	}{
		{folderMove{files: files, count: 31, exact: true}, "Your folder one changed: 31 files (one/a.md, one/web/ (30 files))." + ask},
		{folderMove{files: files, count: 90, exact: true}, "Your folder one changed: 90 files (one/a.md, one/web/ (at least 30 files), ...)." + ask},
		{folderMove{files: []string{"a", "b", "c", "d"}, count: 4, exact: true}, "Your folder one changed: 4 files (one/a, one/b, one/c, ...)." + ask},
	} {
		if got := folderMovedText(workspace.Place{Ref: "fld_1", Name: "one"}, c.m); got != c.want {
			t.Errorf("got  %q\nwant %q", got, c.want)
		}
	}
}
