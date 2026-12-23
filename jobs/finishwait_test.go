package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// heldRecord holds every write of the events it names until release closes,
// and says on held when the first such write began.
type heldRecord struct {
	*store.Store
	name    string
	held    chan struct{}
	release chan struct{}
}

func (r *heldRecord) AppendOnce(e event.Event) (bool, error) {
	if e.ID == r.name {
		select {
		case r.held <- struct{}{}:
		default:
		}
		<-r.release
	}
	return r.Store.AppendOnce(e)
}

// The finish route waits for the finisher for as long as its caller does:
// a pass held up for any time still ends in 200 with the ended job, never in
// a 503 the runner answers by sending the same finish again. Only the
// caller's leaving ends the wait. (Flake shape 1, 2026-12-20: under load the
// finisher's pass outlasted the route's own 5 s limit, FinishWait, a guess.)
func TestFinishWaitsForTheFinisherAsLongAsTheCaller(t *testing.T) {
	q, err := queue.Open(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close(); st.Close() })
	r, err := q.RegisterRunner(queue.DefaultTeam, "r", nil, "hash", nil)
	if err != nil {
		t.Fatal(err)
	}
	accept := func() (queue.Job, queue.Attempt) {
		if _, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", Prompt: "x"}, queue.Links{}); err != nil {
			t.Fatal(err)
		}
		j, a, ok, _, err := q.Take(r.ID, time.Hour, queue.LaneInteractive)
		if err != nil || !ok {
			t.Fatalf("take: %v %v", ok, err)
		}
		if _, _, err := q.Start(r.ID, a.ID, a.Number, time.Hour); err != nil {
			t.Fatal(err)
		}
		res, _ := json.Marshal(queue.Result{Changes: turnChanges("cp2")})
		if _, _, err := q.Accept(r.ID, a.ID, a.Number, queue.Finish{Status: queue.Finished, Result: res}); err != nil {
			t.Fatal(err)
		}
		return j, a
	}
	j, a := accept()
	rec := &heldRecord{Store: st, name: changedID(j), held: make(chan struct{}, 1), release: make(chan struct{})}
	f := newFinisher(q, rec)
	stop := make(chan struct{})
	ran := make(chan struct{})
	go func() { f.run(stop); close(ran) }()
	t.Cleanup(func() { close(stop); <-ran })

	type answer struct {
		j   queue.Job
		err error
	}
	got := make(chan answer, 1)
	go func() {
		j, err := f.await(context.Background(), j.Team, j.ID, a.ID)
		got <- answer{j, err}
	}()
	// The pass is in the outcome's write, and stays there: the route has no
	// limit of its own to run out while it does.
	testwait.Recv(t, "the finisher's pass to write the outcome", rec.held)
	select {
	case ans := <-got:
		t.Fatalf("the finish answered while the finisher was still ending it: %+v, %v", ans.j, ans.err)
	default:
	}
	close(rec.release)
	ans := testwait.Recv(t, "the finish's answer", got)
	if ans.err != nil || ans.j.Ended == nil || ans.j.State != queue.Finished {
		t.Fatalf("the finish answered %+v, %v; want the job finished", ans.j, ans.err)
	}

	// A caller that leaves ends its wait: nobody reads the answer.
	j2, a2 := accept()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.await(ctx, j2.Team, j2.ID, a2.ID); err != nil && !errors.Is(err, errFinishing) {
		t.Fatalf("a caller that left: %v, want errFinishing or the ended job", err)
	}
}

// A finish answers the job as its end left it, also when the one who waited
// for the job dropped it the moment it ended, as a reader does a preview: the
// runner heard "not found" for a finish that was taken (Fable's review,
// 2026-12-23).
func TestFinishAnswersAJobDroppedAsItEnded(t *testing.T) {
	q, err := queue.Open(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close(); st.Close() })
	const machine = "con_aaaaaaaaaaaaaaaa"
	r, err := q.RegisterRunner(queue.DefaultTeam, "r", nil, "hash", &queue.Capabilities{Machine: machine})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.Create(queue.DefaultTeam, queue.KindPreview, "", queue.Spec{Machine: machine}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	j, a, ok, _, err := q.Take(r.ID, time.Hour, queue.LaneFolders)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, _, err := q.Start(r.ID, a.ID, a.Number, time.Hour); err != nil {
		t.Fatal(err)
	}
	f := newFinisher(q, st)
	done := f.expect(a.ID)
	res, _ := json.Marshal(queue.Result{Preview: &queue.PreviewResult{}})
	if _, _, err := q.Accept(r.ID, a.ID, a.Number, queue.Finish{Status: queue.Finished, Result: res}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if err := q.DropPreview(j.Team, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Get(j.Team, j.ID); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("the preview is still there: %v", err)
	}
	// With no answer kept, await reads the job after the passes to come.
	stop, ran := make(chan struct{}), make(chan struct{})
	go func() { f.run(stop); close(ran) }()
	t.Cleanup(func() { close(stop); <-ran })
	got, err := f.await(context.Background(), j.Team, j.ID, a.ID)
	if err != nil || got.ID != j.ID || got.State != queue.Finished || got.Ended == nil {
		t.Errorf("the finish answered %+v, %v; want the job finished", got, err)
	}
	if done(); len(f.asked) != 0 {
		t.Errorf("%d answers kept after their routes left", len(f.asked))
	}
}
