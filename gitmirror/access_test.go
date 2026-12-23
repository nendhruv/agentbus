package gitmirror

import (
	"errors"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

// hand is a clock a test moves, with its timers.
type hand struct {
	mu     sync.Mutex
	t      time.Time
	timers map[int]timer
	set    int // timers set so far
}

type timer struct {
	at time.Time
	f  func()
}

func newHand() *hand { return &hand{t: still(), timers: map[int]timer{}} }

func (h *hand) now() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.t }

func (h *hand) after(d time.Duration, f func()) func() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.set++
	n := h.set
	h.timers[n] = timer{h.t.Add(d), f}
	return func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		_, there := h.timers[n]
		delete(h.timers, n)
		return there
	}
}

// on moves the clock and runs the timers that are due.
func (h *hand) on(d time.Duration) {
	h.mu.Lock()
	h.t = h.t.Add(d)
	var due []func()
	for n, t := range h.timers {
		if !t.at.After(h.t) {
			due = append(due, t.f)
			delete(h.timers, n)
		}
	}
	h.mu.Unlock()
	for _, f := range due {
		f()
	}
}

func (h *hand) sets() int { h.mu.Lock(); defer h.mu.Unlock(); return h.set }

func (h *hand) armed() int { h.mu.Lock(); defer h.mu.Unlock(); return len(h.timers) }

// never is a timer that never runs.
func never(time.Duration, func()) func() bool { return func() bool { return true } }

// One owner (access.go): the remote's client, a mirror's files and the
// mirrors' folder are used only in the functions named here. A new use
// fails, and so does a name here that uses it no longer.
func TestOneOwnerOfTheRemoteAndTheMirror(t *testing.T) {
	want := map[string][]string{
		// The remote: its client, a git client of it, any HTTP of Go's own.
		"git.NewRemote":         {"visit.ask"},
		"http.DefaultTransport": {"visit.ask"},
		".Client":               {"visit.ask", "Mirrors.Serve"}, // Serve: is there one
		".remote":               {"visit.ask", "visit.may", "visit.moveIn", "visit.stands"},
		// A mirror's files: read through open, written by a fetch.
		"openRepo":   {"Mirrors.storage", "visit.files"},
		"chroot.New": {"disk.Chroot", "guarded.Chroot", "visit.files"},
		".files":     {"visit.fetchRef", "visit.open", "visit.refresh"},
		".storage":   {"Mirrors.fresh", "staging.open"},
		// What asks for leave: both ways a push reads the mirror, too.
		".may": {"staging.open", "visit.confirm", "visit.open", "visit.stage"},
		// go-git's storage, with refs of its own.
		"filesystem.NewStorageWithOptions": {"openRepo"},
		"filesystem.NewStorage":            nil,
		// The folder itself: whole folders made, moved, counted and removed.
		".fs": {"Mirrors.Forget", "Mirrors.count", "Mirrors.exists", "Mirrors.fresh", "Mirrors.remove", "Mirrors.storage", "Mirrors.tidy",
			"guarded.Capabilities", "guarded.Join", "guarded.Lstat", "guarded.MkdirAll", "guarded.Open", "guarded.OpenFile", "guarded.ReadDir",
			"guarded.Readlink", "guarded.Remove", "guarded.Rename", "guarded.Root", "guarded.Stat", "guarded.Symlink", "guarded.TempFile",
			"repo.refs", "repo.replace", "repo.startOver", // a repository's own folder, as openRepo was given it
			"staging.drop", "visit.make", "visit.moveIn", "visit.stage"},
	}
	got := map[string]map[string]bool{}
	for name := range want {
		got[name] = map[string]bool{}
	}
	for file, decls := range productFuncs(t) {
		for _, d := range decls {
			ast.Inspect(d, func(n ast.Node) bool {
				var names []string
				switch n := n.(type) {
				case *ast.SelectorExpr:
					x, ok := n.X.(*ast.Ident)
					if !ok || x.Name != "http" { // http.Client is a type
						names = append(names, "."+n.Sel.Name)
					}
					if ok {
						names = append(names, x.Name+"."+n.Sel.Name)
						if x.Name == "http" && slices.Contains([]string{"Get", "Post", "Head", "PostForm", "DefaultClient"}, n.Sel.Name) {
							t.Errorf("%s: %s uses http.%s: ask is the one way to the remote", file, funcName(d), n.Sel.Name)
						}
					}
				case *ast.CompositeLit:
					if s, ok := n.Type.(*ast.SelectorExpr); ok && (s.Sel.Name == "Client" || s.Sel.Name == "Transport") {
						t.Errorf("%s: %s makes an HTTP client of its own: ask is the one way to the remote", file, funcName(d))
					}
				case *ast.CallExpr:
					if x, ok := n.Fun.(*ast.Ident); ok {
						names = append(names, x.Name)
					}
				}
				for _, name := range names {
					if in, ok := got[name]; ok {
						in[funcName(d)] = true
					}
				}
				return true
			})
		}
	}
	for name, in := range got {
		if have := slices.Sorted(maps.Keys(in)); !slices.Equal(have, slices.Sorted(slices.Values(want[name]))) {
			t.Errorf("%s is used in %q, want %q", name, have, want[name])
		}
	}
}

// productFuncs are the package's functions, by file, tests left out.
func productFuncs(t *testing.T) map[string][]*ast.FuncDecl {
	t.Helper()
	es, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]*ast.FuncDecl{}
	for _, e := range es {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(gotoken.NewFileSet(), e.Name(), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if d, ok := d.(*ast.FuncDecl); ok {
				out[e.Name()] = append(out[e.Name()], d)
			}
		}
	}
	return out
}

func funcName(d *ast.FuncDecl) string {
	if d.Recv == nil {
		return d.Name.Name
	}
	typ := d.Recv.List[0].Type
	if s, ok := typ.(*ast.StarExpr); ok {
		typ = s.X
	}
	return typ.(*ast.Ident).Name + "." + d.Name.Name
}

// No path of go-git's writes a ref around refs.go: every method of its
// storage that takes or gives a ref, or is named for refs, is one repo has
// of its own. A go-git that brings another fails here, before it writes a
// file per ref. The reflog's are named: they write logs, never a ref.
func TestEveryRefMethodIsOurs(t *testing.T) {
	ours := map[string]bool{}
	for _, d := range productFuncs(t)["refs.go"] {
		if name, ok := strings.CutPrefix(funcName(d), "repo."); ok {
			ours[name] = true
		}
	}
	reflog := []string{"Reflog", "AppendReflog", "DeleteReflog"}
	ref, name := reflect.TypeFor[*plumbing.Reference](), reflect.TypeFor[plumbing.ReferenceName]()
	theirs := reflect.TypeFor[*filesystem.Storage]()
	seen := 0
	for i := range theirs.NumMethod() {
		m := theirs.Method(i)
		about := strings.Contains(m.Name, "Ref")
		for j := range m.Type.NumIn() {
			about = about || m.Type.In(j) == ref || m.Type.In(j) == name
		}
		for j := range m.Type.NumOut() {
			about = about || m.Type.Out(j) == ref
		}
		if !about || slices.Contains(reflog, m.Name) {
			continue
		}
		seen++
		if !ours[m.Name] {
			t.Errorf("go-git's storage has %s, which refs.go does not: it may write refs as files of their own", m.Name)
		}
	}
	if seen < 7 {
		t.Fatalf("only %d methods about refs seen in go-git's storage", seen)
	}
}

type tripper func(*http.Request) (*http.Response, error)

func (f tripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

// Only waiting for the remote counts as its silence: a large push the
// remote takes slowly, one AgentBus is slow to make, and an answer read
// slowly by whoever AgentBus hands it to, are none of them ended, though
// hours pass.
func TestOnlyTheRemotesSilenceCounts(t *testing.T) {
	h := newHand()
	almost := SilentFor - time.Second
	parts := 0
	body := readFunc(func(p []byte) (int, error) {
		h.on(time.Hour) // AgentBus makes the next part
		if parts++; parts > 3 {
			return 0, io.EOF
		}
		return copy(p, "part"), nil
	})
	a := &answers{after: h.after, base: tripper(func(r *http.Request) (*http.Response, error) {
		p := make([]byte, 8)
		for {
			_, err := r.Body.Read(p)
			h.on(almost) // the remote takes it
			if r.Context().Err() != nil {
				return nil, r.Context().Err()
			}
			if err != nil {
				break
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(readFunc(func(p []byte) (int, error) {
			h.on(almost) // the remote's next part comes
			return copy(p, "x"), r.Context().Err()
		}))}, nil
	})}
	resp, err := a.RoundTrip(httptest.NewRequest("POST", "http://remote/", body))
	if err != nil || a.silent.Load() {
		t.Fatalf("a slow upload was ended: %v", err)
	}
	for range 3 {
		if _, err := resp.Body.Read(make([]byte, 1)); err != nil || a.silent.Load() {
			t.Fatalf("a slow reader was taken for a silent remote: %v", err)
		}
		h.on(time.Hour) // the reader uses it
	}
	resp.Body.Close()
	if n := h.armed(); n != 0 {
		t.Errorf("%d timers left", n)
	}
}

// A remote that stops taking what is sent to it is silent too.
func TestRemoteThatStopsTakingIsSilent(t *testing.T) {
	h := newHand()
	a := &answers{after: h.after, base: tripper(func(r *http.Request) (*http.Response, error) {
		_, _ = r.Body.Read(make([]byte, 1))
		h.on(SilentFor)
		return nil, r.Context().Err()
	})}
	_, err := a.RoundTrip(httptest.NewRequest("POST", "http://remote/", strings.NewReader("a pack")))
	if err == nil || !a.silent.Load() || a.refusal(t.Context()) != whySilent {
		t.Fatalf("not ended: %v, %q", err, a.refusal(t.Context()))
	}
}

// A box that takes what is written to it slowly, or sends its push slowly,
// is not a silent one; one that does neither for SilentFor is let go.
func TestOnlyAStalledBoxIsLetGo(t *testing.T) {
	h := newHand()
	m := &Mirrors{after: h.after}
	step := SilentFor - time.Second
	b := m.boxSide(httptest.NewRecorder())
	c := &counter{w: slowWriter{httptest.NewRecorder(), func() { h.on(step) }}, b: b}
	from := fromBox{readFunc(func(p []byte) (int, error) { h.on(step); return len(p), nil }), b}
	for range 4 {
		_, _ = c.Write([]byte("part"))
		h.on(time.Hour) // AgentBus makes the next part, or asks the remote
		_, _ = from.Read(make([]byte, 4))
		h.on(time.Hour)
	}
	if b.silent.Load() || h.armed() != 0 {
		t.Fatalf("a slow box was let go: %v, %d timers left", b.silent.Load(), h.armed())
	}
	step = SilentFor
	_, _ = from.Read(make([]byte, 4))
	if !b.silent.Load() {
		t.Error("a box that sends nothing is kept")
	}
	b.silent.Store(false)
	_, _ = c.Write([]byte("part"))
	if !b.silent.Load() {
		t.Error("a box that takes nothing is kept")
	}
}

type slowWriter struct {
	http.ResponseWriter
	do func()
}

func (s slowWriter) Write(p []byte) (int, error) { s.do(); return s.ResponseWriter.Write(p) }

// The words for a visit's own failures.
func TestWordsOfAVisit(t *testing.T) {
	for err, want := range map[error]string{errGone: whyGone, errSecret: whySecret, errNoMirror: whyNoMirror, errFull: whyFull,
		errNotRecorded: whyNotRecorded, errWaited: whyWaited, errors.New("open /srv/control: denied"): whyMirror} {
		if got := wordsOf(err); got != want {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
}
