package gitmirror

// The remote's side: what a visit asks of the remote as a git client, each
// time through ask (access.go).

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage/memory"
)

// remoteName is the remote's name in go-git's remote config, which it
// checks a push and a fetch against.
const remoteName = "remote"

func options(c *http.Client) []client.Option { return []client.Option{client.WithHTTPClient(c)} }

// fetch brings st up to the remote: its branches and tags, forced and
// pruned, and its HEAD, as the remote has them now. Under the mirror's
// lock: it moves the mirror's refs, to what the remote shows, all of them at
// once or none (repo.together).
func (v *visit) fetch(ctx context.Context, st *repo) said {
	return v.ask(st, func(rem *git.Remote, hc *http.Client) error {
		return v.fetchAll(ctx, st, rem, hc)
	})
}

func (v *visit) fetchAll(ctx context.Context, st *repo, rem *git.Remote, hc *http.Client) error {
	if err := st.startOver(); err != nil {
		return err
	}
	refs, err := rem.ListContext(ctx, &git.ListOptions{ClientOptions: options(hc)})
	if errors.Is(err, transport.ErrEmptyRemoteRepository) {
		return st.clear() // made anew, perhaps: what it had is not served
	}
	if err != nil {
		return err
	}
	err = st.together(func() error {
		err := rem.FetchContext(ctx, &git.FetchOptions{
			RemoteName:    remoteName,
			RefSpecs:      []config.RefSpec{"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"},
			Prune:         true,
			Tags:          plumbing.NoTags,
			ClientOptions: options(hc),
		})
		if errors.Is(err, transport.ErrEmptyRemoteRepository) {
			return st.clear()
		}
		if errors.Is(err, git.NoErrAlreadyUpToDate) {
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	v.m.mu.Lock()
	between := v.m.testBeforeHead
	v.m.mu.Unlock()
	if between != nil {
		between()
	}
	for _, ref := range refs {
		if ref.Name() == plumbing.HEAD && ref.Type() == plumbing.SymbolicReference {
			if ref.Target().Validate() != nil {
				return nil // a name git does not allow: left out, as such a branch is
			}
			return st.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, ref.Target()))
		}
	}
	return nil
}

// refusal is why the last request got nothing AgentBus takes, in fixed
// words chosen by its status alone, or "" when it was answered 2xx and the
// request did not end while that answer was read.
func (a *answers) refusal(ctx context.Context) string {
	switch s := a.last.Load(); {
	case s == http.StatusUnauthorized:
		return whyToken
	case s == http.StatusForbidden:
		return whyRequest
	case s == http.StatusNotFound:
		return whyUnread
	case a.silent.Load():
		return whySilent
	case s >= 200 && s <= 299 && ctx.Err() == nil:
		return ""
	case s == noneYet:
		return whyMirror // the mirror itself failed, before the remote was asked
	case s == keptBack:
		return whyNotAsked
	case ctx.Err() != nil && (s == noAnswer || s <= 299):
		return whyEnded
	case s != noAnswer:
		return whyAnswer
	}
	return whyRemote
}

// refresh brings the visit's mirror up to the remote, making it when there
// is none, and with that asks for this request.
//
// What the remote answers is its word on the mirror (ask). Only a 404
// removes the mirror, since the repository may be gone, and no later answer
// would clear it. A 401 or a 403 is about the token, or a rate limit (GitHub
// answers both with 403), and the repository is still there: removing the
// mirror would protect nothing that closing it does not, and the next fetch
// would be a full clone. What removes a mirror is a 404, Forget, and a new
// mirror that needs the place of a closed one (moveIn).
func (v *visit) refresh(ctx context.Context) said {
	var s said
	err := v.m.locked(ctx, v.key, func() {
		if !v.m.exists(v.key) {
			s = v.make(ctx)
			return
		}
		st := v.files()
		defer st.Close()
		s = v.fetch(ctx, st)
	})
	if err != nil {
		s.err = err
	}
	return s
}

// confirm asks the remote for its refs list when it has given no yes this
// request may be served by, and changes nothing in the mirror: a fetch of
// several requests finds the commits it was told of, whatever the remote's
// branches did since. first runs before the remote is asked, if it is.
func (v *visit) confirm(ctx context.Context, first func() error) said {
	s := said{err: v.may()}
	if !errors.Is(s.err, errClosed) {
		return s
	}
	err := v.m.locked(ctx, v.key, func() {
		// Again: another request may have asked while this one waited.
		if s.err = v.may(); !errors.Is(s.err, errClosed) {
			return
		}
		if s.err = first(); s.err != nil {
			return
		}
		s = v.ask(memory.NewStorage(), func(rem *git.Remote, hc *http.Client) error {
			_, err := rem.ListContext(ctx, &git.ListOptions{ClientOptions: options(hc)})
			if errors.Is(err, transport.ErrEmptyRemoteRepository) {
				return nil
			}
			return err
		})
	})
	if err != nil {
		s.err = err
	}
	return s
}

// wordsOf is why a visit's step failed before the remote was asked, in fixed
// words.
func wordsOf(err error) string {
	switch {
	case errors.Is(err, errFull):
		return whyFull
	case errors.Is(err, errNoMirror):
		return whyNoMirror
	case errors.Is(err, errGone):
		return whyGone
	case errors.Is(err, errSecret):
		return whySecret
	case errors.Is(err, errNotRecorded):
		return whyNotRecorded
	case errors.Is(err, errWaited):
		return whyWaited
	}
	return whyMirror
}

// answer writes why the request is not served, when s is no yes: ok false.
func (s said) answer(ctx context.Context, w http.ResponseWriter) (Outcome, bool) {
	switch {
	case s.err == nil:
		return Outcome{}, true
	case errors.Is(s.err, errFull):
		return fail(w, http.StatusInsufficientStorage, whyFull), false
	case errors.Is(s.err, errNotRecorded):
		return fail(w, http.StatusInternalServerError, whyNotRecorded), false
	case errors.Is(s.err, errWaited):
		return fail(w, http.StatusServiceUnavailable, whyWaited), false
	case errors.Is(s.err, errNoMirror), errors.Is(s.err, errGone), errors.Is(s.err, errSecret):
		return fail(w, http.StatusConflict, wordsOf(s.err)), false
	case s.ans == nil:
		return fail(w, http.StatusBadGateway, whyMirror), false
	}
	switch s.ans.last.Load() {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return fail(w, http.StatusNotFound, s.ans.refusal(ctx)), false
	}
	return fail(w, http.StatusBadGateway, cmp.Or(s.ans.refusal(ctx), whyKept)), false
}

// sentTracker notes whether a push's commands and pack were sent (a
// receive-pack POST is what can move the remote's branch), and keeps the
// first bytes of the remote's answer to it: its report.
type sentTracker struct {
	base http.RoundTripper
	sent atomic.Bool

	mu    sync.Mutex
	reply bytes.Buffer
	over  bool  // the answer was longer than maxReply: not read
	ended bool  // the answer's read reached its end
	end   error // how it ended: nil for a clean EOF
}

// neverLeft says err is the Client transport's word that its request never
// left (an error with NotSent() true, such as the edge's when its secret
// was refused before the round trip): a push not sent is rejected.
func neverLeft(err error) bool {
	var ns interface{ NotSent() bool }
	return err != nil && errors.As(err, &ns) && ns.NotSent()
}

// maxReply bounds the answer kept: a report of one command, with the
// remote's progress beside it on side-band 2.
const maxReply = 1 << 20

func (s *sentTracker) RoundTrip(r *http.Request) (*http.Response, error) {
	push := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack")
	resp, err := s.base.RoundTrip(r)
	if push && !neverLeft(err) {
		s.sent.Store(true)
	}
	if push && err == nil {
		resp.Body = &teeBody{ReadCloser: resp.Body, s: s}
	}
	return resp, err
}

type teeBody struct {
	io.ReadCloser
	s *sentTracker
}

func (t *teeBody) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	t.s.mu.Lock()
	if t.s.reply.Len()+n > maxReply {
		t.s.over = true
	} else {
		t.s.reply.Write(p[:n])
	}
	if err != nil && !t.s.ended {
		t.s.ended = true
		if err != io.EOF {
			t.s.end = err
		}
	}
	t.s.mu.Unlock()
	return n, err
}

// Close reads what go-git left of the answer, up to maxReply, so how the
// read ends is known: a reply whose report go-git decoded is complete
// only if the rest of it ends cleanly too.
func (t *teeBody) Close() error {
	buf := make([]byte, 32<<10)
	for {
		t.s.mu.Lock()
		stop := t.s.ended || t.s.over
		t.s.mu.Unlock()
		if stop {
			break
		}
		if _, err := t.Read(buf); err != nil {
			break
		}
	}
	return t.ReadCloser.Close()
}

// The push's outcome is outcome's, over the remote's report decoded
// strictly and go-git's error (report.go); nothing sent is rejected, in
// words of its own (whyNotSent), with why the remote would not give its
// refs when that is what stopped it: the remote never saw the push.
// Nothing read later changes it.
func (v *visit) pushUp(ctx context.Context, stage *staging, c *packp.Command) (push, why string) {
	src := plumbing.ReferenceName("refs/agentbus/pending/" + random())
	track := plumbing.ReferenceName("refs/remotes/" + remoteName + "/" + src.String())
	if stage.st.SetReference(plumbing.NewHashReference(src, c.New)) != nil ||
		stage.st.SetReference(plumbing.NewHashReference(track, c.Old)) != nil {
		return PushRejected, whyRejected
	}
	tr := &sentTracker{}
	var ended error // go-git's own, whatever ask makes of the answer
	s := v.ask(stage.st, func(rem *git.Remote, hc *http.Client) error {
		tr.base = hc.Transport
		hc.Transport = tr
		ended = rem.PushContext(ctx, &git.PushOptions{
			RemoteName:     remoteName,
			RefSpecs:       []config.RefSpec{config.RefSpec(src.String() + ":" + c.Name.String())},
			ForceWithLease: &git.ForceWithLease{RefName: c.Name, Hash: c.Old},
			ClientOptions:  options(hc),
		})
		return ended
	})
	if !tr.sent.Load() {
		// The remote was asked for its refs first: when that is what it
		// refused, say so.
		if errors.Is(s.err, errGone) || errors.Is(s.err, errSecret) {
			return PushRejected, whyNotSent + ": " + wordsOf(s.err)
		}
		if why := s.ans.refusal(ctx); why != "" && s.ans.last.Load() >= noAnswer {
			return PushRejected, whyNotSent + ": " + why
		}
		return PushRejected, whyNotSent
	}
	rep, valid := tr.report()
	push, why = outcome(rep, valid, c.Name.String(), kindOf(ended))
	// A status that refuses the push, or a remote gone silent, is no report,
	// so whether it moved the branch stays unknown; the words add which.
	if s := s.ans.refusal(ctx); push == PushUnknown && (s == whyToken || s == whyRequest || s == whySilent) {
		why += ": " + s
	}
	return push, why
}

// errNotEnded: the answer's read never reached its end.
var errNotEnded = errors.New("gitmirror: the answer was not read to its end")

// report is the remote's answer to the push, decoded (decodeReport) with
// how its read ended.
func (s *sentTracker) report() (report, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return report{}, false
	}
	end := s.end
	if !s.ended {
		end = errNotEnded
	}
	return decodeReport(s.reply.Bytes(), end)
}

// fetchRef brings the mirror's ref up to the remote's: the ordinary fetch
// of one branch after a push the remote took. Under the mirror's lock. Its
// error is not the push's: the mirror stays behind until the next fetch.
func (v *visit) fetchRef(ctx context.Context, ref plumbing.ReferenceName) {
	st := v.files()
	defer st.Close()
	v.ask(st, func(rem *git.Remote, hc *http.Client) error {
		err := rem.FetchContext(ctx, &git.FetchOptions{
			RemoteName:    remoteName,
			RefSpecs:      []config.RefSpec{config.RefSpec("+" + ref.String() + ":" + ref.String())},
			Tags:          plumbing.NoTags,
			ClientOptions: options(hc),
		})
		if errors.Is(err, git.NoErrAlreadyUpToDate) {
			return nil
		}
		return err
	})
}
