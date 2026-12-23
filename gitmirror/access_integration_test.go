//go:build integration

package gitmirror

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage"

	"github.com/staysup/agentbus/testwait"
)

// These are the six findings of the security review of 2026-12-23, each
// with its own case, and what must not be cut by their fixes.

// opened is the mirror of key as a test reads it: with no yes asked for.
func opened(t *testing.T, m *Mirrors, key string) *repo {
	t.Helper()
	v := m.enter(Remote{Key: key})
	defer v.done()
	if v.granted = true; v.p.bound != nil {
		v.remote.Credential = *v.p.bound
	}
	st, err := v.open()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// frontOf puts a server before u that asks at first what to do with a
// request, named by its method and what it asks of git: nil passes it on.
func frontOf(t *testing.T, u *upstream, at func(what string) http.HandlerFunc) {
	git := u.srv.Config.Handler
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		what := r.Method + " " + path.Base(r.URL.Path)
		if r.Method == "GET" {
			what = "GET " + r.URL.Query().Get("service")
		}
		if h := at(what); h != nil {
			h(w, r)
			return
		}
		git.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	u.srv.URL = front.URL
}

func answering(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
}

// Finding 1: a request that came with one version of the secret and waited
// for a place while the person set another is refused, though the remote
// said yes to the first one within the minute. One with the new secret asks
// the remote itself.
func TestRequestThatWaitedWithAnOldSecretIsRefused(t *testing.T) {
	d, _, id := newDirect(t)
	d.m.slots = make(chan struct{}, 1)
	d.refs("r")
	if !served(d.pack("r", id)) {
		t.Fatal("the first secret is not served")
	}
	place, _ := d.m.admit(context.Background())
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() { out <- d.pack("r", id) }()
	testwait.Until(t, "the request waits for a place", func() bool { return d.m.waiting.Load() == 1 })
	d.m.Bind("it", "v2")
	place.release()
	if w := testwait.Recv(t, "the request ends", out); w.Code != http.StatusConflict || strings.TrimSpace(w.Body.String()) != whySecret {
		t.Errorf("a request with the old secret: %d, a pack: %v", w.Code, served(w))
	}
	if w := d.refs("r"); w.Code != http.StatusConflict {
		t.Errorf("a refs list with the old secret: %d", w.Code)
	}
	d.credential = "v2"
	before := d.u.lists()
	if w := d.pack("r", id); !served(w) || d.u.lists() == before {
		t.Errorf("the new secret: %d, the remote asked %v", w.Code, d.u.lists() != before)
	}
}

// Finding 1, for a push a person holds while the secret is set again: it is
// refused before anything of it leaves.
func TestHeldPushWithAnOldSecretIsRefused(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	b := newBox(t, u)
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", b.url(), clone)
	run(t, clone, "checkout", "-q", "-b", "agent/h")
	id := commit(t, clone, "h.txt", "h\n")
	h := hold(b)
	push := pushAsync(t, clone, "push", "origin", "agent/h")
	testwait.Until(t, "the push is held", h.arrived(1))
	b.m.Bind("it", "v2")
	before := u.lists()
	h.let(id, nil)
	if got := testwait.Recv(t, "the push ends", push); got.ok || !strings.Contains(got.out, whySecret) || u.lists() != before {
		t.Errorf("the held push: %v %s; the remote was asked: %v", got.ok, got.out, u.lists() != before)
	}
}

// Finding 2: what the remote answers a push, or the fetch after it, is its
// word on the mirror as much as what it answers a fetch: a 401 or a 403
// closes the mirror and a 404 removes it, within the minute of an earlier
// yes too.
func TestPushsRefusalClosesTheMirror(t *testing.T) {
	for _, at := range []string{"GET git-receive-pack", "POST git-receive-pack", "after"} {
		for _, status := range []int{401, 403, 404} {
			t.Run(at+" "+strconv.Itoa(status), func(t *testing.T) {
				u := newUpstream(t)
				u.repo(t)
				var refuse atomic.Value
				refuse.Store("")
				var pushed atomic.Bool
				frontOf(t, u, func(what string) http.HandlerFunc {
					r := refuse.Load().(string)
					if what == "POST git-receive-pack" {
						defer pushed.Store(true)
					}
					if r == what || r == "all" || (r == "after" && pushed.Load()) {
						return answering(status)
					}
					return nil
				})
				b := newBox(t, u)
				dir := t.TempDir()
				clone := filepath.Join(dir, "c")
				run(t, dir, "clone", "-q", b.url(), clone)
				id := run(t, clone, "rev-parse", "HEAD")
				run(t, clone, "checkout", "-q", "-b", "agent/p")
				commit(t, clone, "p.txt", "p\n")
				refuse.Store(at)
				out, ok := try(t, clone, "push", "origin", "agent/p")
				if ok != (at == "after") {
					t.Fatalf("the push: %v %s", ok, out)
				}
				refuse.Store("all")
				if w := (direct{m: b.m, u: u}).pack("r", id); w.Code == 200 || strings.Contains(w.Body.String(), "PACK") {
					t.Errorf("a pack request after the refusal was served: %d", w.Code)
				}
				if _, err := os.Stat(b.mirror("r")); os.IsNotExist(err) != (status == 404) {
					t.Errorf("the mirror after a %d: %v", status, err)
				}
			})
		}
	}
}

// Finding 3: a read that passed, then paused while the integration was
// removed and another added under its name, reads nothing of the new one's
// mirror: neither a fetch's pack nor what a push's staging store looks up.
func TestPausedReadNeverReadsTheNextIntegration(t *testing.T) {
	d, _, _ := newDirect(t)
	work := d.u.repoNamed(t, "s")
	secret := commit(t, work, "next.txt", "the next integration's\n")
	run(t, work, "push", "-q", "up", "main")
	d.refs("r")
	// The same mirror's name, of another repository.
	next := func() {
		if err := d.m.Forget("it"); err != nil {
			t.Error(err)
		}
		d.m.Bind("it", "v9")
		w := httptest.NewRecorder()
		d.m.Serve(w, httptest.NewRequest("GET", "http://box/info/refs?service=git-upload-pack", nil),
			Remote{Key: "it/o/r.git", URL: d.u.srv.URL + "/o/s.git", Credential: "v9", Client: &http.Client{Transport: tokenClient{}}},
			Route{Repo: "o/r.git", Advertise: true}, Rules{})
		if w.Code != 200 {
			t.Errorf("the next integration's refs: %d", w.Code)
		}
	}

	push := d.m.enter(Remote{Key: "it/o/r.git", Credential: "v1"})
	defer push.done()
	if s := push.confirm(t.Context(), nil); s.err != nil {
		t.Fatal(s.err)
	}
	stage, err := push.stage()
	if err != nil {
		t.Fatal(err)
	}
	defer stage.drop()

	once := &sync.Once{}
	d.m.testServe = func(st storage.Storer) storage.Storer { return slowStore{st, once, next} }
	w := httptest.NewRecorder()
	out := d.m.Serve(w, packRequest("http://box", secret), Remote{Key: "it/o/r.git", URL: d.u.srv.URL + "/o/r.git", Credential: "v1",
		Client: &http.Client{Transport: tokenClient{}}}, Route{Repo: "o/r.git"}, Rules{})
	d.m.testServe = nil
	if strings.Contains(w.Body.String(), "PACK") || out.Why != whyGone {
		t.Errorf("the paused fetch: %d %q, recorded %+v", w.Code, w.Body.String(), out)
	}
	if _, err := object.GetCommit(opened(t, d.m, "it/o/r.git"), plumbing.NewHash(secret)); err != nil {
		t.Fatalf("the next integration's mirror has no such commit: %v", err)
	}
	if _, err := object.GetCommit(stage.st, plumbing.NewHash(secret)); err == nil {
		t.Error("the paused push read the next integration's mirror")
	}
	if _, err := push.open(); !errors.Is(err, errGone) {
		t.Errorf("the paused push opens the mirror: %v", err)
	}
}

// Finding 4: a remote that takes the connection and says nothing, before its
// answer or in the middle of it, is let go after SilentFor. Four of them hold
// every place until then, and a request that waited is served after.
func TestSilentRemoteIsLetGo(t *testing.T) {
	for _, headers := range []bool{false, true} {
		t.Run("headers "+strconv.FormatBool(headers), func(t *testing.T) {
			u := newUpstream(t)
			u.repo(t)
			for i := range MaxAtOnce {
				u.repoNamed(t, "s"+strconv.Itoa(i))
			}
			var silent atomic.Bool
			var quiet atomic.Int32
			frontOf(t, u, func(string) http.HandlerFunc {
				if !silent.Load() {
					return nil
				}
				return func(w http.ResponseWriter, r *http.Request) {
					if headers {
						w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
						w.WriteHeader(200)
						_ = http.NewResponseController(w).Flush()
					}
					quiet.Add(1)
					<-r.Context().Done()
				}
			})
			h := newHand()
			d := direct{m: newMirrors(t), u: u}
			d.m.now, d.m.after = h.now, h.after
			silent.Store(true)
			held := make(chan *httptest.ResponseRecorder, MaxAtOnce)
			for i := range MaxAtOnce {
				go func() { held <- d.refs("s" + strconv.Itoa(i)) }()
			}
			testwait.Until(t, "four requests wait for the remote", func() bool { return quiet.Load() == MaxAtOnce })
			waiting := make(chan *httptest.ResponseRecorder, 1)
			go func() { waiting <- d.refs("r") }()
			testwait.Until(t, "the fifth waits for a place", func() bool { return d.m.waiting.Load() == 1 })
			silent.Store(false)
			// One wait for the headers each, and one more for what follows.
			waits := MaxAtOnce
			if headers {
				waits *= 2
			}
			testwait.Until(t, "each waits for what the remote does not send", func() bool { return h.sets() == waits && h.armed() == MaxAtOnce })
			h.on(SilentFor - time.Second)
			if h.armed() != MaxAtOnce {
				t.Fatal("ended before the remote was silent for SilentFor")
			}
			h.on(time.Second)
			for range MaxAtOnce {
				if w := testwait.Recv(t, "a silent request ends", held); w.Code != http.StatusBadGateway || strings.TrimSpace(w.Body.String()) != whySilent {
					t.Errorf("a silent remote: %d %s", w.Code, w.Body.String())
				}
			}
			if w := testwait.Recv(t, "the fifth ends", waiting); w.Code != 200 {
				t.Errorf("the request that waited: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

// A first fetch the remote sends slowly, a part at a time, each just within
// SilentFor of the last, is never cut, however long the whole takes.
func TestSlowRemoteIsNotCut(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	git := u.srv.Config.Handler
	next := make(chan struct{})
	parts := make(chan int) // how much of the answer was sent, more to come
	frontOf(t, u, func(what string) http.HandlerFunc {
		if what != "POST git-upload-pack" {
			return nil
		}
		return func(w http.ResponseWriter, r *http.Request) {
			rec := httptest.NewRecorder()
			git.ServeHTTP(rec, r)
			b := rec.Body.Bytes()
			w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
			w.WriteHeader(rec.Code)
			if !bytes.Contains(b, []byte("PACK")) {
				_, _ = w.Write(b) // a refs list, in git's version 2
				return
			}
			// The last part is the largest, so the client reads on after
			// each of the others.
			size, sent := len(b)/8, 0
			for len(b)-sent >= 2*size {
				_, _ = w.Write(b[sent : sent+size])
				_ = http.NewResponseController(w).Flush()
				sent += size
				parts <- sent
				<-next
			}
			close(parts)
			_, _ = w.Write(b[sent:])
		}
	})
	h := newHand()
	m := newMirrors(t)
	m.now, m.after = h.now, h.after
	// What the client read of the pack, and the timers set by then.
	var mu sync.Mutex
	read, sets := 0, 0
	client := &http.Client{Transport: tripper(func(r *http.Request) (*http.Response, error) {
		resp, err := tokenClient{}.RoundTrip(r)
		if err == nil && r.Method == "POST" {
			mu.Lock()
			read = 0
			mu.Unlock()
			body := resp.Body
			resp.Body = struct {
				io.Reader
				io.Closer
			}{readFunc(func(p []byte) (int, error) {
				n, err := body.Read(p)
				mu.Lock()
				defer mu.Unlock()
				read, sets = read+n, h.sets()
				return n, err
			}), body}
		}
		return resp, err
	})}
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		m.Serve(w, httptest.NewRequest("GET", "http://box/info/refs?service=git-upload-pack", nil),
			Remote{Key: "it/o/r.git", URL: u.srv.URL + "/o/r.git", Client: client}, Route{Repo: "o/r.git", Advertise: true}, Rules{})
		out <- w
	}()
	n := 0
	for sent := range parts {
		n++
		testwait.Until(t, "the client waits for the next part", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return read == sent && h.sets() > sets
		})
		h.on(SilentFor - time.Second)
		next <- struct{}{}
	}
	if w := testwait.Recv(t, "the slow fetch ends", out); w.Code != 200 || n < 5 {
		t.Fatalf("the slow fetch, %d parts: %d %s", n, w.Code, w.Body.String())
	}
}

// pushRequest is a push's own request, sent with no refs list before it: one
// command, and a pack of nothing.
func pushRequest(old, id, ref string) *http.Request {
	empty := "PACK\x00\x00\x00\x02\x00\x00\x00\x00\x02\x9d\x08\x82\x3b\xd8\xa8\xea\xb5\x10\xad\x6a\xc7\x5c\x82\x3c\xfd\x3e\xd3\x1e"
	r := httptest.NewRequest("POST", "http://box/git-receive-pack",
		strings.NewReader(pktLine(old+" "+id+" "+ref+"\x00 report-status\n")+"0000"+empty))
	r.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	return r
}

// Finding 5: a push's request is asked for as a fetch's is, before anything
// of it is unpacked or checked. So of a mirror the remote closed it learns
// nothing: a commit the mirror has or has not, a branch that is there or not,
// get one answer. Within the minute of a yes nothing more is asked.
func TestPushAsksBeforeItIsChecked(t *testing.T) {
	d, h, id := newDirect(t)
	run(t, filepath.Join(d.u.root, "o", "r.git"), "update-ref", "refs/heads/agent/there", id)
	d.refs("r")
	var asked []Outcome
	asks := 0
	unpacked := false
	d.m.testStage = func(st storage.Storer) storage.Storer { unpacked = true; return st }
	push := func(id, ref string) (*httptest.ResponseRecorder, Outcome) {
		w := httptest.NewRecorder()
		unpacked = false
		out := d.m.Serve(w, pushRequest(strings.Repeat("0", 40), id, ref), Remote{Key: "it/o/r.git", URL: d.u.srv.URL + "/o/r.git", Credential: "v1",
			Client: &http.Client{Transport: tokenClient{}}}, Route{Repo: "o/r.git", Push: true},
			Rules{Branches: []string{"refs/heads/agent/*"}, Decide: func(context.Context, Update) error { return errors.New("not sent") },
				Asks: func() (func(Outcome), error) {
					asks++
					return func(o Outcome) { asked = append(asked, o) }, nil
				}})
		return w, out
	}
	if _, out := push(id, "refs/heads/agent/there"); out.Why != whyStale || asks != 0 {
		t.Fatalf("within the minute: %+v, asked %d times", out, asks)
	}
	d.u.answerWith(403)
	h.on(YesLasts + time.Second)
	for _, c := range []struct{ id, ref string }{{id, "refs/heads/agent/there"}, {id, "refs/heads/agent/not"}, {strings.Repeat("ab", 20), "refs/heads/agent/not"}} {
		w, out := push(c.id, c.ref)
		if w.Code != http.StatusNotFound || strings.TrimSpace(w.Body.String()) != whyRequest || out.Update != nil || unpacked {
			t.Errorf("a push of %s to %s: %d %s, %+v, unpacked %v", c.id, c.ref, w.Code, w.Body.String(), out, unpacked)
		}
	}
	if asks != 3 || len(asked) != 3 || asked[0].Why != whyRequest || asked[0].Status != http.StatusNotFound {
		t.Errorf("asked %d times, ended %+v", asks, asked)
	}
	d.u.answerWith(0)
	if _, out := push(id, "refs/heads/agent/there"); out.Why != whyStale || asked[len(asked)-1].Status != 200 {
		t.Errorf("once the remote says yes: %+v, ended %+v", out, asked)
	}
	// What cannot be recorded is not asked.
	h.on(YesLasts + time.Second)
	before := d.u.lists()
	w := httptest.NewRecorder()
	d.m.Serve(w, pushRequest(strings.Repeat("0", 40), id, "refs/heads/agent/not"), Remote{Key: "it/o/r.git", URL: d.u.srv.URL + "/o/r.git", Credential: "v1",
		Client: &http.Client{Transport: tokenClient{}}}, Route{Repo: "o/r.git", Push: true},
		Rules{Asks: func() (func(Outcome), error) { return nil, errors.New("the store is full") }})
	if w.Code != http.StatusInternalServerError || strings.TrimSpace(w.Body.String()) != whyNotRecorded || d.u.lists() != before {
		t.Errorf("an ask that was not recorded: %d %s, the remote asked %v", w.Code, w.Body.String(), d.u.lists() != before)
	}
}

// Finding 6: a mirror's folder with no HEAD, as a power cut can leave it, is
// no mirror: it holds none of the places, and the next fetch makes the
// mirror anew in its place.
func TestFolderWithNoHeadIsMadeAnew(t *testing.T) {
	d, _, id := newDirect(t)
	d.m.limit = 1
	d.refs("r")
	if err := os.Remove(filepath.Join(mirrorsDir(d.m), "it", "o", "r.git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if w := d.pack("r", id); w.Code != http.StatusConflict || strings.TrimSpace(w.Body.String()) != whyNoMirror {
		t.Errorf("a pack request of a folder with no HEAD: %d", w.Code)
	}
	if w := d.refs("r"); w.Code != 200 {
		t.Fatalf("the refs list after it: %d %s", w.Code, w.Body.String())
	}
	if !served(d.pack("r", id)) {
		t.Error("the mirror made anew is not served")
	}
	es, err := os.ReadDir(mirrorsDir(d.m))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if strings.HasPrefix(e.Name(), ".forgotten-") {
			t.Errorf("%s is left", e.Name())
		}
	}
}

// Late requests that come together ask the remote once: the ones that
// waited for the first take its answer.
func TestLateRequestsAskOnce(t *testing.T) {
	d, h, id := newDirect(t)
	d.refs("r")
	h.on(YesLasts + time.Second)
	gate := make(chan struct{})
	d.u.mu.Lock()
	d.u.gate = gate
	d.u.mu.Unlock()
	before := d.u.lists()
	out := make(chan bool, 3)
	for range 3 {
		go func() { out <- served(d.pack("r", id)) }()
	}
	testwait.Until(t, "all three wait for the mirror", func() bool {
		d.m.mu.Lock()
		defer d.m.mu.Unlock()
		l := d.m.locks["it/o/r.git"]
		return l != nil && l.users == 3 && d.u.lists() == before+1
	})
	close(gate)
	for range 3 {
		if !testwait.Recv(t, "a request ends", out) {
			t.Error("a late request was not served")
		}
	}
	if n := d.u.lists() - before; n != 1 {
		t.Errorf("the remote was asked %d times", n)
	}
}

// A repository made anew, empty, under the same name: nothing of the old one
// is listed, though the remote answers the refs list with a yes.
func TestEmptiedRemoteServesNoOldRefs(t *testing.T) {
	d, _, id := newDirect(t)
	if w := d.refs("r"); !strings.Contains(w.Body.String(), id) {
		t.Fatalf("the refs list before: %d", w.Code)
	}
	bare := filepath.Join(d.u.root, "o", "r.git")
	if err := os.RemoveAll(bare); err != nil {
		t.Fatal(err)
	}
	run(t, d.u.root, "init", "-q", "--bare", "-b", "main", bare)
	if w := d.refs("r"); w.Code != 200 || strings.Contains(w.Body.String(), id) || strings.Contains(w.Body.String(), "refs/heads/") {
		t.Errorf("the refs list of the emptied remote: %d %q", w.Code, w.Body.String())
	}
	if refs, err := opened(t, d.m, "it/o/r.git").refs(); err != nil || len(refs) != 0 {
		t.Errorf("the mirror keeps %v, %v", refs, err)
	}
}

// A request that read the integration before it was removed, and comes to
// the mirrors only after, makes no mirror and asks nothing: one would outlive
// the integration, and be the next one's of its name.
func TestRequestAfterForgetMakesNoMirror(t *testing.T) {
	d, _, _ := newDirect(t)
	if err := d.m.Forget("it"); err != nil {
		t.Fatal(err)
	}
	if w := d.refs("r"); w.Code != http.StatusConflict || d.u.lists() != 0 {
		t.Errorf("a refs list with the removed integration's secret: %d, the remote asked %d times", w.Code, d.u.lists())
	}
	if _, err := os.Stat(filepath.Join(mirrorsDir(d.m), "it")); !os.IsNotExist(err) {
		t.Errorf("a mirror was made after Forget: %v", err)
	}
	d.m.Bind("it", "v2")
	d.credential = "v2"
	if w := d.refs("r"); w.Code != 200 {
		t.Errorf("the integration added again: %d", w.Code)
	}
}

// What the refs name is on the disk before they are: a power cut leaves the
// old refs, or new ones whose packs are whole. Every file of a fetch's packs
// is synced before packed-refs moves in, and packed-refs itself too.
func TestPacksAreOnTheDiskBeforeTheRefs(t *testing.T) {
	d, _, _ := newDirect(t)
	var did []string
	d.m.fs.testNote = func(what, name string) { did = append(did, what+" "+filepath.ToSlash(name)) }
	check := func(what string) {
		t.Helper()
		refs := slices.IndexFunc(did, func(s string) bool { return strings.HasPrefix(s, "rename") && strings.HasSuffix(s, "/"+packedRefs) })
		if refs < 0 {
			t.Fatalf("%s wrote no refs: %q", what, did)
		}
		synced := func(part string) bool {
			return slices.ContainsFunc(did[:refs], func(s string) bool { return strings.HasPrefix(s, "sync ") && strings.Contains(s, part) })
		}
		if !synced("tmp_pack_") || !synced("tmp_idx_") || !synced(packedRefs+".new") {
			t.Errorf("%s: the refs moved in before what they name was on the disk: %q", what, did)
		}
		did = nil
	}
	d.refs("r")
	check("a first fetch")
	work := filepath.Join(t.TempDir(), "w")
	run(t, t.TempDir(), "clone", "-q", filepath.Join(d.u.root, "o", "r.git"), work)
	commit(t, work, "more.txt", "more\n")
	run(t, work, "push", "-q", "origin", "HEAD:main")
	d.refs("r")
	check("a later fetch")
}

// Boxes that ask for a pack and then read nothing are let go after
// SilentFor, and a request that waited for one of their places is served.
func TestStalledBoxesGiveTheirPlacesBack(t *testing.T) {
	d, h, _ := newDirect(t)
	work := filepath.Join(t.TempDir(), "w")
	run(t, t.TempDir(), "clone", "-q", filepath.Join(d.u.root, "o", "r.git"), work)
	big := make([]byte, 12<<20) // over what the sockets buffer
	_, _ = rand.Read(big)
	id := commit(t, work, "big.bin", string(big))
	run(t, work, "push", "-q", "origin", "HEAD:main")
	d.refs("r")
	outs := make(chan Outcome, MaxAtOnce)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outs <- d.m.Serve(w, r, Remote{Key: "it/o/r.git", URL: d.u.srv.URL + "/o/r.git", Credential: d.credential,
			Client: &http.Client{Transport: tokenClient{}}}, Route{Repo: "o/r.git"}, Rules{})
	}))
	defer srv.Close()
	for range MaxAtOnce {
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := packRequest(srv.URL, id).Write(c); err != nil {
			t.Fatal(err)
		}
		// The pack is on its way; nothing more of it is read.
		if _, err := bufio.NewReaderSize(c, 16).ReadByte(); err != nil {
			t.Fatal(err)
		}
	}
	waiting := make(chan *httptest.ResponseRecorder, 1)
	go func() { waiting <- d.pack("r", id) }()
	testwait.Until(t, "the fifth waits for a place", func() bool { return d.m.waiting.Load() == 1 })
	// A write that goes through sets its timer anew, so the clock moves on
	// until all four are let go.
	for range MaxAtOnce {
		testwait.Until(t, "a stalled request ends", func() bool { h.on(SilentFor); return len(outs) > 0 })
		if out := <-outs; out.Why != whyBoxSilent {
			t.Errorf("a stalled request: %+v", out)
		}
	}
	// It got a place. The clock may have run on as it asked the remote.
	if w := testwait.Recv(t, "the fifth ends", waiting); w.Code != 200 && w.Code != http.StatusBadGateway {
		t.Errorf("the request that waited: %d %s", w.Code, w.Body.String())
	}
}

// A request that ends while it waits for a mirror another one is fetching
// gives its place back at once.
func TestEndedWaitForAMirrorGivesThePlaceBack(t *testing.T) {
	d, _, _ := newDirect(t)
	gate := make(chan struct{})
	d.u.mu.Lock()
	d.u.gate = gate
	d.u.mu.Unlock()
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- d.refs("r") }()
	testwait.Until(t, "the first asks the remote", func() bool { return d.u.lists() == 1 })
	ctx, end := context.WithCancel(t.Context())
	second := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		second <- d.do("r", httptest.NewRequest("GET", "http://box/info/refs?service=git-upload-pack", nil).WithContext(ctx), true)
	}()
	testwait.Until(t, "the second waits for the mirror", func() bool {
		d.m.mu.Lock()
		defer d.m.mu.Unlock()
		l := d.m.locks["it/o/r.git"]
		return l != nil && l.users == 2
	})
	end()
	if w := testwait.Recv(t, "the second ends", second); w.Code != http.StatusServiceUnavailable || len(d.m.slots) != 1 {
		t.Errorf("the ended request: %d %s, %d places held", w.Code, w.Body.String(), len(d.m.slots))
	}
	close(gate)
	if w := testwait.Recv(t, "the first ends", first); w.Code != 200 {
		t.Errorf("the first: %d", w.Code)
	}
}
