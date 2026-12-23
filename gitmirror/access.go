package gitmirror

// The one rule of who may read a mirror and who may ask its remote, and its
// one owner. A visit is one request's: nothing else in the package holds the
// remote's client or opens a mirror's files (access_test.go holds it).
//
//   - Every request to the remote goes through ask, which notes what the
//     remote said: a yes opens the mirror for YesLasts, a 401 or a 403
//     closes it, a 404 removes it. The refs list, a fetch, a push and the
//     fetch after a push are all asked so; a push keeps its outcome beside.
//   - Every read of a mirror goes through open (a push's staging store reads
//     the mirror's objects too: stage). It gives the files only to a request
//     the remote said yes to, for the integration and the version of the
//     secret the request came with, both still the ones kept. Each file is
//     opened under the generation, so one of a later integration of the same
//     name is never read.
//
// A yes is looked for as a request starts and stays that request's: a long
// clone, a slow negotiation, or a push a person held is not asked for again.
// What ends it is the integration's removal, and for a request that comes
// back to the mirror after a wait, a new secret.

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/helper/chroot"
	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/storage"
)

var (
	errFull        = errors.New("gitmirror: full")
	errGone        = errors.New("gitmirror: forgotten")
	errNoMirror    = errors.New("gitmirror: no mirror")
	errClosed      = errors.New("gitmirror: the remote has not said yes")
	errSecret      = errors.New("gitmirror: the secret was set again")
	errRefused     = errors.New("gitmirror: refused")
	errNotRecorded = errors.New("gitmirror: not recorded")
	errWaited      = errors.New("gitmirror: the request ended while it waited")
	errNoSync      = errors.New("gitmirror: a file cannot be put on the disk")
)

// word is what the remote last said of a mirror: yes, it answered a refs
// list, asked at at with the credential named; or no, it refused, since at.
type word struct {
	yes        bool
	at         time.Time
	credential string
}

// visit is one request on one mirror.
type visit struct {
	m      *Mirrors
	p      *prefix
	key    string // the folder's name (folder)
	gen    uint64 // the integration's generation as the request came
	remote Remote
	// granted: the remote said yes to this request, or had within YesLasts.
	granted bool
}

// enter begins a request on r's mirror; done ends it. A mirror a request is
// on is never removed to make room (make).
func (m *Mirrors) enter(r Remote) *visit {
	v := &visit{m: m, key: folder(r.Key), remote: r}
	v.p = m.prefixOf(v.key)
	v.p.mu.Lock()
	defer v.p.mu.Unlock()
	v.gen = v.p.gen
	if v.p.using == nil {
		v.p.using = map[string]int{}
	}
	v.p.using[v.key]++
	return v
}

func (v *visit) done() {
	v.p.mu.Lock()
	defer v.p.mu.Unlock()
	if v.p.using[v.key]--; v.p.using[v.key] == 0 {
		delete(v.p.using, v.key)
	}
}

// stands says why the request may no longer go on: its integration was
// removed, or its secret set again, since it came. Under p's lock.
func (v *visit) stands() error {
	switch {
	case v.p.gen != v.gen:
		return errGone
	case v.p.bound != nil && *v.p.bound != v.remote.Credential:
		return errSecret
	}
	return nil
}

func (v *visit) standing() error {
	v.p.mu.Lock()
	defer v.p.mu.Unlock()
	return v.stands()
}

// may says whether the request may read the mirror: nil, or why not.
// errClosed: the remote is to be asked first. A yes of the remote's within
// YesLasts, to this request's credential, is taken for this request.
func (v *visit) may() error {
	v.p.mu.Lock()
	defer v.p.mu.Unlock()
	if err := v.stands(); err != nil {
		return err
	}
	if !v.m.exists(v.key) {
		return errNoMirror
	}
	w := v.p.words[v.key]
	if age := v.m.now().Sub(w.at); w.yes && w.credential == v.remote.Credential && age >= 0 && age <= YesLasts {
		v.granted = true
	}
	if !v.granted {
		return errClosed
	}
	return nil
}

// open is the mirror, to read.
func (v *visit) open() (*repo, error) {
	if err := v.may(); err != nil {
		return nil, err
	}
	return v.files(), nil
}

// files is the mirror's repository, each file opened under the generation:
// for open, and for a fetch from the remote, which writes it.
func (v *visit) files() *repo {
	return openRepo(chroot.New(&guarded{v}, v.key), &guarded{v})
}

// said is how the remote answered one ask.
type said struct {
	err error
	at  time.Time
	ans *answers
}

// ask is the one way to the remote: f asks it through hc, with rem on st,
// under the mirror's lock. What the remote said is noted before ask ends,
// unless the request no longer stands: then its answer is of a secret or an
// integration that is no longer kept, and only says so.
func (v *visit) ask(st storage.Storer, f func(rem *git.Remote, hc *http.Client) error) said {
	s := said{ans: &answers{base: v.remote.Client.Transport, after: v.m.after}, at: v.m.now()}
	if s.ans.base == nil {
		s.ans.base = http.DefaultTransport
	}
	s.ans.last.Store(noneYet)
	if s.err = v.standing(); s.err != nil {
		return s
	}
	hc := *v.remote.Client
	hc.Transport = s.ans
	// at is the time of the question, not of the answer's end: a token taken
	// back while a long fetch runs is not read past YesLasts from here.
	s.err = f(git.NewRemote(st, &config.RemoteConfig{Name: remoteName, URLs: []string{v.remote.URL}}), &hc)
	v.p.mu.Lock()
	defer v.p.mu.Unlock()
	if err := v.stands(); err != nil {
		s.err = err
		return s
	}
	status := s.ans.last.Load()
	refused := status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound
	if refused && s.err == nil {
		s.err = errRefused
	}
	switch {
	case status == http.StatusNotFound:
		v.granted = false
		v.m.remove(v.p, v.key)
	case refused:
		v.granted = false
		// A no said again keeps the time of the first.
		if last, ok := v.p.words[v.key]; v.m.exists(v.key) && (!ok || last.yes) {
			v.p.note(v.key, word{at: s.at, credential: v.remote.Credential})
		}
	case s.err == nil:
		v.granted = true
		if v.m.exists(v.key) { // else the yes moves in with the mirror (make)
			v.p.note(v.key, word{yes: true, at: s.at, credential: v.remote.Credential})
		}
	}
	return s
}

func (p *prefix) note(key string, w word) {
	if p.words == nil {
		p.words = map[string]word{}
	}
	p.words[key] = w
}

// Bind says the integration name now takes this version of its secret, ""
// for none: every yes given to an earlier one ends, and a request that came
// with an earlier one and waited is refused.
func (m *Mirrors) Bind(name, version string) {
	p := m.prefixOf(folder(name))
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bound = &version
	for key, w := range p.words {
		if w.yes {
			delete(p.words, key)
		}
	}
}

// guarded is the mirrors' root for one visit: every file is opened, read or
// written, and every folder changed, under the integration's lock and only
// in the generation the visit came in. Checked before a write, since
// go-billy makes a missing parent folder as it writes, so a write after
// Forget would make the mirror's path again.
type guarded struct{ v *visit }

func under[T any](g *guarded, f func() (T, error)) (T, error) {
	g.v.p.mu.Lock()
	defer g.v.p.mu.Unlock()
	if g.v.p.gen != g.v.gen {
		var none T
		return none, errGone
	}
	return f()
}

func (g *guarded) change(f func() error) error {
	_, err := under(g, func() (struct{}, error) { return struct{}{}, f() })
	return err
}

func (g *guarded) Create(name string) (billy.File, error) {
	return g.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

func (g *guarded) Open(name string) (billy.File, error) {
	return under(g, func() (billy.File, error) { return g.v.m.fs.Open(name) })
}

func (g *guarded) OpenFile(name string, flag int, perm fs.FileMode) (billy.File, error) {
	return under(g, func() (billy.File, error) { return g.v.m.fs.OpenFile(name, flag, perm) })
}

func (g *guarded) TempFile(dir, prefix string) (billy.File, error) {
	return under(g, func() (billy.File, error) { return g.v.m.fs.TempFile(dir, prefix) })
}

func (g *guarded) Stat(name string) (fs.FileInfo, error) {
	return under(g, func() (fs.FileInfo, error) { return g.v.m.fs.Stat(name) })
}

func (g *guarded) Lstat(name string) (fs.FileInfo, error) {
	return under(g, func() (fs.FileInfo, error) { return g.v.m.fs.Lstat(name) })
}

func (g *guarded) ReadDir(name string) ([]fs.DirEntry, error) {
	return under(g, func() ([]fs.DirEntry, error) { return g.v.m.fs.ReadDir(name) })
}

func (g *guarded) Readlink(name string) (string, error) {
	return under(g, func() (string, error) { return g.v.m.fs.Readlink(name) })
}

func (g *guarded) Rename(from, to string) error {
	return g.change(func() error { return g.v.m.fs.Rename(from, to) })
}

func (g *guarded) Remove(name string) error {
	return g.change(func() error { return g.v.m.fs.Remove(name) })
}

func (g *guarded) MkdirAll(name string, perm fs.FileMode) error {
	return g.change(func() error { return g.v.m.fs.MkdirAll(name, perm) })
}

func (g *guarded) Symlink(target, link string) error {
	return g.change(func() error { return g.v.m.fs.Symlink(target, link) })
}

func (g *guarded) Join(elem ...string) string { return g.v.m.fs.Join(elem...) }

func (g *guarded) Chroot(p string) (billy.Filesystem, error) { return chroot.New(g, p), nil }

func (g *guarded) Root() string { return g.v.m.fs.Root() }

func (g *guarded) Capabilities() billy.Capability { return billy.Capabilities(g.v.m.fs) }

// SilentFor is how long the remote may send nothing, headers included,
// before a request to it is ended: a remote that takes the connection and
// says nothing would hold one of the MaxAtOnce places for good. There is no
// limit on the whole request, which would cut a large clone. Only time spent
// waiting for the remote counts: not the time AgentBus takes to use what
// came, nor to make what it sends, and each part of a pack the remote takes
// starts it again. The same holds for the box: one that takes nothing of what
// it asked for, or sends nothing of its push, is let go (boxSide).
const SilentFor = 2 * time.Minute

// answers carries every request to the remote (ask). It notes how the remote
// answered the last one: its status, or one of the values below. Only the
// status: never a header or the body. And it ends one the remote is silent
// on.
type answers struct {
	base   http.RoundTripper
	after  func(time.Duration, func()) (stop func() bool)
	last   atomic.Int64
	silent atomic.Bool
}

const (
	noAnswer = 0  // it left, and no answer came
	keptBack = -1 // it never left (neverLeft)
	noneYet  = -2 // no request was made
)

func (a *answers) RoundTrip(r *http.Request) (*http.Response, error) {
	a.last.Store(noAnswer)
	ctx, end := context.WithCancel(r.Context())
	w := &silence{after: a.after, end: func() { a.silent.Store(true); end() }}
	out := r.WithContext(ctx)
	if r.Body != nil && r.Body != http.NoBody {
		out.Body = &sending{r.Body, w}
		if again := r.GetBody; again != nil {
			out.GetBody = func() (io.ReadCloser, error) {
				b, err := again()
				if err != nil {
					return nil, err
				}
				return &sending{b, w}, nil
			}
		}
	}
	w.wait(true)
	resp, err := a.base.RoundTrip(out)
	w.wait(false)
	if err != nil {
		end()
		if neverLeft(err) {
			a.last.Store(keptBack)
		}
		return resp, err
	}
	a.last.Store(int64(resp.StatusCode))
	resp.Body = &receiving{resp.Body, w, end}
	return resp, nil
}

// silence runs end once the remote was waited for SilentFor with nothing
// from it.
type silence struct {
	after func(time.Duration, func()) (stop func() bool)
	end   func()

	mu      sync.Mutex
	waiting bool
	n       int // which timer is the current one
	stop    func() bool
}

func (s *silence) wait(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting = on
	s.timer(on)
}

// ours stops the count while AgentBus makes what it sends, and starts it
// again, from nothing, once that is handed over.
func (s *silence) ours(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timer(s.waiting && !on)
}

func (s *silence) timer(on bool) {
	s.n++
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	if !on {
		return
	}
	n := s.n
	s.stop = s.after(SilentFor, func() {
		s.mu.Lock()
		current := s.n == n
		s.mu.Unlock()
		if current {
			s.end()
		}
	})
}

// sending is a request's body as the transport takes it.
type sending struct {
	io.ReadCloser
	s *silence
}

func (b *sending) Read(p []byte) (int, error) {
	b.s.ours(true)
	defer b.s.ours(false)
	return b.ReadCloser.Read(p)
}

// receiving is the remote's answer as it is read.
type receiving struct {
	io.ReadCloser
	s   *silence
	end context.CancelFunc
}

func (b *receiving) Read(p []byte) (int, error) {
	b.s.wait(true)
	defer b.s.wait(false)
	return b.ReadCloser.Read(p)
}

func (b *receiving) Close() error {
	defer b.end()
	return b.ReadCloser.Close()
}

// boxSide is the box's end of a request that holds a place: a box that
// neither takes what is written to it nor sends what it began for SilentFor
// has its connection ended, or a few that stop reading would hold every
// place. A slow one that moves is not ended.
type boxSide struct {
	in, out silence
	silent  atomic.Bool
}

func (m *Mirrors) boxSide(w http.ResponseWriter) *boxSide {
	b := &boxSide{}
	conn := http.NewResponseController(w)
	past := time.Unix(1, 0)
	b.in = silence{after: m.after, end: func() { b.silent.Store(true); _ = conn.SetReadDeadline(past) }}
	b.out = silence{after: m.after, end: func() { b.silent.Store(true); _ = conn.SetWriteDeadline(past) }}
	return b
}

// fromBox is a box's request body, read under its silence.
type fromBox struct {
	io.Reader
	b *boxSide
}

func (f fromBox) Read(p []byte) (int, error) {
	f.b.in.wait(true)
	defer f.b.in.wait(false)
	return f.Reader.Read(p)
}

func (fromBox) Close() error { return nil }
