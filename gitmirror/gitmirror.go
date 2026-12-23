// Package gitmirror is the git adapter: the one package that speaks git,
// and the one part of the edge that is not a generic pass-through.
//
// An integration is an MCP or HTTP pass-through at the edge, one call and
// its answer, and no integration gets an adapter of its own. git is the one
// exception, because it moves data as streamed packs, not as requests and
// answers: relaying it meant reading the remote's wire format at the edge,
// and four review rounds found new ways the remote's text could reach the
// box (review 4, 2026-12-21). So no byte of the remote's is relayed. Control
// keeps a mirror of each repository in its own data folder, fetches it from
// the remote as a git client, and serves the box from the mirror as a git
// server. Everything the box reads is git's protocol as go-git writes it
// from the mirror, through one writer that puts fixed words in place of
// every error and report line (reply.go).
//
// The rule of the mirror: it is a cache of the remote, written only by
// fetching from the remote, under the mirror's lock (upstream.go: fetch,
// fetchRef). A box's bytes never enter it, as a read replica of a git host
// replicates from the primary and never takes a client's pack:
//   - A push is received into a staging store of its own (store.go, git's
//     quarantine: alternates onto the mirror), read only to run the rules
//     and to push to the remote, and removed however the push ends.
//   - The remote moves only from the approved old tip: the push names old
//     to new, with go-git's lease (upstream.go).
//   - A push ends accepted, rejected or unknown, by go-git's push result
//     alone. An accepted push is followed by the mirror's fetch of the
//     branch; that fetch never changes the outcome.
//   - A mirror is read, and the remote asked, through one owner (access.go):
//     only by the remote's yes, no older than YesLasts, given to the same
//     version of the secret and the same integration. One the remote
//     refused stays on disk, closed.
//
// The repository's own content (its
// files, commits and ref names) is the repository's data and reaches the
// box as it is: a token committed into it is not hidden.
//
// The interface names a remote, a credential handle and the rules, never a
// host:
//
//	m, err := gitmirror.New(root, now, after) // an os.Root on the mirrors' folder, control's own
//	rt, ok := gitmirror.RouteOf(method, path, query) // what a box's request is
//	out := m.Serve(w, r, Remote{Key, URL, Client}, rt, Rules{Branches, Decide})
//	m.Bind(name, version)                   // the integration's secret was set again
//	m.Forget(name)                          // the mirrors of a removed integration
//
// Remote.Client is the credential handle: an HTTP client whose transport
// adds the secret from control's secret store (the edge's), so this package
// never holds a secret. GitHub is configuration only: a URL and a secret's
// name. A second git host (GitLab, a plain git server over smart HTTP) needs
// nothing here: its URL, and a client carrying its credential.
//
// Every go-git import of the module is in this package; a test fails if
// any other imports go-git (cmd/agentbus/layers_test.go).
package gitmirror

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/transport"
)

// MaxRequest bounds a box's request body, gzip unpacked: a push's pack, or
// a fetch's wants and haves. Measured 2026-12-21 (linux/arm64) on a
// repository of 20 000 commits and 108 MiB: a clone's and a fetch's
// requests were under 1 KiB, a push of 3 000 commits 552 KB, and a push of
// a new 100 MiB file 105 MB, its whole pack. A push over it is refused;
// push less at a time. Memory is not bounded by it: the same run peaked at
// 1.0 GB, for the first clone (the mirror's fetch, then its pack); what
// bounds memory is MaxAtOnce.
const MaxRequest = 256 << 20

// MaxAtOnce is how many mirror operations run at once on control: a fetch
// from the remote, a fetch or clone from a mirror, a push's receive and its
// push to the remote. More wait for a place, until their request ends. One
// clone of the measured repository (MaxRequest) peaked at 1.0 GB; four keep
// the worst case near 4 GB, and let four turns' git run together. A push
// held for a person gives its place up while it waits.
const MaxAtOnce = 4

// MaxHeldPerPrefix is how many pushes of one prefix (an integration) wait
// for Decide at once; one more is refused. 8: a person decides a few at a
// time, and each held push keeps its pack on disk (up to MaxRequest) and
// its request open, so 8 bound one integration's disk to 2 GiB.
const MaxHeldPerPrefix = 8

// MaxPerPrefix is how many repositories one prefix of a key (an
// integration's name) keeps mirrors of. A clone of one more is refused,
// with no folder made, unless one of them is closed: the remote refused it,
// and no request is on it. The one closed longest then makes room. After a
// restart of control none counts as closed until the remote refuses it
// again, so with all 32 places taken a new repository is refused until then,
// or until a place is freed: by a 404, which removes its mirror, or by Forget.
// 32: a turn works in a few repositories; this bounds one that walks an
// owner's (a package's owner/*). Removing the integration removes its
// mirrors (Forget).
const MaxPerPrefix = 32

// YesLasts is how long the remote's yes to a refs list lets a fetch's other
// requests be served without asking it again. A minute: git sends them right
// after the refs list, so an ordinary fetch asks nothing more, and it is the
// longest a credential that lost the repository can still read the mirror.
const YesLasts = time.Minute

// Route is what a box's request asks of a repository.
type Route struct {
	// Repo is the repository's path under the remote's base, such as
	// o/r.git: two parts of letters, digits, . _ and -, the last ending in
	// .git.
	Repo string
	// Push is git's receive-pack; else upload-pack (a fetch or clone).
	Push bool
	// Advertise is the refs list (GET info/refs); else the exchange (POST).
	Advertise bool
}

var repoPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// RouteOf reads a box's request, method and path under the remote's base
// with its raw query, as git's smart HTTP: <o>/<r>.git/info/refs with
// service=, or <o>/<r>.git/git-upload-pack or git-receive-pack. false for
// anything else, which is not served.
func RouteOf(method, p, query string) (Route, bool) {
	parts := strings.Split(p, "/")
	if len(parts) < 3 || !repoPart.MatchString(parts[0]) || !repoPart.MatchString(parts[1]) ||
		!strings.HasSuffix(parts[1], ".git") || parts[1] == ".git" || strings.Contains(parts[0]+parts[1], "..") {
		return Route{}, false
	}
	rt := Route{Repo: parts[0] + "/" + parts[1]}
	switch rest := strings.Join(parts[2:], "/"); {
	case method == http.MethodGet && rest == "info/refs":
		switch query {
		case "service=git-upload-pack":
		case "service=git-receive-pack":
			rt.Push = true
		default:
			return Route{}, false // the dumb protocol is not served
		}
		rt.Advertise = true
	case method == http.MethodPost && rest == "git-upload-pack":
	case method == http.MethodPost && rest == "git-receive-pack":
		rt.Push = true
	default:
		return Route{}, false
	}
	return rt, true
}

// Remote is the repository a mirror follows.
type Remote struct {
	// Key names the mirror, its case kept (folder): a prefix of the caller's
	// (an integration's name) and the route's repository, such as
	// github/o/r.git. Forget(prefix) removes every mirror under a prefix.
	Key string
	// URL is the repository at the remote, such as
	// https://github.com/o/r.git.
	URL string
	// Credential names the credential Client adds, never its value: such as
	// the version of the secret. The remote's yes to one is no yes to
	// another, so a mirror starts closed to a new one.
	Credential string
	// Client carries every request to the remote, and adds its credential.
	// An error of its transport with a NotSent() bool method answering true
	// says the request never left: a push it ends is rejected.
	Client *http.Client
}

// Update is one ref a push moves, as the rules and an approval see it.
type Update struct {
	Ref      string `json:"ref"`
	Old, New string // hex object ids; Old is all zeros for a new branch
}

// String is the update as "<ref> <old>..<new>".
func (u Update) String() string { return u.Ref + " " + u.Old + ".." + u.New }

// Rules are the edge's rules for a push. Branches are checked here, with
// the fast-forward, from the mirror's own history; Decide is the edge's
// own (the turn's rules by name, a person's approval) and runs after them,
// before the remote is asked.
type Rules struct {
	// Branches are the refs a push may update, as patterns such as
	// refs/heads/agent/*.
	Branches []string
	// Decide answers nil to let the push go to the remote, or an error
	// whose text, fixed words, is the refusal the box and the record get.
	Decide func(ctx context.Context, u Update) error
	// Asks, when set, runs before the remote is asked whether this request
	// may read the mirror, if it has to be: it records that, and the func it
	// answers records how that ended. For a push, whose own record starts
	// only with Decide. An error: the remote is not asked.
	Asks func() (ended func(Outcome), err error)
}

// The three ends of a push sent to the remote (Outcome.Push).
const (
	// PushAccepted: go-git's push answered that the remote took it, and the
	// remote's refs, read back, show the branch at the new commit.
	PushAccepted = "accepted"
	// PushRejected: the remote, or the lease, refused it, or nothing was
	// sent: nothing moved.
	PushRejected = "rejected"
	// PushUnknown: the push was sent and no answer saying it was taken came
	// back, or one came and the remote's refs do not show it.
	PushUnknown = "unknown"
)

// Outcome is what one request did, in fixed words.
type Outcome struct {
	// Status is the HTTP status the box got.
	Status int
	// Bytes is what the box got.
	Bytes int64
	// Why is "" when it did what was asked, else why not, in fixed words:
	// the refusal, or the remote's failure, never the remote's text.
	Why string
	// Update is the push's, once read.
	Update *Update
	// Decided says the push reached Decide.
	Decided bool
	// Push is how a push that went to the remote ended: PushAccepted,
	// PushRejected or PushUnknown; "" when it was refused before.
	Push string
}

// Fixed words.
const (
	whyToken       = "the remote refused the token (401); set the integration's secret again, with a token the remote takes"
	whyRequest     = "the remote refused the request (403); the token may not be allowed to do this, or the remote may have another reason, such as a rate limit"
	whyRemote      = "the remote could not be reached: no answer came from it"
	whyAnswer      = "the remote answered in a way AgentBus does not read"
	whyKept        = "what the remote sent could not be read or kept"
	whyUnread      = "the remote has no such repository, or the token cannot read it"
	whyNotAsked    = "the request was not sent to the remote"
	whyEnded       = "the request ended before the remote's answer was read"
	whyMirror      = "the mirror of the repository could not be read or written"
	whyBody        = "the request's body could not be read, or is larger than AgentBus takes (256 MiB)"
	whyType        = "the request is not git's smart HTTP"
	whyNoMirror    = "the repository has not been fetched yet; fetch its refs first"
	whyFull        = "this integration keeps mirrors of as many repositories as AgentBus keeps (32); remove the integration and add it again to clear them"
	whyOne         = "a push through this integration updates one branch at a time"
	whyDelete      = "a push through this integration deletes no branch"
	whyStale       = "the branch moved since the refs were read; fetch and push again"
	whyNotFF       = "a push through this integration moves a branch forward only, as a fast-forward"
	whyNoCommit    = "the push does not hold the commit it names"
	whyRejected    = "the remote refused the update, so nothing moved"
	whyNotSent     = "the push was not sent, so nothing moved"
	whyUnknown     = "whether the remote took the update is not known; fetch to see where the branch is"
	whyContradicts = "the remote's answer to the push contradicts itself, so whether it took the update is not known; fetch to see where the branch is"
	whyUnpack      = "the push's pack could not be taken"
	whyFailed      = "the exchange with the mirror failed"
	whyWaited      = "the request ended while it waited for the mirror"
	whyHeld        = "as many pushes of this integration wait for a decision as AgentBus holds (8); push again once one is decided"
	whyGone        = "the integration was removed while the request ran"
	whySecret      = "the integration's secret was set again while this request waited; try again"
	whySilent      = "the remote sent nothing for 2 minutes, so the request to it was ended; try again"
	whyBoxSilent   = "nothing of the request moved on the turn's side for 2 minutes, so it was ended; try again"
	whyNotRecorded = "the call could not be recorded, so it did not leave"
)

// keyShape is a mirror's key: parts of letters, digits, . _ and -.
func keyOK(key string) bool {
	if key == "" || path.Clean(key) != key || strings.HasPrefix(key, "/") {
		return false
	}
	for _, p := range strings.Split(key, "/") {
		if !repoPart.MatchString(p) || p == "." || p == ".." {
			return false
		}
	}
	return true
}

// folder is key's name in the mirrors' folder: each upper-case letter is !
// and the lower-case one, as in Go's module cache. So names that differ only
// in case have folders of their own on a disk that ignores case too. They
// are not folded into one: on some git hosts they are two repositories. No
// key holds a ! (keyOK), so no two keys share a folder, and one part stays
// one part. A part has at most 100 characters, so its folder's name at most
// 200, under the 255 a disk takes.
func folder(key string) string {
	var b strings.Builder
	for _, c := range []byte(key) {
		if 'A' <= c && c <= 'Z' {
			b.WriteByte('!')
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Serve answers one request of a box from the mirror of r: the refs list
// after a fetch from the remote, a fetch's pack, or a push, which goes to
// the remote only once rules pass, and lands in the mirror only once the
// remote has it. Nothing the remote sent reaches w, and nothing go-git
// writes reaches it but through the one reply writer.
func (m *Mirrors) Serve(w http.ResponseWriter, req *http.Request, r Remote, rt Route, rules Rules) Outcome {
	if !keyOK(r.Key) || r.Client == nil {
		return fail(w, http.StatusInternalServerError, whyMirror)
	}
	v := m.enter(r)
	defer v.done()
	var asked func(Outcome) // records the end of what rules.Asks recorded
	ctx := req.Context()
	svc := "git-upload-pack"
	if rt.Push {
		svc = "git-receive-pack"
	}
	var body io.ReadCloser
	if !rt.Advertise {
		if !strings.EqualFold(strings.TrimSpace(req.Header.Get("Content-Type")), "application/x-"+svc+"-request") {
			return fail(w, http.StatusUnsupportedMediaType, whyType)
		}
		b, err := bodyOf(w, req)
		if err != nil {
			return fail(w, http.StatusRequestEntityTooLarge, whyBody)
		}
		defer b.Close()
		// git probes before a body over http.postBuffer (1 MiB) with a
		// lone flush-pkt, and sends the body only once that is answered 200
		// (remote-curl.c, probe_rpc), as git http-backend does. go-git's
		// server takes no empty request, so the probe is answered here:
		// without it every push over 1 MiB failed (measured 2026-12-21).
		br := bufio.NewReader(b)
		if head, _ := br.Peek(5); string(head) == "0000" {
			w.Header().Set("Content-Type", "application/x-"+svc+"-result")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			return Outcome{Status: http.StatusOK}
		}
		body = io.NopCloser(br)
	}
	slot, ok := m.admit(ctx)
	if !ok {
		return fail(w, http.StatusServiceUnavailable, whyWaited)
	}
	defer slot.release()
	var s said
	if rt.Advertise {
		// The refs the box reads are the remote's as of now; a mirror is
		// made only by a fetch that worked.
		s = v.refresh(ctx)
	} else {
		// A fetch's or a push's own request comes right after the refs list,
		// so within YesLasts it asks nothing. A push is asked for before
		// anything of it is unpacked or checked, or its answer would tell of
		// a mirror the remote no longer lets the box read.
		s = v.confirm(ctx, func() error {
			if rules.Asks == nil {
				return nil
			}
			var err error
			if asked, err = rules.Asks(); err != nil {
				return errNotRecorded
			}
			return nil
		})
	}
	out, ok := s.answer(ctx, w)
	if asked != nil {
		note := out
		if ok {
			note.Status = http.StatusOK
		}
		asked(note)
	}
	if !ok {
		return out
	}
	st, err := v.open()
	if err != nil {
		out, _ := said{err: err}.answer(ctx, w)
		return out
	}
	defer st.Close()
	if rt.Advertise {
		w.Header().Set("Content-Type", "application/x-"+svc+"-advertisement")
	} else {
		w.Header().Set("Content-Type", "application/x-"+svc+"-result")
	}
	w.Header().Set("Cache-Control", "no-cache")
	bs := m.boxSide(w)
	if body != nil {
		body = fromBox{body, bs}
	}
	cw := &counter{w: w, b: bs}
	out = Outcome{Status: http.StatusOK}
	rep := &reply{w: cw, report: rt.Push && !rt.Advertise, out: &out}
	proto := ""
	if v := req.Header.Get("Git-Protocol"); v == "version=2" || v == "version=1" {
		proto = v
	}
	switch {
	case !rt.Push:
		err = transport.UploadPack(ctx, m.wrap(st), body, rep, &transport.UploadPackRequest{GitProtocol: proto, AdvertiseRefs: rt.Advertise, StatelessRPC: true})
	case rt.Advertise:
		err = transport.ReceivePack(ctx, st, nil, rep, &transport.ReceivePackRequest{GitProtocol: proto, AdvertiseRefs: true, StatelessRPC: true})
	default:
		err = v.receive(ctx, body, rep, proto, rules, &out, slot)
	}
	out.Bytes = cw.n
	if err != nil && out.Why == "" && out.Push != PushAccepted {
		out.Why = whyFailed
		if gone := v.standing(); gone != nil {
			out.Why = wordsOf(gone)
		} else if bs.silent.Load() {
			out.Why = whyBoxSilent
		}
	}
	if !cw.wrote {
		if out.Push != "" {
			// A push whose client asked for neither report-status nor
			// side-band gets no reply body: its outcome is known, and
			// stays, with an empty answer.
			w.WriteHeader(http.StatusOK)
			return out
		}
		if out.Why == whyGone || out.Why == whySecret {
			return fail(w, http.StatusConflict, out.Why)
		}
		return fail(w, http.StatusBadRequest, out.Why)
	}
	return out
}

// errHeld is the hook's answer once the rules passed: go-git moves no ref
// of the staging store, and the push goes on in receive.
var errHeld = errors.New("gitmirror: held")

// receive takes one push into a staging store of its own, runs the rules
// on it, and only then asks Decide, pushes to the remote and has the mirror
// fetch the branch back. The staging store is only read: for the rules,
// and for the push to the remote. Nothing of it enters the mirror, and it
// is removed however the push ends.
//
// go-git's receive-pack ends before Decide: its reply waits in a buffer
// (a report-status, a few lines; progress is dropped by the reply writer)
// and the staging store is closed, so a push held for a person keeps only
// its pack on disk, with no store, index or cache in memory.
func (v *visit) receive(ctx context.Context, body io.ReadCloser, rep io.Writer, proto string, rules Rules, out *Outcome, slot *slot) error {
	stage, err := v.stage()
	if err != nil {
		out.Why = wordsOf(err)
		return err
	}
	defer stage.drop()
	var c *packp.Command
	hook := func(ctx context.Context, info *transport.PreReceiveInfo) error {
		why := v.rulesOf(stage, info.Commands, rules, out)
		if why != "" {
			out.Why = why
			return errors.New(why)
		}
		c = info.Commands[0]
		return errHeld
	}
	var buf bytes.Buffer
	err = transport.ReceivePack(ctx, v.m.wrapStaging(stage.st), body, nopClose{&buf}, &transport.ReceivePackRequest{GitProtocol: proto, StatelessRPC: true,
		Hooks: transport.ReceivePackHooks{PreReceive: hook}})
	stage.close()
	if c != nil {
		err = nil
		out.Why = v.decideAndPush(ctx, stage, c, rules, out, slot)
	}
	if _, werr := rep.Write(buf.Bytes()); err == nil {
		err = werr
	}
	return err
}

type nopClose struct{ io.Writer }

func (nopClose) Close() error { return nil }

// rulesOf runs the edge's own rules on a push unpacked into its staging
// store: one branch, one the rules name, no delete, the commit there, a
// create of an absent branch or a fast-forward of the mirror's: "" when
// they pass.
func (v *visit) rulesOf(stage *staging, cmds []*packp.Command, rules Rules, out *Outcome) string {
	if len(cmds) != 1 {
		return whyOne
	}
	c := cmds[0]
	u := Update{Ref: c.Name.String(), Old: c.Old.String(), New: c.New.String()}
	out.Update = &u
	matched := false
	for _, b := range rules.Branches {
		if ok, _ := path.Match(b, u.Ref); ok {
			matched = true
		}
	}
	if !matched {
		return "a push through this integration updates only " + strings.Join(rules.Branches, ", ") + "; " + u.Ref + " is refused"
	}
	switch c.Action() {
	case packp.Delete:
		return whyDelete
	case packp.Create, packp.Update:
	default:
		return whyFailed
	}
	return v.checkMove(stage, c)
}

// decideAndPush asks Decide, with the push's place given up while it
// waits, then, under the mirror's lock: the rules' checks again against
// the mirror's refs, the push to the remote from the approved old tip, and
// on an accepted push the mirror's fetch of the branch from the remote.
// "" once the remote took it.
func (v *visit) decideAndPush(ctx context.Context, stage *staging, c *packp.Command, rules Rules, out *Outcome, slot *slot) string {
	if rules.Decide != nil {
		if !v.m.hold(v.key) {
			// Refused before Decide: recorded as the edge's other
			// refusals are (Outcome.Decided false).
			return whyHeld
		}
		out.Decided = true
		slot.release()
		err := rules.Decide(ctx, *out.Update)
		v.m.unhold(v.key)
		if err != nil {
			return err.Error()
		}
		if !slot.again(ctx) {
			return whyWaited
		}
	} else {
		out.Decided = true
	}
	if err := stage.open(); err != nil {
		return wordsOf(err)
	}
	why := ""
	err := v.m.locked(ctx, v.key, func() {
		// Again, under the lock: what the rules approved is still where the
		// mirror's branch is, so a second push of the same branch, a create
		// too, finds it moved.
		if why = v.checkMove(stage, c); why != "" {
			return
		}
		out.Push, why = v.pushUp(ctx, stage, c)
		if out.Push == PushAccepted {
			// The mirror takes the branch from the remote, as the remote
			// has it now. A fetch that fails leaves the mirror behind; the
			// push stays accepted, and the next refs list catches up.
			v.fetchRef(ctx, c.Name)
		}
	})
	if err != nil {
		return wordsOf(err)
	}
	return why
}

// bodyOf is a box's request body, bounded, gzip unpacked.
func bodyOf(w http.ResponseWriter, req *http.Request) (io.ReadCloser, error) {
	in := http.MaxBytesReader(w, req.Body, MaxRequest)
	switch strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Encoding"))) {
	case "":
		return in, nil
	case "gzip":
		z, err := gzip.NewReader(in)
		if err != nil {
			return nil, err
		}
		return &limited{r: io.LimitReader(z, MaxRequest+1), z: z, in: in}, nil
	}
	return nil, errors.New("gitmirror: encoding")
}

// limited is a gzip body, bounded unpacked too.
type limited struct {
	r  io.Reader
	z  *gzip.Reader
	in io.Closer
	n  int64
}

func (l *limited) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > MaxRequest {
		return 0, errors.New("gitmirror: too large")
	}
	return n, err
}

func (l *limited) Close() error { _ = l.z.Close(); return l.in.Close() }

// counter counts what the box got, and closes as go-git's writer must.
type counter struct {
	w     http.ResponseWriter
	b     *boxSide
	n     int64
	wrote bool
}

func (c *counter) Write(p []byte) (int, error) {
	c.wrote = true
	c.b.out.wait(true)
	defer c.b.out.wait(false)
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func (c *counter) Close() error { return nil }

// fail answers status with why, in fixed words.
func fail(w http.ResponseWriter, status int, why string) Outcome {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, why+"\n")
	return Outcome{Status: status, Why: why}
}
