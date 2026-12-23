package workspace

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// FoldLine is one line of a folded list of changed files: a file, a folder
// with several changed files in it, or the rest of the list.
type FoldLine struct {
	// Path is the file's path, or the folder's with a slash at its end.
	// Empty for the rest of a list.
	Path string
	// Files is how many changed files the line stands for: 1 for a file.
	Files int
	// Changes is how many of them changed in each way ("added", "modified",
	// "deleted"), those with a known one.
	Changes map[string]int
	// Deleted is the paths of the deleted ones.
	Deleted []string
	// AtLeast: the list was not every change, so a folder may hold more.
	AtLeast bool
}

// Fold makes a list of changed files short enough to read: a list of at most
// room files stays as it is, and in a longer one the folders with the most
// entries (files and folders directly in them) become one line each, the
// deepest first among equals, only as many as it takes to fit in room lines.
// If every folder is folded and it still does not fit, the lines that stand
// for the most files stay and rest counts the others.
//
// Folders with the same number of entries at the same depth fold together,
// so the same files always give the same lines. rest.Files is 0 when nothing
// is left over.
//
// It is for text a person or an agent reads: the record and the API's lists
// are never folded. whole says files is every change.
func Fold(files []Change, room int, whole bool) (lines []FoldLine, rest FoldLine) {
	if len(files) <= room {
		for _, f := range files {
			lines = append(lines, foldLine(f.Path, []Change{f}, whole))
		}
		return lines, FoldLine{}
	}
	// By path, so all of a folder's files are together.
	files = slices.Clone(files)
	slices.SortStableFunc(files, func(a, b Change) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Change, b.Change))
	})
	root := foldTree(files)
	// The fewest sizes that make it fit, from the first to fold.
	sizes := root.sizes(nil)
	slices.SortFunc(sizes, foldSize.compare)
	sizes = slices.Compact(sizes)
	n := sort.Search(len(sizes), func(i int) bool { return root.count(sizes[:i]) <= room })
	sizes = sizes[:n]
	lines = root.lines(nil, sizes, whole)
	if len(lines) <= room {
		return lines, FoldLine{}
	}
	most := slices.Clone(lines)
	slices.SortStableFunc(most, func(a, b FoldLine) int { return b.Files - a.Files })
	stay := map[string]bool{}
	for _, l := range most[:room] {
		stay[l.Path] = true
	}
	kept := lines[:0:0]
	rest = FoldLine{Changes: map[string]int{}, AtLeast: !whole}
	for _, l := range lines {
		if stay[l.Path] && len(kept) < room {
			kept = append(kept, l)
			continue
		}
		rest.Files += l.Files
		for c, n := range l.Changes {
			rest.Changes[c] += n
		}
		rest.Deleted = append(rest.Deleted, l.Deleted...)
	}
	return kept, rest
}

// foldNode is a folder of a changed list, or a file (no entries).
type foldNode struct {
	path    string   // a folder's ends with a slash; the root's is empty
	depth   int      // 0 for the root
	files   []Change // the changed files in it, at any depth
	entries []*foldNode
}

// foldTree is the folders of files, which are sorted by path.
func foldTree(files []Change) *foldNode {
	root := &foldNode{files: files}
	root.split()
	return root
}

func (n *foldNode) split() {
	for i := 0; i < len(n.files); {
		p := n.files[i].Path
		end := i + 1
		slash := strings.IndexByte(p[len(n.path):], '/')
		if slash < 0 {
			n.entries = append(n.entries, &foldNode{path: p, depth: n.depth + 1, files: n.files[i:end]})
			i = end
			continue
		}
		dir := p[:len(n.path)+slash+1]
		// All of n's files start with n's path, so only the name after it is
		// compared: a deep folder would else compare its long path each time.
		name := dir[len(n.path):]
		for end < len(n.files) && strings.HasPrefix(n.files[end].Path[len(n.path):], name) {
			end++
		}
		d := &foldNode{path: dir, depth: n.depth + 1, files: n.files[i:end]}
		d.split()
		n.entries = append(n.entries, d)
		i = end
	}
}

// foldSize is what decides when a folder folds: how many entries it has, then
// how deep it is.
type foldSize struct{ entries, depth int }

// compare puts the size that folds first first.
func (a foldSize) compare(b foldSize) int {
	return cmp.Or(b.entries-a.entries, b.depth-a.depth)
}

// sizes appends the size of each folder in n that can fold to to: not the
// root, which has no name to fold to, nor a folder with one entry, which
// saves no line.
func (n *foldNode) sizes(to []foldSize) []foldSize {
	if n.path != "" && len(n.entries) > 1 {
		to = append(to, foldSize{len(n.entries), n.depth})
	}
	for _, e := range n.entries {
		to = e.sizes(to)
	}
	return to
}

// folded says n is one line when the folders of these sizes, the first to
// fold, are folded: a file always is.
func (n *foldNode) folded(sizes []foldSize) bool {
	if len(n.entries) == 0 {
		return true
	}
	return n.path != "" && len(n.entries) > 1 && len(sizes) > 0 &&
		foldSize{len(n.entries), n.depth}.compare(sizes[len(sizes)-1]) <= 0
}

// count is how many lines n takes.
func (n *foldNode) count(sizes []foldSize) int {
	if n.folded(sizes) {
		return 1
	}
	c := 0
	for _, e := range n.entries {
		c += e.count(sizes)
	}
	return c
}

// lines appends n's lines to to.
func (n *foldNode) lines(to []FoldLine, sizes []foldSize, whole bool) []FoldLine {
	if n.folded(sizes) {
		return append(to, foldLine(n.path, n.files, whole))
	}
	for _, e := range n.entries {
		to = e.lines(to, sizes, whole)
	}
	return to
}

func foldLine(path string, files []Change, whole bool) FoldLine {
	l := FoldLine{Path: path, Files: len(files), Changes: map[string]int{}, AtLeast: !whole}
	for _, f := range files {
		if f.Change != "" {
			l.Changes[f.Change]++
		}
		if f.Change == "deleted" {
			l.Deleted = append(l.Deleted, f.Path)
		}
	}
	return l
}

// foldNamed is the most deleted files a line names. More are only counted.
const foldNamed = 3

// Text is the line in words: "a.go (modified)" for a file, and for a folder
// "api/ (39 files: 8 added, 30 modified, 1 deleted: api/old.go)". show makes
// a path or a kind of change safe to print.
func (l FoldLine) Text(show func(string) string) string {
	kinds := make([]string, 0, len(l.Changes))
	for c := range l.Changes {
		kinds = append(kinds, c)
	}
	// Deleted is last, as its files are named after it.
	slices.SortFunc(kinds, func(a, b string) int {
		if (a == "deleted") != (b == "deleted") {
			if a == "deleted" {
				return 1
			}
			return -1
		}
		return strings.Compare(a, b)
	})
	if l.Path != "" && !strings.HasSuffix(l.Path, "/") {
		if len(kinds) == 0 {
			return show(l.Path)
		}
		return show(l.Path) + " (" + show(kinds[0]) + ")"
	}
	var b strings.Builder
	if l.AtLeast {
		b.WriteString("at least ")
	}
	fmt.Fprintf(&b, "%d", l.Files)
	if l.Path == "" {
		b.WriteString(" more")
	}
	b.WriteString(" file")
	if l.Files != 1 {
		b.WriteString("s")
	}
	for i, c := range kinds {
		sep := ", "
		if i == 0 {
			sep = ": "
		}
		fmt.Fprintf(&b, "%s%d %s", sep, l.Changes[c], show(c))
	}
	if n := len(l.Deleted); n > 0 && n <= foldNamed {
		for i, p := range l.Deleted {
			sep := ", "
			if i == 0 {
				sep = ": "
			}
			b.WriteString(sep + show(p))
		}
	}
	if l.Path == "" {
		return b.String()
	}
	return show(l.Path) + " (" + b.String() + ")"
}
