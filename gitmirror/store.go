package gitmirror

// The mirrors' folder, and every file this package touches: all through one
// os.Root on control's mirrors folder, which the command opens and hands in
// (New), with go-billy built on it (osfs.FromRoot) for go-git's storage.
// Nothing here opens a path of its own: a name that leaves the root is
// refused by the root.
//
// In the folder:
//
//	<folder of key>/          a mirror, such as github/o/r.git: a bare repository
//	.staging/<random>/        a push's staging store, or a first fetch's
//	.forgotten-<random>/      mirrors of a removed prefix, on their way out
//
// No key starts with a dot (keyOK), so none is a staging folder. Every key
// below Serve and Forget is already the folder's name (folder).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/osfs"
	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage"
)

const stagingDir = ".staging"

// Mirrors are the mirrors under one folder, control's own.
type Mirrors struct {
	fs    *disk
	limit int // mirrors per prefix (MaxPerPrefix)
	now   func() time.Time
	after func(time.Duration, func()) (stop func() bool)
	slots chan struct{} // places for operations at once (MaxAtOnce)
	// waiting is how many requests wait for a place now.
	waiting atomic.Int32

	mu       sync.Mutex
	locks    map[string]*keyLock // one per mirror in use; gone when none uses it
	prefixes map[string]*prefix  // one per integration
	heldCap  int                 // pushes per prefix waiting for Decide (MaxHeldPerPrefix)

	// In this package's tests only, set under mu: wrap the storage go-git
	// serves from, to fail it.
	testServe, testStage func(storage.Storer) storage.Storer
	testBeforeHead       func() // between a fetch's pack and its HEAD
}

// prefix is one integration's: its lock covers making a mirror under it
// (the count and the move into place), removing one, and Forget. gen is
// raised by Forget, so a first fetch that began before it never moves in.
type prefix struct {
	mu   sync.Mutex
	gen  uint64
	held int
	// bound is the version of the secret the integration takes, once Bind
	// said it: nil until then, "" for none.
	bound *string
	// words are the remote's last word on each mirror; using, how many
	// requests are on each now.
	words map[string]word
	using map[string]int
}

type keyLock struct {
	held  chan struct{} // full while one holds it
	users int
}

// New are the mirrors in root, an os.Root on control's mirrors folder: a
// mirror is made by its first fetch that works. What a stop cut short is
// removed: staging stores (a push's objects that never landed, a first
// fetch's) and forgotten mirrors. now is the clock YesLasts is read on,
// and after the timer SilentFor runs on: it runs f once d passed, unless
// stopped (clock.Now, clock.AfterFunc).
func New(root *os.Root, now func() time.Time, after func(d time.Duration, f func()) (stop func() bool)) (*Mirrors, error) {
	f, err := osfs.FromRoot(root)
	if err != nil {
		return nil, err
	}
	m := &Mirrors{fs: &disk{RootOS: f}, now: now, after: after, limit: MaxPerPrefix, heldCap: MaxHeldPerPrefix, slots: make(chan struct{}, MaxAtOnce), locks: map[string]*keyLock{}, prefixes: map[string]*prefix{}}
	es, err := f.ReadDir(".")
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		if e.Name() == stagingDir || strings.HasPrefix(e.Name(), ".forgotten-") {
			if err := f.RemoveAll(e.Name()); err != nil {
				return nil, err
			}
		}
	}
	return m, nil
}

// slot is one place of MaxAtOnce, held by one request.
type slot struct {
	m    *Mirrors
	held bool
}

// admit waits for a place, until ctx ends.
func (m *Mirrors) admit(ctx context.Context) (*slot, bool) {
	s := &slot{m: m}
	return s, s.again(ctx)
}

func (s *slot) again(ctx context.Context) bool {
	if s.held {
		return true
	}
	select {
	case s.m.slots <- struct{}{}:
		s.held = true
		return true
	default:
	}
	s.m.waiting.Add(1)
	defer s.m.waiting.Add(-1)
	select {
	case s.m.slots <- struct{}{}:
		s.held = true
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *slot) release() {
	if s.held {
		s.held = false
		<-s.m.slots
	}
}

// locked runs f under the mirror's lock: what moves the mirror's refs, and
// what makes or removes it. A request that ends while it waits runs nothing
// (errWaited), and so gives its place back. The lock's entry goes once no
// request uses it.
func (m *Mirrors) locked(ctx context.Context, key string, f func()) error {
	m.mu.Lock()
	l := m.locks[key]
	if l == nil {
		l = &keyLock{held: make(chan struct{}, 1)}
		m.locks[key] = l
	}
	l.users++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if l.users--; l.users == 0 {
			delete(m.locks, key)
		}
		m.mu.Unlock()
	}()
	select {
	case l.held <- struct{}{}:
	case <-ctx.Done():
		return errWaited
	}
	defer func() { <-l.held }()
	f()
	return nil
}

// prefixOf is the state of key's integration, its first part.
func (m *Mirrors) prefixOf(key string) *prefix {
	name, _, _ := strings.Cut(key, "/")
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.prefixes[name]
	if p == nil {
		p = &prefix{}
		m.prefixes[name] = p
	}
	return p
}

// hold counts a push of key's integration waiting for Decide: false when
// as many wait as it holds.
func (m *Mirrors) hold(key string) bool {
	p := m.prefixOf(key)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held >= m.heldCap {
		return false
	}
	p.held++
	return true
}

func (m *Mirrors) unhold(key string) {
	p := m.prefixOf(key)
	p.mu.Lock()
	p.held--
	p.mu.Unlock()
}

// longestClosed is the mirror of p the remote has refused for longest and
// no request is on, or "". Under p's lock.
func (p *prefix) longestClosed() string {
	key := ""
	for k, w := range p.words {
		if !w.yes && p.using[k] == 0 && (key == "" || w.at.Before(p.words[key].at)) {
			key = k
		}
	}
	return key
}

func (m *Mirrors) exists(key string) bool {
	fi, err := m.fs.Stat(path.Join(key, "HEAD"))
	return err == nil && !fi.IsDir()
}

// storage is the repository (refs.go) in the staging folder dir, with
// alternates resolved under alternates.
func (m *Mirrors) storage(dir string, alternates billy.Filesystem) (*repo, error) {
	sub, err := m.fs.Chroot(dir)
	if err != nil {
		return nil, err
	}
	return openRepo(sub, alternates), nil
}

func (m *Mirrors) wrap(st storage.Storer) storage.Storer {
	m.mu.Lock()
	f := m.testServe
	m.mu.Unlock()
	if f != nil {
		return f(st)
	}
	return st
}

func (m *Mirrors) wrapStaging(st storage.Storer) storage.Storer {
	m.mu.Lock()
	f := m.testStage
	m.mu.Unlock()
	if f != nil {
		return f(st)
	}
	return st
}

func random() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// fresh makes an empty bare repository in a staging folder of its own.
func (m *Mirrors) fresh(alternates billy.Filesystem) (string, *repo, error) {
	dir := path.Join(stagingDir, random())
	if err := m.fs.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	st, err := m.storage(dir, alternates)
	if err == nil {
		if _, err = git.Init(st); err != nil {
			st = nil // Init closed it
		}
	}
	if err != nil {
		_ = m.fs.RemoveAll(dir)
		return "", nil, err
	}
	return dir, st, nil
}

// count is how many mirrors the prefix of key keeps. A folder with no HEAD,
// which a power cut can leave, is none.
func (m *Mirrors) count(key string) int {
	prefix, _, _ := strings.Cut(key, "/")
	owners, _ := m.fs.ReadDir(prefix)
	n := 0
	for _, o := range owners {
		repos, _ := m.fs.ReadDir(path.Join(prefix, o.Name()))
		for _, r := range repos {
			if m.exists(path.Join(prefix, o.Name(), r.Name())) {
				n++
			}
		}
	}
	return n
}

// make fetches the remote into a staging folder and, once that worked,
// moves it in as the visit's mirror, with the remote's yes: a fetch that
// fails leaves no folder. Under the mirror's lock; the count and the move
// into place under the integration's too, so mirrors made at once never pass
// the limit, and one whose integration was forgotten meanwhile never moves
// in.
func (v *visit) make(ctx context.Context) said {
	m, p := v.m, v.p
	p.mu.Lock()
	err := v.stands()
	if err == nil && m.count(v.key) >= m.limit && p.longestClosed() == "" {
		err = errFull
	}
	p.mu.Unlock()
	if err != nil {
		return said{err: err}
	}
	dir, st, err := m.fresh(nil)
	if err != nil {
		return said{err: err}
	}
	defer m.fs.RemoveAll(dir) // gone once moved in, and when not
	s := v.fetch(ctx, st)
	_ = st.Close()
	if s.err == nil {
		s.err = v.moveIn(dir, s.at)
	}
	return s
}

// moveIn makes the staging folder dir the visit's mirror, which the remote
// said yes to at at.
func (v *visit) moveIn(dir string, at time.Time) error {
	m, p := v.m, v.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := v.stands(); err != nil {
		return err
	}
	if m.count(v.key) >= m.limit {
		// Room is made only now, for a mirror the remote has answered for.
		if old := p.longestClosed(); old == "" || !m.remove(p, old) {
			return errFull
		}
	}
	// What is there has no HEAD, or it would have been fetched into: no
	// mirror, but a rename does not go over it.
	if _, err := m.fs.Lstat(v.key); err == nil && !m.remove(p, v.key) {
		return errors.New("gitmirror: the folder of the mirror cannot be cleared")
	}
	if err := m.fs.Rename(dir, v.key); err != nil {
		m.tidy(v.key)
		return err
	}
	p.note(v.key, word{yes: true, at: at, credential: v.remote.Credential})
	return nil
}

// tidy removes the empty parent folders a key's mirror left, up to its
// prefix's. Under the integration's lock.
func (m *Mirrors) tidy(key string) {
	for d := path.Dir(key); d != "." && d != "/"; d = path.Dir(d) {
		if es, err := m.fs.ReadDir(d); err != nil || len(es) > 0 || m.fs.Remove(d) != nil {
			return
		}
	}
}

// remove takes key's mirror off the disk, and says whether it did. Under
// p's lock, the integration's.
func (m *Mirrors) remove(p *prefix, key string) bool {
	aside := ".forgotten-" + random()
	if m.fs.Rename(key, aside) != nil {
		return false
	}
	delete(p.words, key)
	_ = m.fs.RemoveAll(aside)
	m.tidy(key)
	return true
}

// Forget removes every mirror under prefix, an integration's name: what
// it fetched with a credential goes with the credential. Under the
// integration's lock, so a first fetch under way never moves in after it.
// It does not wait for a request under way, such as a push held for a
// person: the mirrors are moved aside at once, so such a request finds no
// mirror, and are removed.
func (m *Mirrors) Forget(name string) error {
	if !keyOK(name) || strings.Contains(name, "/") {
		return errors.New("gitmirror: not an integration's name")
	}
	name = folder(name)
	p := m.prefixOf(name)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gen++
	// No request carries this version, so one that read the integration
	// before it was removed, and comes only now, makes no mirror: the next
	// add says the version to take (Bind).
	none := ""
	p.words, p.bound = nil, &none
	aside := ".forgotten-" + random()
	if err := m.fs.Rename(name, aside); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return m.fs.RemoveAll(aside)
}

// staging is one push's store: an empty bare repository whose alternates
// name the mirror's objects, as git's own receive-pack quarantine does, so
// a thin pack resolves against the mirror and the rules read the mirror's
// history, while no other request can read what the push brought.
type staging struct {
	v   *visit
	dir string
	st  *repo
}

// stage makes the staging store of a push to the visit's mirror. Its
// alternates are a read of the mirror: given as open gives it.
func (v *visit) stage() (*staging, error) {
	if err := v.may(); err != nil {
		return nil, err
	}
	m := v.m
	dir, st, err := m.fresh(&guarded{v})
	if err != nil {
		return nil, err
	}
	s := &staging{v: v, dir: dir, st: st}
	f, err := m.fs.Create(path.Join(dir, "objects", "info", "alternates"))
	if err == nil {
		_, err = f.Write([]byte("/" + v.key + "/objects\n"))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		s.drop()
		return nil, err
	}
	return s, nil
}

// close closes the staging store's storage, and lets its caches go: what
// is left is its folder on disk.
func (s *staging) close() {
	if s.st != nil {
		_ = s.st.Close()
		s.st = nil
	}
}

// open opens the staging store's storage again, if the push may still read
// the mirror behind it.
func (s *staging) open() error {
	if s.st != nil {
		return nil
	}
	if err := s.v.may(); err != nil {
		return err
	}
	st, err := s.v.m.storage(s.dir, &guarded{s.v})
	if err != nil {
		return err
	}
	s.st = st
	return nil
}

// drop removes the staging store, and with it everything the push
// brought: none of it enters the mirror.
func (s *staging) drop() {
	s.close()
	_ = s.v.m.fs.RemoveAll(s.dir)
}

// checkMove says why c may not move the visit's mirror, or "": the commit is in
// the push, the branch is where the mirror has it (absent for a create),
// and an update is a fast-forward of it in the mirror's history.
func (v *visit) checkMove(stage *staging, c *packp.Command) string {
	mst, err := v.open()
	if err != nil {
		return wordsOf(err)
	}
	defer mst.Close()
	head, err := object.GetCommit(stage.st, c.New)
	if err != nil {
		return whyNoCommit
	}
	cur, err := mst.Reference(c.Name)
	switch {
	case c.Action() == packp.Create:
		if err == nil {
			return whyStale
		}
		if !errors.Is(err, plumbing.ErrReferenceNotFound) {
			return whyMirror
		}
		return ""
	case err != nil || cur.Hash() != c.Old:
		return whyStale
	}
	old, err := object.GetCommit(stage.st, c.Old)
	if err != nil {
		return whyStale
	}
	if ok, err := old.IsAncestor(head); err != nil || !ok {
		return whyNotFF
	}
	return ""
}
