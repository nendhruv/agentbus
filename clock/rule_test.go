package clock

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The package functions product code may not name: each reads the machine's
// clock or waits on it outside this package.
var timeCalls = map[string][]string{
	"time":    {"Now", "Since", "Until", "After", "AfterFunc", "NewTimer", "NewTicker", "Tick", "Sleep"},
	"context": {"WithTimeout", "WithDeadline", "WithTimeoutCause", "WithDeadlineCause"},
}

// The methods product code may not call on any value: a deadline on a
// connection fails a read that was only slow.
var deadlineMethods = []string{"SetDeadline", "SetReadDeadline", "SetWriteDeadline"}

// The timers a Node file may not start (wall/launch.mjs): checked by a
// match on its text, as Go's parser cannot read it.
var nodeTimers = regexp.MustCompile(`\b(setTimeout|setInterval|Date\.now|performance\.now)\s*\(`)

// clockAllowed counts, per file, the calls above it still makes, with the
// reason (the verdicts of the time-limits design). The list only shrinks: a
// file with more calls fails, and a file with fewer fails until its count
// here is lowered or its entry removed. It started at 214 calls in 81 files
// (121 limits, paces and deadlines, 93 plain time.Now reads).
var clockAllowed = map[string]int{
	// The one read of the machine's clock, and the one timer handed in.
	"clock/clock.go": 2,
	// Default clocks handed in where none is given: a test hands its own.
	"agents/agents.go":       1,
	"credentials/secrets.go": 3, // the Sender's idle limit; its dial and TLS-handshake limits: a transport's setup limit is Go's, runs detached from the request, and cannot take the handed-in clock
	"folders/folders.go":     1,
	"logfile/logfile.go":     1,
	"models/models.go":       1,
	"queue/queue.go":         3, // its default clock; the SQLite lock wait (busy_timeout, a guess: a retry where a transaction begins)
	"settings/db.go":         3, // its default clock; the SQLite lock wait (guess); the poll for changes (a pace)
	"runner/await.go":        1, // its default clock: the pace between tries of a wait for control (Runner.clock is a test's)
	"queue/ranon.go":         1, // the SQLite lock wait (busy_timeout, guess)
	"store/compact.go":       1, // the SQLite lock wait (busy_timeout, guess)
	// Times stamped on events, files and names: what the record says, no span.
	"jobs/login.go":              1,
	"jobs/outcome.go":            2,
	"jobs/parts.go":              1, // a part's age, PartsMaxAge (real)
	"isolation/checkpoints.go":   2, // a checkpoint's time; a temp file's name
	"isolation/copy.go":          3, // when a copy began, against files' change times
	"isolation/gitupdate.go":     1, // a temp name
	"isolation/isolation.go":     1, // the copy's time
	"isolation/nested.go":        1, // when a snapshot was taken, against change times
	"isolation/overlay_linux.go": 1, // when a snapshot was taken, against change times
	"isolation/snapshot.go":      2, // the racy window's floor; when a snapshot was taken
	"workspace/workspace.go":     3, // when a snapshot was taken, against change times
	"connector/connector.go":     2, // when a check began, against change times; a stage's name
	"store/calls.go":             1,
	"store/consumer.go":          3, // two row times; the wait for new events (a pace)
	"store/workspace.go":         1,
	"cmd/agentbus/record.go":     3,  // a receipt's time; the lock wait's pause (a pace, twice)
	"cmd/agentbus/requestlog.go": 2,  // a refused body's read deadline (real: Go's server owns it)
	"blobs/blobs.go":             5,  // a touch's age; a temp name; the sweep's now; blob ages (real, clock)
	"store/store.go":             7,  // the open's lock retry and its 1 s limit; busy_timeout (3, guess); row times
	"jobs/finisher.go":           3,  // the finisher's pace; event times
	"jobs/jobs.go":               4,  // event times; the take's long poll, 30 s (real) and its lease tick (a pace)
	"jobs/blobs.go":              2,  // a pack's write deadline (real)
	"jobs/sweep.go":              1,  // the sweep's pace
	"proctag/proctag.go":         2,  // its default clock and pause
	"runner/caps.go":             6,  // plan read times; the report's pace; when a report was sent
	"runner/outbox.go":           3,  // when an entry opened; the drain's pace; outbox age 7 d (real)
	"runner/record.go":           1,  // the live report's pace
	"runner/runner.go":           12, // the long-poll client, jobs.MaxWait + 15 s (a guess), the one client of every call; a lease renewal's limit, a third of the lease (real); retry times; heartbeat pace; turn time limit and stop graces (real)
	"runner/notes.go":            1,  // the ask wait (real)
	"runner/turnupdate.go":       1,  // the ask wait, 2 s (real)
	"run/command.go":             3,  // the command's time limit; the wait for its output until its end's deadline (real)
	"run/proctree.go":            4,  // the process poll (a pace); every end's deadline and the wait for it (real)
	"run/ending.go":              4,  // the wait for an end's deadline, and for its listings after it (real)
	"run/tagsweep.go":            3,  // whether that deadline has come (real); the poll meanwhile and a failed listing's next try (paces)
	"run/run.go":                 3,  // its default clock; the done and output graces (real)
	"run/keychain_darwin.go":     1,  // a call to the keychain (real)
	// A limit on an answer from another process: the runner's parent (real).
	"cmd/agentbus/userns_linux.go": 1,
	// Waits in control's API: folder, fork and diff waits (likely guesses), polls.
	"gitmirror/access.go":  2, // a silent box's connection, ended by the handed-in timer (net.Conn has no other way)
	"api/api.go":           4, // its default clock; a refused body's read deadline; the stream's ping (a pace)
	"api/changes.go":       1,
	"api/harnesses.go":     1,
	"api/homefiles.go":     1,
	"api/models.go":        1, // a call to the outside (real)
	"api/toolgate.go":      1, // a poll (a pace)
	"api/turndiff.go":      2,
	"api/workspacefork.go": 2,
	// The gateway: its default clock, a call's limit, a hold's wake, the relay's dial retry.
	"gateway/gateway.go": 5,
	"gateway/hold.go":    2,
	"gateway/relayed.go": 3,
	// Calls to the outside: models, login, remote settings, wall probe, git diff (real).
	"harness/probe.go":          1,
	"isolation/unified.go":      1,
	"settings/remote.go":        2,
	"wall/tools.go":             1,
	"wall/wall.go":              1,
	"workspace/gitdiff.go":      1,
	"cmd/agentbus/keymodels.go": 1,
	"cmd/agentbus/login.go":     3, // the login's client and poll; how long a stopped join waits to withdraw its request (real)
	// Server header and read limits: Go's server owns the timer (real, for good), and netjail's dial.
	"cmd/abgateway/main.go":    1,
	"cmd/agentbus/opensock.go": 5, // the socket server's limits; its probe and client
	"netjail/netjail.go":       5,
	// The command: settle waits (guess), count at stop (real), service paces, the test-clock skew.
	"cmd/agentbus/main.go":       14,
	"cmd/agentbus/builtin.go":    4,
	"cmd/agentbus/folderside.go": 1, // the folder sweep's pace
	"cmd/agentbus/signin.go":     1, // how long a sign-in page is kept
	"cmd/agentbus/wallsay.go":    1, // a runner seen within RunnerFresh (real)
	// Only tests import these: testwait's own wait, a child's stack dump.
	"testwait/testwait.go":   7,
	"testchild/testchild.go": 1,
	// A dev tool that times turns; not shipped.
	"tools/bench/main.go": 16,
	// A dev tool's one fetch limit (its client's Timeout), so a stalled
	// download ends; not shipped.
	"tools/pricecheck/main.go": 1,
	// Node: two timers in the wall's launcher, checked by text.
	"wall/launch.mjs": 2,
}

// TestProductLimitsUseTheClock holds every non-test file in the module to the
// rule in the package comment. A file may make the calls clockAllowed counts
// for it, no more; a file that makes fewer fails until its count is lowered.
func TestProductLimitsUseTheClock(t *testing.T) {
	found := map[string][]string{}
	root := moduleRoot(t)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			// What Go's own tools skip: _references, .git, testdata. The
			// cockpit's and the packages' built files are no source.
			if p != root && (strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		switch {
		case strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go"):
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			calls, err := clockCalls(rel, b)
			if err != nil {
				return err
			}
			if len(calls) > 0 {
				found[rel] = calls
			}
		case strings.HasSuffix(name, ".mjs") && !strings.Contains(rel, "/dist/"):
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if calls := nodeClockCalls(b); len(calls) > 0 {
				found[rel] = calls
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range judge(found, clockAllowed) {
		t.Error(e)
	}
}

// judge compares what each file does with what clockAllowed lets it do: a
// file over its count, or an entry over what its file does (the list only
// shrinks), is one error each, in file order.
func judge(found map[string][]string, allowed map[string]int) []string {
	var out []string
	files := map[string]bool{}
	for f := range found {
		files[f] = true
	}
	for f := range allowed {
		files[f] = true
	}
	var names []string
	for f := range files {
		names = append(names, f)
	}
	sort.Strings(names)
	for _, f := range names {
		calls, n := found[f], allowed[f]
		switch {
		case len(calls) > n:
			out = append(out, fmt.Sprintf("%s reads or waits on the clock outside package clock (%d calls, %d allowed): read it through clock, and end work only on a limit from the handed-in clock:\n\t%s",
				f, len(calls), n, strings.Join(calls, "\n\t")))
		case len(calls) < n:
			out = append(out, fmt.Sprintf("clockAllowed lets %s make %d clock calls and it makes %d: lower its count, the list only shrinks", f, n, len(calls)))
		}
	}
	return out
}

// clockCalls lists, as "line: call", what the Go file src (named name)
// does that the rule names: a time or context function of timeCalls, a
// deadline method, a Timeout-named field of a standard-library type set
// (in its composite literal, or by an assignment to it), and the text
// busy_timeout in any case, as SQLite reads its pragmas. Our own types'
// Timeout fields (a harness's StatusTimeout, run.Command's Timeout) are
// limits the code hands on, not timers: what reads them is checked.
func clockCalls(name string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	// The name each package of timeCalls is imported under in this file.
	names := map[string]string{}
	// The names the file's standard-library packages are imported under:
	// a type named through one is the standard library's.
	std := map[string]bool{}
	for _, im := range f.Imports {
		path, _ := strconv.Unquote(im.Path.Value)
		local := path[strings.LastIndex(path, "/")+1:]
		if im.Name != nil {
			local = im.Name.Name
		}
		if first, _, _ := strings.Cut(path, "/"); !strings.Contains(first, ".") {
			std[local] = true
		}
		if _, ok := timeCalls[path]; ok {
			names[local] = path
		}
	}
	stdType := func(e ast.Expr) bool {
		if s, ok := e.(*ast.StarExpr); ok {
			e = s.X
		}
		if s, ok := e.(*ast.SelectorExpr); ok {
			if id, ok := s.X.(*ast.Ident); ok {
				return std[id.Name]
			}
		}
		return false
	}
	// stdValue says whether e makes a value of a standard-library type: its
	// literal, a pointer to one, or new of one.
	stdValue := func(e ast.Expr) bool {
		if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
			e = u.X
		}
		switch e := e.(type) {
		case *ast.CompositeLit:
			return e.Type != nil && stdType(e.Type)
		case *ast.CallExpr:
			id, ok := e.Fun.(*ast.Ident)
			return ok && id.Name == "new" && len(e.Args) == 1 && stdType(e.Args[0])
		}
		return false
	}
	// The names (variables, parameters, fields) the file gives values of a
	// standard-library type, read without type checking: by name, so an
	// assignment c.Timeout = ... counts when c is one of them.
	held := map[string]bool{}
	last := func(e ast.Expr) string {
		switch e := e.(type) {
		case *ast.Ident:
			return e.Name
		case *ast.SelectorExpr:
			return e.Sel.Name
		}
		return ""
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Field:
			if stdType(n.Type) {
				for _, id := range n.Names {
					held[id.Name] = true
				}
			}
		case *ast.ValueSpec:
			for i, id := range n.Names {
				if (n.Type != nil && stdType(n.Type)) || (i < len(n.Values) && stdValue(n.Values[i])) {
					held[id.Name] = true
				}
			}
		case *ast.AssignStmt:
			if len(n.Lhs) == len(n.Rhs) {
				for i, l := range n.Lhs {
					// An index or a dereference names nothing to
					// hold: an empty name would match every later
					// Timeout set through one.
					if name := last(l); name != "" && stdValue(n.Rhs[i]) {
						held[name] = true
					}
				}
			}
		case *ast.KeyValueExpr:
			if k, ok := n.Key.(*ast.Ident); ok && stdValue(n.Value) {
				held[k.Name] = true
			}
		}
		return true
	})
	var out []string
	at := func(n ast.Node, what string) {
		out = append(out, strconv.Itoa(fset.Position(n.Pos()).Line)+": "+what)
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			// A call or a function value (Now: time.Now) alike.
			if id, ok := n.X.(*ast.Ident); ok {
				if path, ok := names[id.Name]; ok {
					for _, fn := range timeCalls[path] {
						if n.Sel.Name == fn {
							at(n, id.Name+"."+fn)
						}
					}
					return true
				}
			}
			for _, m := range deadlineMethods {
				if n.Sel.Name == m {
					at(n, "."+m)
				}
			}
		case *ast.CompositeLit:
			if n.Type == nil || !stdType(n.Type) {
				return true
			}
			for _, e := range n.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if k, ok := kv.Key.(*ast.Ident); ok && timeoutField(k.Name) {
						at(kv, k.Name+": in a literal")
					}
				}
			}
		case *ast.AssignStmt:
			for _, l := range n.Lhs {
				// On a value the file holds, or on a standard-library
				// package's own variable (http.DefaultClient).
				s, ok := l.(*ast.SelectorExpr)
				if !ok || !timeoutField(s.Sel.Name) {
					continue
				}
				if name := last(s.X); (name != "" && held[name]) || stdType(s.X) {
					at(s, "."+s.Sel.Name+" set")
				}
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING && strings.Contains(strings.ToLower(n.Value), "busy_timeout") {
				at(n, "busy_timeout")
			}
		}
		return true
	})
	return out, nil
}

// nodeClockCalls lists, as "line: call", the timers a Node file starts.
func nodeClockCalls(src []byte) []string {
	var out []string
	for i, line := range strings.Split(string(src), "\n") {
		for _, m := range nodeTimers.FindAllStringSubmatch(line, -1) {
			out = append(out, strconv.Itoa(i+1)+": "+m[1])
		}
	}
	return out
}

// timeoutField says whether a field named name is a time limit the rule
// names: one ending in Timeout (Timeout, ReadHeaderTimeout,
// IdleConnTimeout), in a literal and in an assignment alike.
func timeoutField(name string) bool { return strings.HasSuffix(name, "Timeout") }

// moduleRoot is the folder holding go.mod, above this package.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatal("no go.mod above the test")
		}
		dir = up
	}
}

// The check itself must see each shape the rule names, under any import
// name, and nothing else: a time.Time's own After, a Duration, a Timeout
// read (not set), our own types' Timeout fields (set in a literal or by an
// assignment) are no clock calls. A Timeout set on a standard-library value
// is one, in its literal or by an assignment to a variable, parameter or
// field of that type, or to a standard-library package's own variable
// (http.DefaultClient). A standard-library value stored through an index or
// a dereference marks no name, so a later Timeout set through an index or a
// call (cfgs[0], getCfg()) is not one (Agy's review 2026-12-21: such a store
// marked the empty name, and every such set was flagged). A literal and an
// assignment name a limit the same way: a field ending in Timeout.
func TestProductLimitsUseTheClockSeesACall(t *testing.T) {
	src := `package p

import (
	ctx "context"
	"net/http"
	"time"

	"example.com/m/run"
)

var now = time.Now

type holder struct{ srv *http.Server }

func f(c net.Conn, t time.Time, cfg Config, hc *http.Client, h holder) {
	time.Sleep(time.Second)
	<-time.After(time.Second)
	_, cancel := ctx.WithTimeout(ctx.Background(), time.Second)
	c.SetDeadline(t)
	_ = &http.Client{Timeout: time.Second}
	_ = http.Server{ReadHeaderTimeout: time.Second}
	db.Exec("PRAGMA busy_timeout = 5000")
	db.Exec("PRAGMA Busy_Timeout = 5000")
	_ = t.After(t)
	_ = cfg.Timeout
	_ = time.Duration(5) * time.Second
	_ = Info{StatusTimeout: time.Second}
	_ = run.Command{Timeout: time.Second}
	cfg.Timeout = time.Second
	cl := &http.Client{}
	cl.Timeout = time.Second
	hc.Timeout = time.Second
	h.srv.WriteTimeout = time.Second
	var s http.Server
	s.ReadTimeout = time.Second
	clients := map[string]*http.Client{}
	clients["a"] = &http.Client{}
	*hc = http.Client{}
	cfgs[0].Timeout = time.Second
	getCfg().Timeout = time.Second
	http.DefaultClient.Timeout = time.Second
	_ = http.Transport{IdleConnTimeout: time.Second, TimeoutNote: 1}
	s.TimeoutNote = 1
	s.IdleTimeout = time.Second
}
`
	got, err := clockCalls("p.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := "11: time.Now; 16: time.Sleep; 17: time.After; 18: ctx.WithTimeout; 19: .SetDeadline; 20: Timeout: in a literal; 21: ReadHeaderTimeout: in a literal; 22: busy_timeout; 23: busy_timeout; " +
		"31: .Timeout set; 32: .Timeout set; 33: .WriteTimeout set; 35: .ReadTimeout set; " +
		"41: .Timeout set; 42: IdleConnTimeout: in a literal; 44: .IdleTimeout set"
	if g := strings.Join(got, "; "); g != want {
		t.Fatalf("found %q\nwant  %q", g, want)
	}
	if got := strings.Join(nodeClockCalls([]byte("a()\nsetTimeout(r, 5); setInterval(f, 1)\nconst setTimeoutX = 1\n")), "; "); got != "2: setTimeout; 2: setInterval" {
		t.Fatalf("found %q in the Node file", got)
	}
}

// judge fails a planted call in a file with no entry, a file over its count
// and a stale entry, and passes a file at its count.
func TestProductLimitsUseTheClockJudges(t *testing.T) {
	found := map[string][]string{
		"a/planted.go": {"3: time.Sleep"},
		"b/over.go":    {"1: time.Now", "2: time.Now"},
		"c/even.go":    {"1: time.After"},
		"d/stale.go":   {"1: time.Now"},
	}
	allowed := map[string]int{"b/over.go": 1, "c/even.go": 1, "d/stale.go": 2, "e/gone.go": 1}
	errs := judge(found, allowed)
	want := []string{
		"a/planted.go reads or waits on the clock",
		"b/over.go reads or waits on the clock",
		"clockAllowed lets d/stale.go make 2 clock calls and it makes 1",
		"clockAllowed lets e/gone.go make 1 clock calls and it makes 0",
	}
	if len(errs) != len(want) {
		t.Fatalf("judged %d errors, want %d:\n%s", len(errs), len(want), strings.Join(errs, "\n"))
	}
	for i, w := range want {
		if !strings.HasPrefix(errs[i], w) {
			t.Errorf("error %d is %q, want it to start %q", i, errs[i], w)
		}
	}
}
