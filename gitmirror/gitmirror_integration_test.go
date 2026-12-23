//go:build integration

package gitmirror

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-git/v6/storage"
)

// token is the remote's credential in these tests: never a real one.
const token = "ghp_MIRRORTESTtokenNEVERrealAAAAAAAAAAAA"

// upstream is a git server over smart HTTP (git http-backend) that takes
// only Basic x-access-token:<token>. Each answer carries the token in a
// header of its own, and its hooks print it, so git sends it on side-band
// 2 of a fetch and a push: the remote's own text, which never reaches a
// box. answer, when set, answers a push in place of git.
type upstream struct {
	root string
	srv  *httptest.Server

	mu     sync.Mutex
	answer func(w http.ResponseWriter) bool
	pushes int
	deny   int           // when set, answer this status to everything
	gate   chan struct{} // when set, a fetch's refs list waits for it to close
	asked  []string      // every path asked for
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	exe, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skip("no git here")
	}
	u := &upstream{root: t.TempDir()}
	home := t.TempDir()
	// The token on side-band 2 of every fetch (packObjectsHook is read
	// from the global config only) and of every push (a pre-receive hook).
	hook := filepath.Join(home, "say.sh")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho \"remote says "+token+"\" >&2\nexec \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[uploadpack]\n\tpackObjectsHook = "+hook+"\n[http]\n\treceivepack = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{Path: filepath.Join(strings.TrimSpace(string(exe)), "git-http-backend"),
		Env: []string{"GIT_PROJECT_ROOT=" + u.root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + home}, Stderr: io.Discard}
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Remote-Says", token)
		u.mu.Lock()
		u.asked = append(u.asked, r.URL.Path)
		deny, gate := u.deny, u.gate
		u.mu.Unlock()
		if gate != nil && strings.HasSuffix(r.URL.Path, "/info/refs") {
			<-gate
		}
		if r.Header.Get("Authorization") != basic {
			deny = http.StatusUnauthorized
		}
		if deny != 0 {
			w.Header().Set("WWW-Authenticate", `Basic realm="`+token+`"`)
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(deny)
			io.WriteString(w, "remote says "+token)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			u.mu.Lock()
			u.pushes++
			answer := u.answer
			u.mu.Unlock()
			if answer != nil && answer(w) {
				return
			}
		}
		// Go's CGI takes no chunked body, as go-git sends a large pack;
		// a git server such as GitHub's does.
		if r.ContentLength < 0 {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
			r.TransferEncoding = nil
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// repo makes o/r.git at the remote with a few commits on main, and
// answers a work tree of it.
func (u *upstream) repo(t *testing.T) string { return u.repoNamed(t, "r") }

// repoNamed makes o/<name>.git at the remote, as repo does.
func (u *upstream) repoNamed(t *testing.T, name string) string {
	t.Helper()
	work := t.TempDir()
	run(t, work, "init", "-q", "-b", "main")
	for i := range 5 {
		if err := os.WriteFile(filepath.Join(work, "f.txt"), bytes.Repeat([]byte("line "+strconv.Itoa(i)+"\n"), 200*(i+1)), 0o644); err != nil {
			t.Fatal(err)
		}
		run(t, work, "add", ".")
		run(t, work, "commit", "-q", "-m", "c"+strconv.Itoa(i))
	}
	bare := filepath.Join(u.root, "o", name+".git")
	run(t, work, "clone", "-q", "--bare", work, bare)
	run(t, bare, "config", "http.receivepack", "true")
	hooks := filepath.Join(bare, "hooks")
	_ = os.MkdirAll(hooks, 0o755)
	if err := os.WriteFile(filepath.Join(hooks, "pre-receive"), []byte("#!/bin/sh\necho \"checking with "+token+"\" >&2\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, work, "remote", "add", "up", bare)
	return work
}

// newMirrors are mirrors on an os.Root of a temp folder, as the command
// opens control's.
func newMirrors(t *testing.T) *Mirrors {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	m, err := New(root, still, never)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// mirrorsDir is the folder m's root is on.
func mirrorsDir(m *Mirrors) string { return m.fs.Root() }

// tokenClient carries every request to the remote with the token, as the
// edge's carrier does.
type tokenClient struct{}

func (tokenClient) RoundTrip(r *http.Request) (*http.Response, error) {
	out := r.Clone(r.Context())
	out.SetBasicAuth("x-access-token", token)
	return http.DefaultTransport.RoundTrip(out)
}

// box is what a turn reaches: the mirrors served as the API route serves
// them, with every byte a box got kept, and each outcome.
type box struct {
	t       *testing.T
	m       *Mirrors
	dir     string
	srv     *httptest.Server
	mu      sync.Mutex
	got     bytes.Buffer
	gzipped int
	outs    []Outcome
	decide  func(Update) error
}

func newBox(t *testing.T, u *upstream) *box { return newBoxWith(t, u, nil) }

// newBoxWith is newBox, with set run on the mirrors before any request.
func newBoxWith(t *testing.T, u *upstream, set func(*Mirrors)) *box {
	t.Helper()
	b := &box{t: t, m: newMirrors(t)}
	if set != nil {
		set(b.m)
	}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/")
		rt, ok := RouteOf(r.Method, rest, r.URL.RawQuery)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Content-Encoding") == "gzip" {
			b.mu.Lock()
			b.gzipped++
			b.mu.Unlock()
		}
		rec := &keep{ResponseWriter: w, b: b}
		out := b.m.Serve(rec, r, Remote{Key: "it/" + rt.Repo, URL: u.srv.URL + "/" + rt.Repo, Client: &http.Client{Transport: tokenClient{}}}, rt,
			Rules{Branches: []string{"refs/heads/agent/*"}, Decide: func(_ context.Context, up Update) error {
				b.mu.Lock()
				decide := b.decide
				b.mu.Unlock()
				if decide != nil {
					return decide(up)
				}
				return nil
			}})
		b.mu.Lock()
		b.outs = append(b.outs, out)
		b.mu.Unlock()
	}))
	t.Cleanup(b.srv.Close)
	return b
}

// keep keeps every byte and header a box gets.
type keep struct {
	http.ResponseWriter
	b       *box
	started bool
}

func (k *keep) WriteHeader(code int) {
	if !k.started {
		k.started = true
		k.b.mu.Lock()
		for name, vs := range k.Header() {
			k.b.got.WriteString(name + ": " + strings.Join(vs, ",") + "\n")
		}
		k.b.mu.Unlock()
	}
	k.ResponseWriter.WriteHeader(code)
}

func (k *keep) Write(p []byte) (int, error) {
	if !k.started {
		k.WriteHeader(http.StatusOK)
	}
	k.b.mu.Lock()
	k.b.got.Write(p)
	k.b.mu.Unlock()
	return k.ResponseWriter.Write(p)
}

func (k *keep) Flush() {
	if f, ok := k.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (b *box) last() Outcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.outs[len(b.outs)-1]
}

func (b *box) url() string { return b.srv.URL + "/o/r.git" }

func (b *box) setStores(stage, serve func(storage.Storer) storage.Storer) {
	b.m.mu.Lock()
	b.m.testStage, b.m.testServe = stage, serve
	b.m.mu.Unlock()
}

func (b *box) setDecide(f func(Update) error) {
	b.mu.Lock()
	b.decide = f
	b.mu.Unlock()
}

// mirror is the folder of the mirror of o/<name>.git.
func (b *box) mirror(name string) string {
	return filepath.Join(mirrorsDir(b.m), "it", "o", name+".git")
}

// staged is what the staging folder holds: nothing once every push ended.
func (b *box) staged(t *testing.T) []string {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(mirrorsDir(b.m), stagingDir))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// has says the mirror of o/r.git holds the object id.
func (b *box) has(t *testing.T, id string) bool {
	t.Helper()
	_, ok := try(t, b.mirror("r"), "cat-file", "-e", id)
	return ok
}

func gitEnv() []string {
	return append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
}

func try(t *testing.T, dir string, args ...string) (string, bool) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, ok := try(t, dir, args...)
	if !ok {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(out)
}

func commit(t *testing.T, dir, file, text string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "add", ".")
	run(t, dir, "commit", "-q", "-m", file)
	return run(t, dir, "rev-parse", "HEAD")
}

func (u *upstream) ref(t *testing.T, ref string) string {
	out, _ := try(t, filepath.Join(u.root, "o", "r.git"), "rev-parse", "-q", "--verify", ref)
	return strings.TrimSpace(out)
}

// A box clones, fetches and pushes through the mirror as from any git
// server: a clone, a fetch after the remote moved (git's negotiation with
// haves, which go-git v5's server could not answer), a new agent/* branch
// and a fast-forward of it (git's thin pack, which v5 could not take). The
// push reaches the remote, and the edge's rules hold: no other branch, no
// tag, no delete, no force push, each refused in git's own report with
// fixed words, and the remote unchanged.
func TestBoxThroughTheMirror(t *testing.T) {
	u := newUpstream(t)
	work := u.repo(t)
	b := newBox(t, u)
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", b.url(), clone)
	moved := commit(t, work, "g.txt", "the remote moved\n")
	run(t, work, "push", "-q", "up", "main")
	run(t, clone, "fetch", "-q")
	if got := run(t, clone, "rev-parse", "origin/main"); got != moved {
		t.Fatalf("fetch: origin/main %s, the remote's main %s", got, moved)
	}
	run(t, clone, "checkout", "-q", "-b", "agent/x", "origin/main")
	first := commit(t, clone, "a.txt", "one\n")
	run(t, clone, "push", "-q", "origin", "agent/x")
	second := commit(t, clone, "f.txt", strings.Repeat("line 4\n", 1000)+"more\n")
	run(t, clone, "push", "-q", "origin", "agent/x")
	// A push over git's http.postBuffer (1 MiB) is probed first with a
	// lone flush: before the mirror answered it, such a push failed.
	big := make([]byte, 2<<20)
	_, _ = rand.Read(big)
	if err := os.WriteFile(filepath.Join(clone, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, clone, "add", ".")
	run(t, clone, "commit", "-q", "-m", "big")
	run(t, clone, "push", "-q", "origin", "agent/x")
	second = run(t, clone, "rev-parse", "HEAD")
	if got := u.ref(t, "refs/heads/agent/x"); got != second {
		t.Fatalf("the remote's agent/x %s, pushed %s (first %s)", got, second, first)
	}
	if out := b.last(); out.Why != "" || out.Update == nil || out.Update.New != second || !out.Decided || out.Push != PushAccepted {
		t.Fatalf("outcome: %+v", out)
	}
	// Refused, each with git showing why, and nothing reaching the remote.
	pushes := func() int { u.mu.Lock(); defer u.mu.Unlock(); return u.pushes }
	before := pushes()
	for _, c := range []struct {
		args []string
		why  string
	}{
		{[]string{"push", "origin", "HEAD:refs/heads/main"}, "updates only refs/heads/agent/*"},
		{[]string{"push", "origin", "HEAD:refs/tags/v1"}, "updates only refs/heads/agent/*"},
		{[]string{"push", "origin", ":refs/heads/agent/x"}, whyDelete},
		{[]string{"push", "--force", "origin", "HEAD~1:refs/heads/agent/x"}, whyNotFF},
	} {
		out, ok := try(t, clone, c.args...)
		if ok || !strings.Contains(out, c.why) {
			t.Errorf("git %v: %v %s", c.args, ok, out)
		}
		if got := b.last(); got.Why != c.why && !strings.Contains(got.Why, c.why) {
			t.Errorf("git %v: outcome %q", c.args, got.Why)
		}
	}
	if pushes() != before || u.ref(t, "refs/heads/main") != moved || u.ref(t, "refs/heads/agent/x") != second {
		t.Fatal("a refused push reached the remote")
	}
	// Decide is the edge's: its refusal is the box's, in its words.
	b.setDecide(func(Update) error { return errors.New("a person refused the push") })
	commit(t, clone, "b.txt", "two\n")
	if out, ok := try(t, clone, "push", "origin", "agent/x"); ok || !strings.Contains(out, "a person refused the push") {
		t.Fatalf("a refused decision: %v %s", ok, out)
	}
	if pushes() != before {
		t.Fatal("a push the edge refused reached the remote")
	}
}

// Nothing of the remote's text reaches a box, however the remote frames
// it (review 4, P1 1 and 3): the token the remote sends in a header of
// every answer, in its refs list's realm, on side-band 2 of a fetch and of
// a push (git's own framing, from its hooks), never reaches the box, which
// reads only what go-git writes from the mirror. On round 4 the relay
// rebuilt git's negotiation lines and passed the refs list as the remote
// sent it.
func TestRemoteTextNeverReachesTheBox(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	b := newBox(t, u)
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", b.url(), clone)
	run(t, clone, "fetch", "-q")
	run(t, clone, "checkout", "-q", "-b", "agent/y")
	commit(t, clone, "a.txt", "one\n")
	out := run(t, clone, "push", "origin", "agent/y")
	b.mu.Lock()
	got := b.got.String()
	b.mu.Unlock()
	if strings.Contains(got, token) || strings.Contains(out, token) || strings.Contains(got, "remote says") || strings.Contains(got, "checking with") {
		t.Fatalf("the remote's text reached the box: %q", strings.ReplaceAll(got+out, token, "[token]"))
	}
	if !strings.Contains(got, "application/x-git-upload-pack-result") || !strings.Contains(got, "refs/heads/agent/y") {
		t.Fatalf("the box got no git: %q", got)
	}
}

// A push the remote does not take is recorded as one (review 4, P1 3 and
// P2 4), and which of the three outcomes it was (review 5, P2 4): the
// remote's hook declines it with the token in its words: rejected, from
// go-git's result; it answers 200 with a page that is not git's: unknown,
// since the pack was sent and no answer came that can be read; it answers
// git's report saying ng with "ok" as the reason, and ok twice: unknown,
// saying the answer contradicts itself, since go-git reads that as taken
// and the report's own first word is ng (review 7: round 7 recorded it
// accepted, upstream.go:155); the mirror does not fetch the branch. Each
// time the box gets no text of the remote's, and the remote's branch is
// where it was. On round 5 all three were "the remote did not take the
// update", decided by the refs read back alone.
func TestRemoteRejectionIsRecorded(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	b := newBox(t, u)
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", b.url(), clone)
	run(t, clone, "checkout", "-q", "-b", "agent/z")
	pkt := func(s string) string { return strconv.FormatInt(int64(len(s)+4)+0x10000, 16)[1:] + s }
	declined := "#!/bin/sh\necho \"no: " + token + "\" >&2\nexit 1\n"
	for i, c := range []struct {
		name   string
		hook   string
		answer func(w http.ResponseWriter) bool
		push   string // the outcome
	}{
		{name: "declined", hook: declined, push: PushRejected},
		{name: "not git", push: PushUnknown, answer: func(w http.ResponseWriter) bool {
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<html>"+token+"</html>")
			return true
		}},
		{name: "ng ok", push: PushUnknown, answer: func(w http.ResponseWriter) bool {
			w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
			io.WriteString(w, pkt("unpack ok\n")+pkt("ng refs/heads/agent/z ok\n")+pkt("ok refs/heads/agent/z\n")+"0000")
			return true
		}},
	} {
		if c.hook != "" {
			if err := os.WriteFile(filepath.Join(u.root, "o", "r.git", "hooks", "pre-receive"), []byte(c.hook), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		u.mu.Lock()
		u.answer = c.answer
		u.mu.Unlock()
		commit(t, clone, "n"+strconv.Itoa(i), c.name)
		out, ok := try(t, clone, "push", "origin", "agent/z")
		want := whyRejected
		switch {
		case c.name == "ng ok":
			want = whyUnknown // no report-status: "ng <ref> ok" (review 11)
		case c.push == PushUnknown:
			want = whyUnknown
		}
		if ok != (want == "") || !strings.Contains(out, want) || strings.Contains(out, token) {
			t.Errorf("%s: the box: %v %q", c.name, ok, strings.ReplaceAll(out, token, "[token]"))
		}
		if got := b.last(); got.Why != want || got.Push != c.push || !got.Decided {
			t.Errorf("%s: recorded as %+v", c.name, got)
		}
		if got := u.ref(t, "refs/heads/agent/z"); got != "" {
			t.Errorf("%s: the remote's agent/z is %s", c.name, got)
		}
		if at, ok := try(t, b.mirror("r"), "rev-parse", "-q", "--verify", "refs/heads/agent/z"); ok {
			t.Errorf("%s: the mirror's agent/z is %s, and the remote has none", c.name, at)
		}
	}
}

// git gzips a fetch's request over 1 KiB, as when it wants many branches;
// the mirror reads it (review 4, P2 5: round 4 refused it, http.go:94).
func TestGzipFetch(t *testing.T) {
	u := newUpstream(t)
	work := u.repo(t)
	for i := range 60 {
		run(t, work, "branch", "b"+strconv.Itoa(i), "HEAD~"+strconv.Itoa(i%4))
	}
	run(t, work, "push", "-q", "up", "refs/heads/*:refs/heads/*")
	b := newBox(t, u)
	dir := t.TempDir()
	run(t, dir, "clone", "-q", b.url(), filepath.Join(dir, "c"))
	run(t, filepath.Join(dir, "c"), "fetch", "-q")
	b.mu.Lock()
	n := b.gzipped
	b.mu.Unlock()
	if n == 0 {
		t.Fatal("git sent no gzip request: the test checks nothing")
	}
	if got := run(t, filepath.Join(dir, "c"), "rev-parse", "origin/b59"); got == "" {
		t.Fatal("the fetch missed a branch")
	}
}

// A branch that moved at the remote since the box read the refs is not
// moved by an older push: the remote, not the mirror, decides, and the
// box is told in fixed words.
func TestStalePushRefused(t *testing.T) {
	u := newUpstream(t)
	work := u.repo(t)
	run(t, work, "push", "-q", "up", "main:refs/heads/agent/s")
	b := newBox(t, u)
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", "-b", "agent/s", b.url(), clone)
	run(t, work, "checkout", "-q", "-b", "agent/s")
	moved := commit(t, work, "w.txt", "the remote's\n")
	run(t, work, "push", "-q", "up", "agent/s")
	commit(t, clone, "c.txt", "the box's\n")
	if out, ok := try(t, clone, "push", "origin", "agent/s"); ok {
		t.Fatalf("a stale push was taken: %s", out)
	}
	if got := u.ref(t, "refs/heads/agent/s"); got != moved {
		t.Fatalf("the remote's agent/s %s, want %s", got, moved)
	}
}

// Forget removes an integration's mirrors.
func TestForget(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	b := newBox(t, u)
	run(t, t.TempDir(), "clone", "-q", b.url(), filepath.Join(t.TempDir(), "c"))
	if _, err := os.Stat(filepath.Join(mirrorsDir(b.m), "it", "o", "r.git", "HEAD")); err != nil {
		t.Fatalf("no mirror: %v", err)
	}
	if err := b.m.Forget("it"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(mirrorsDir(b.m), "it")); !os.IsNotExist(err) {
		t.Fatalf("a mirror left: %v", err)
	}
	if b.m.Forget("../x") == nil {
		t.Fatal("Forget took a key out of its folder")
	}
}
