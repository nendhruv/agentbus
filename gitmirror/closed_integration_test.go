//go:build integration

package gitmirror

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage"

	"github.com/staysup/agentbus/testwait"
)

// packs is a remote in front of u that keeps what each pack request asked
// for and how many objects the pack it was answered with holds.
type packs struct {
	mu   sync.Mutex
	asks []string
	objs []int
}

// tee keeps what is written through it.
type tee struct {
	http.ResponseWriter
	b bytes.Buffer
}

func (w *tee) Write(p []byte) (int, error) { w.b.Write(p); return w.ResponseWriter.Write(p) }

// packsOf puts a packs in front of u. Before any box serves: its handler
// reads u's URL.
func packsOf(t *testing.T, u *upstream) *packs {
	p := &packs{}
	git := u.srv.Config.Handler
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
			git.ServeHTTP(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
		rec := &tee{ResponseWriter: w}
		git.ServeHTTP(rec, r)
		// A pack starts "PACK", its version (2), its number of objects.
		if _, pack, ok := bytes.Cut(rec.b.Bytes(), []byte("PACK\x00\x00\x00\x02")); ok && len(pack) >= 4 {
			p.mu.Lock()
			p.asks = append(p.asks, string(body))
			p.objs = append(p.objs, int(binary.BigEndian.Uint32(pack)))
			p.mu.Unlock()
		}
	}))
	t.Cleanup(front.Close)
	u.srv.URL = front.URL
	return p
}

func (p *packs) all() ([]string, []int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.asks...), append([]int(nil), p.objs...)
}

// packRequest is a git client's own request for the pack of commit id, sent
// with no refs list before it.
func packRequest(url, id string) *http.Request {
	r := httptest.NewRequest("POST", url+"/git-upload-pack", strings.NewReader(pktLine("want "+id+"\n")+"0000"+pktLine("done\n")))
	r.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	return r
}

// A remote that refuses the token (401) or the request (403, which GitHub
// answers to a rate limit too) leaves the mirror on disk and closes it: the
// refused fetch gets the refusal's words, and so does a request for the pack
// alone; neither gets anything of the mirror, or of the remote's own text. Once the
// remote answers again, the fetch asks only for what is new: it names the
// commit the mirror has, and the pack holds the new commit's objects, not
// the repository's. Before 2026-12-23 either answer removed the mirror.
func TestRefusedMirrorIsKeptAndServesNothing(t *testing.T) {
	for _, c := range []struct {
		status int
		words  string
	}{{401, whyToken}, {403, whyRequest}} {
		t.Run(strconv.Itoa(c.status), func(t *testing.T) {
			u := newUpstream(t)
			work := u.repo(t)
			p := packsOf(t, u)
			b := newBox(t, u)
			dir := t.TempDir()
			clone := filepath.Join(dir, "c")
			run(t, dir, "clone", "-q", b.url(), clone)
			old := run(t, clone, "rev-parse", "origin/main")
			made, err := os.Stat(b.mirror("r"))
			if err != nil {
				t.Fatal(err)
			}
			packOnly := func() (int, string) {
				t.Helper()
				r := packRequest(b.url(), old)
				r.RequestURI = ""
				resp, err := http.DefaultClient.Do(r)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				got, _ := io.ReadAll(resp.Body)
				return resp.StatusCode, string(got)
			}
			if code, got := packOnly(); code != 200 || !strings.Contains(got, "PACK") {
				t.Fatalf("a pack request while the remote says yes: %d %q", code, got)
			}

			deny := func(status int) {
				u.mu.Lock()
				u.deny = status
				u.mu.Unlock()
			}
			moved := commit(t, work, "new.txt", "new\n")
			run(t, work, "push", "-q", "up", "main")
			deny(c.status)
			b.mu.Lock()
			b.got.Reset()
			b.mu.Unlock()
			if out, ok := try(t, clone, "fetch"); ok || !strings.Contains(out, c.words) {
				t.Errorf("the refused fetch: %v %s", ok, out)
			}
			if code, got := packOnly(); code != http.StatusNotFound || strings.TrimSpace(got) != c.words {
				t.Errorf("a pack request after the refusal: %d, %d bytes, a pack: %v", code, len(got), strings.Contains(got, "PACK"))
			}
			if out, ok := try(t, dir, "clone", "-q", b.url(), filepath.Join(dir, "d")); ok {
				t.Errorf("a clone the remote refused worked: %s", out)
			}
			b.mu.Lock()
			between := b.got.String()
			b.mu.Unlock()
			if strings.Contains(between, "PACK") || strings.Contains(between, old) || strings.Contains(between, "refs/heads/") {
				t.Error("something of the mirror was served while the remote refused")
			}
			// The remote sent the token in its realm and its body.
			for what, text := range map[string]string{"a box": between, "the outcome": b.last().Why} {
				if strings.Contains(text, token) || strings.Contains(text, "remote says") || strings.Contains(text, "Basic") {
					t.Errorf("the remote's own text reached %s", what)
				}
			}

			before, _ := p.all()
			deny(0)
			run(t, clone, "fetch", "-q")
			if got := run(t, clone, "rev-parse", "origin/main"); got != moved {
				t.Errorf("after the good answer origin/main is %s, the remote's %s", got, moved)
			}
			asks, objs := p.all()
			if len(before) != 1 || len(asks) != 2 {
				t.Fatalf("%d packs from the remote before the good answer and %d after, want 1 and 2", len(before), len(asks))
			}
			if !strings.Contains(asks[1], "have "+old) || objs[1] != 3 || objs[0] <= 3 {
				t.Errorf("the second fetch was a full clone: it names the old commit: %v; its pack holds %d objects, the first %d",
					strings.Contains(asks[1], "have "+old), objs[1], objs[0])
			}
			if now, err := os.Stat(b.mirror("r")); err != nil || !os.SameFile(made, now) {
				t.Errorf("the mirror is not the one made first: %v", err)
			}
			if code, _ := packOnly(); code != 200 {
				t.Errorf("a pack request after the good answer: %d", code)
			}
		})
	}
}

// lists is how many refs lists the remote was asked for.
func (u *upstream) lists() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, p := range u.asked {
		if strings.HasSuffix(p, "/info/refs") {
			n++
		}
	}
	return n
}

func (u *upstream) answerWith(status int) { u.mu.Lock(); defer u.mu.Unlock(); u.deny = status }

// direct serves requests of o/<name>.git from m with no HTTP server between.
type direct struct {
	m          *Mirrors
	u          *upstream
	credential string
}

func (d direct) do(name string, r *http.Request, advertise bool) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	d.m.Serve(w, r, Remote{Key: "it/o/" + name + ".git", URL: d.u.srv.URL + "/o/" + name + ".git", Credential: d.credential,
		Client: &http.Client{Transport: tokenClient{}}}, Route{Repo: "o/" + name + ".git", Advertise: advertise}, Rules{})
	return w
}

func (d direct) refs(name string) *httptest.ResponseRecorder {
	return d.do(name, httptest.NewRequest("GET", "http://box/info/refs?service=git-upload-pack", nil), true)
}

func (d direct) pack(name, id string) *httptest.ResponseRecorder {
	return d.do(name, packRequest("http://box", id), false)
}

func served(w *httptest.ResponseRecorder) bool {
	return w.Code == 200 && strings.Contains(w.Body.String(), "PACK")
}

func newDirect(t *testing.T) (direct, *hand, string) {
	t.Helper()
	u := newUpstream(t)
	work := u.repo(t)
	h := newHand()
	d := direct{m: newMirrors(t), u: u, credential: "v1"}
	d.m.now, d.m.after = h.now, h.after
	return d, h, run(t, work, "rev-parse", "HEAD")
}

// The remote's yes to a refs list serves a fetch's other requests for a
// minute, with no request to the remote; past it the next one asks for the
// refs list once, and is served or refused by the answer. So a token that
// lost the repository reads the mirror for a minute at most, though the box
// never asks for the refs. No answer, or one not read, serves nothing.
func TestYesLastsAMinute(t *testing.T) {
	d, h, id := newDirect(t)
	if w := d.refs("r"); w.Code != 200 {
		t.Fatalf("the refs list: %d", w.Code)
	}
	asked := d.u.lists()
	step := func(what string, on time.Duration, ok bool, asks int) {
		t.Helper()
		h.on(on)
		w := d.pack("r", id)
		if served(w) != ok || (!ok && strings.Contains(w.Body.String(), "PACK")) {
			t.Errorf("%s: %d, served %v, want %v", what, w.Code, served(w), ok)
		}
		if got := d.u.lists() - asked; got != asks {
			t.Errorf("%s: the remote was asked for its refs %d times, want %d", what, got, asks)
		}
		asked = d.u.lists()
	}
	step("at once", 0, true, 0)
	step("a minute on", YesLasts, true, 0)
	step("past the minute", time.Second, true, 1)
	step("after that yes", time.Second, true, 0)
	d.u.answerWith(403) // the token loses the repository
	step("refused, within the minute", YesLasts-time.Second, true, 0)
	step("refused, past it", time.Second, false, 1)
	step("refused, asked again", 0, false, 1)
	d.u.answerWith(500)
	step("the answer not read", 0, false, 1)
	d.u.answerWith(0)
	step("the remote says yes again", 0, true, 1)
	step("the clock set back", -time.Hour, true, 1)
}

// An ordinary fetch, its refs list and its pack, asks the remote for no
// more refs lists than the refs list alone does, however old the last yes.
func TestOrdinaryFetchAsksNothingMore(t *testing.T) {
	u := newUpstream(t)
	work := u.repo(t)
	h := newHand()
	b := newBoxWith(t, u, func(m *Mirrors) { m.now = h.now })
	dir := t.TempDir()
	clone := filepath.Join(dir, "c")
	run(t, dir, "clone", "-q", b.url(), clone)
	h.on(time.Hour)
	before := u.lists()
	resp, err := http.Get(b.url() + "/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	alone := u.lists() - before
	want := commit(t, work, "more.txt", "more\n")
	run(t, work, "push", "-q", "up", "main")
	h.on(time.Hour)
	before = u.lists()
	run(t, clone, "fetch", "-q")
	if got := u.lists() - before; got != alone || run(t, clone, "rev-parse", "origin/main") != want {
		t.Fatalf("a fetch asked for the refs %d times, the refs list alone %d", got, alone)
	}
}

// A yes counts only for the credential it was given to: a new version of
// the secret starts closed, within the old one's minute too, and is served
// by the remote's answer to it.
func TestNewCredentialStartsClosed(t *testing.T) {
	d, _, id := newDirect(t)
	d.refs("r")
	if !served(d.pack("r", id)) {
		t.Fatal("the first credential is not served")
	}
	d.credential = "v2"
	d.u.answerWith(401)
	if w := d.pack("r", id); w.Code != http.StatusNotFound || strings.TrimSpace(w.Body.String()) != whyToken {
		t.Fatalf("a new credential the remote refuses: %d, a pack: %v", w.Code, served(w))
	}
	d.u.answerWith(0)
	if !served(d.pack("r", id)) {
		t.Fatal("a new credential the remote takes is not served")
	}
}

// Mirrors control finds on its disk as it starts are closed too: the
// remote's word is not kept, so it is asked before anything is served.
func TestMirrorIsClosedAsControlStarts(t *testing.T) {
	d, h, id := newDirect(t)
	d.refs("r")
	root, err := os.OpenRoot(mirrorsDir(d.m))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if d.m, err = New(root, h.now, h.after); err != nil {
		t.Fatal(err)
	}
	d.u.answerWith(401)
	if w := d.pack("r", id); w.Code != http.StatusNotFound {
		t.Fatalf("a pack request the remote refuses, after a start: %d, a pack: %v", w.Code, served(w))
	}
	d.u.answerWith(0)
	if !served(d.pack("r", id)) {
		t.Fatal("a pack request the remote says yes to, after a start, is not served")
	}
}

// A fetch of several requests, each more than a minute after the last,
// while the remote's branch is moved to other commits: every round is
// served, since asking for the refs list changes nothing in the mirror.
func TestSlowNegotiationIsNotCut(t *testing.T) {
	d, h, id := newDirect(t)
	d.refs("r")
	bare := filepath.Join(d.u.root, "o", "r.git")
	mirror := filepath.Join(mirrorsDir(d.m), "it", "o", "r.git")
	run(t, bare, "update-ref", "refs/heads/main", id+"~2") // forced back
	unknown := strings.Repeat("ab", 20)
	for round := range 3 {
		h.on(2 * YesLasts)
		r := packRequest("http://box", id)
		r.Body = io.NopCloser(strings.NewReader(pktLine("want "+id+"\n") + "0000" + pktLine("have "+unknown+"\n") + "0000"))
		if w := d.do("r", r, false); w.Code != 200 || !strings.Contains(w.Body.String(), "NAK") {
			t.Fatalf("round %d: %d %q", round, w.Code, w.Body.String())
		}
	}
	h.on(2 * YesLasts)
	if !served(d.pack("r", id)) {
		t.Fatal("the last round got no pack")
	}
	if at := run(t, mirror, "rev-parse", "refs/heads/main"); at != id {
		t.Fatalf("asking moved the mirror's main to %s", at)
	}
}

// slowStore is a storage that runs do at its first read of an object.
type slowStore struct {
	storage.Storer
	once *sync.Once
	do   func()
}

func (s slowStore) EncodedObject(k plumbing.ObjectType, id plumbing.Hash) (plumbing.EncodedObject, error) {
	s.once.Do(s.do)
	return s.Storer.EncodedObject(k, id)
}

// A clone being served is never cut: hours pass and the remote refuses the
// token while its pack is made, and it gets the whole pack. The next
// request is refused.
func TestLongCloneIsNotCut(t *testing.T) {
	d, h, id := newDirect(t)
	d.refs("r")
	asked := 0
	once := &sync.Once{}
	d.m.testServe = func(st storage.Storer) storage.Storer {
		return slowStore{st, once, func() {
			h.on(3 * time.Hour)
			d.u.answerWith(403)
			asked = d.u.lists()
		}}
	}
	if w := d.pack("r", id); !served(w) || asked == 0 || d.u.lists() != asked {
		t.Fatalf("the long clone: %d, served %v, the time passed %v", w.Code, served(w), asked != 0)
	}
	if w := d.pack("r", id); w.Code != http.StatusNotFound {
		t.Fatalf("the request after it: %d, a pack: %v", w.Code, served(w))
	}
}

// At the limit a new mirror takes the place of the closed one the remote
// refused longest, never of one a request is on or one that is open; with
// none to take, it is refused. A new one the remote refuses takes nothing.
func TestClosedMirrorsMakeRoom(t *testing.T) {
	d, h, id := newDirect(t)
	for _, n := range []string{"s", "t", "v", "x"} {
		d.u.repoNamed(t, n)
	}
	d.m.limit = 3
	kept := func(want string) {
		t.Helper()
		got := ""
		for _, n := range []string{"r", "s", "t", "v", "x"} {
			if d.m.exists("it/o/" + n + ".git") {
				got += n
			}
		}
		if got != want {
			t.Fatalf("mirrors kept: %s, want %s", got, want)
		}
	}
	for _, n := range []string{"r", "s", "t"} {
		d.refs(n)
	}
	if w := d.refs("v"); w.Code != http.StatusInsufficientStorage {
		t.Fatalf("a fourth mirror while all are open: %d", w.Code)
	}
	// A request is on r, held at its first object, when the remote refuses
	// r, then t, then s, and r again: r is closed longest, then t.
	at, let := make(chan struct{}), make(chan struct{})
	once := &sync.Once{}
	d.m.mu.Lock()
	d.m.testServe = func(st storage.Storer) storage.Storer {
		return slowStore{st, once, func() { close(at); <-let }}
	}
	d.m.mu.Unlock()
	long := make(chan bool, 1)
	go func() { long <- served(d.pack("r", id)) }()
	testwait.Recv(t, "the clone of r is on its way", at)
	d.u.answerWith(403)
	for _, n := range []string{"r", "t", "s", "r"} {
		h.on(time.Second)
		d.refs(n)
	}
	if w := d.refs("v"); w.Code != http.StatusNotFound {
		t.Fatalf("a new mirror the remote refuses: %d", w.Code)
	}
	kept("rst")
	d.u.answerWith(0)
	if w := d.refs("v"); w.Code != 200 {
		t.Fatalf("a new mirror with closed ones: %d %s", w.Code, w.Body.String())
	}
	kept("rsv") // t went: r is closed longer, with a request on it
	if w := d.refs("s"); w.Code != 200 {
		t.Fatalf("s opens again: %d", w.Code)
	}
	if w := d.refs("x"); w.Code != http.StatusInsufficientStorage {
		t.Fatalf("a new mirror with r in use and the rest open: %d", w.Code)
	}
	kept("rsv")
	close(let)
	if !testwait.Recv(t, "the clone of r ends", long) {
		t.Fatal("the clone of r was cut")
	}
	if w := d.refs("x"); w.Code != 200 {
		t.Fatalf("a new mirror once r is free: %d", w.Code)
	}
	kept("svx")
}

// answered is a client's transport that says when a pack request got its
// status and headers.
type answered struct {
	tokenClient
	got chan struct{}
}

func (a answered) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := a.tokenClient.RoundTrip(r)
	if err == nil && r.Method == "POST" {
		close(a.got)
	}
	return resp, err
}

// A fetch that ends while the remote's answer is still coming says the
// request ended, not that what the remote sent could not be read or kept.
func TestFetchEndedPartwaySaysSo(t *testing.T) {
	u := newUpstream(t)
	u.repo(t)
	git := u.srv.Config.Handler
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			git.ServeHTTP(w, r)
			return
		}
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done() // the rest never comes
	}))
	defer front.Close()
	m := newMirrors(t)
	ctx, end := context.WithCancel(context.Background())
	defer end()
	got := make(chan struct{})
	out := make(chan Outcome, 1)
	go func() {
		r := httptest.NewRequest("GET", "http://box/o/r.git/info/refs?service=git-upload-pack", nil).WithContext(ctx)
		out <- m.Serve(httptest.NewRecorder(), r, Remote{Key: "it/o/r.git", URL: front.URL + "/o/r.git",
			Client: &http.Client{Transport: answered{got: got}}}, Route{Repo: "o/r.git", Advertise: true}, Rules{})
	}()
	testwait.Recv(t, "the remote's answer starts", got)
	end()
	if o := testwait.Recv(t, "the request ends", out); o.Why != whyEnded {
		t.Fatalf("recorded %q, want %q", o.Why, whyEnded)
	}
}
