package daemon

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"lanatt/internal/claims"
	"lanatt/internal/wire"
)

// attachment is an attach in progress in one netns. A stop for its container sets stopped.
type attachment struct {
	uid     uint32
	id      string
	plans   []claims.Planned
	stopped bool
}

// errCancelled means a stop arrived while the attach was joining. The attach rolls back.
var errCancelled = errors.New("attach cancelled by a stop for the same container")

// errTimedOut means the attach ran past its budget. The hook's socket deadline is 30s, and a
// join can take DAD time, so no new join starts after attachBudget.
var errTimedOut = errors.New("attach ran past its time budget")

// attachBudget bounds when a join may start and how long its link-up waits out a busy MAC. After
// that a join is one DAD wait plus a few ip calls, so it normally ends before the 30s deadline.
const attachBudget = 20 * time.Second

func (s *Server) attach(uid uint32, req wire.Request) error {
	// Root may already create a macvlan anywhere, so a root caller is not bound to its own pids.
	t, err := openTarget(uid, req.Pid, uid == 0)
	if err != nil {
		return err
	}
	held := false
	defer func() {
		if !held {
			t.ns.Close()
		}
	}()
	plans, err := s.reserve(uid, req, t)
	if err != nil {
		return err
	}
	// Runs after every device of the attach is undone, so each address stays held until then.
	// Success releases in complete instead, under the same lock as its check.
	released := false
	defer func() {
		if !released {
			s.finish(t.netns)
		}
	}()
	// Publish claims only after every join succeeds. Failed joins use their recorded intent
	// for rollback.
	until := time.Now().Add(attachBudget)
	var joined []joinedPlan
	for _, p := range plans {
		if err := s.checkJoin(p, until); err != nil {
			return s.abort(t.ns, joined, err)
		}
		rec, err := s.intend(p)
		if err != nil {
			return s.abort(t.ns, joined, err)
		}
		undo, err := join(t.ns, s.cfg.Networks[p.Network], p, rec.Temp, rec.Token, until)
		// Recorded even when join failed: its device may exist and must be found by token.
		joined = append(joined, joinedPlan{undo: undo, rec: rec})
		if err != nil {
			return s.abort(t.ns, joined, fmt.Errorf("network %q: %w", p.Network, err))
		}
	}
	if err := s.complete(t.netns, t.ns); err != nil {
		return s.abort(t.ns, joined, err)
	}
	released = true
	held = true
	return nil
}

// complete ends an attach that joined everything: its records go in the same save that makes its
// claims final. A stop that landed since the last join cancels it instead. A refused save leaves
// the records, and the caller aborts. The check, save, release and hold of ns share one lock, so a
// stop is either before the success or after it, and then finds the netns held. On success
// complete owns ns.
func (s *Server) complete(netns uint64, ns *os.File) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.busy[netns]
	if a == nil || a.stopped {
		return errCancelled
	}
	if err := s.commit(s.state.Publish(a.plans)); err != nil {
		return err
	}
	delete(s.busy, netns)
	if ns != nil && !s.holdLocked(netns, ns) {
		ns.Close()
	}
	return nil
}

// reserve plans req under mu and holds the new joins as pending. One netns runs one attach at a
// time, so a retry cannot see a half-made attachment as already in place.
func (s *Server) reserve(uid uint32, req wire.Request, t target) ([]claims.Planned, error) {
	s.mu.Lock()
	conflicts, released, err := s.admitLocked(req, t.netns)
	// Deferred before the unlock below, so it runs after it: device removal stays outside mu.
	defer s.removeReleased(released)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if len(conflicts) > 0 {
		s.mu.Unlock()
		if err := s.retire(conflicts); err != nil {
			return nil, err
		}
		return s.reserve(uid, req, t)
	}
	defer s.mu.Unlock()
	return s.planLocked(uid, req, t)
}

// admitLocked checks what planning needs: the netns is free, the state is saved, and it returns
// the records req conflicts with and the netns that pruned claims released. A conflicting record
// on a busy netns refuses req. Caller holds mu.
func (s *Server) admitLocked(req wire.Request, netns uint64) ([]claims.Pending, []release, error) {
	if s.busy[netns] != nil {
		return nil, nil, errors.New("an attach to this netns is already in progress")
	}
	if s.degraded {
		if err := s.save(); err != nil {
			return nil, nil, fmt.Errorf("state not saved, refusing attaches: %w", err)
		}
	}
	// A netns inode can be reused, so a dead workload's claim must not look like this one's.
	next, dropped := prune(s.state, s.boot)
	if err := s.commit(next); err != nil {
		return nil, nil, err
	}
	released := s.releaseLocked(dropped)
	var conflicts []claims.Pending
	for _, rec := range s.state.Pending {
		if !s.conflicts(rec, req, netns) {
			continue
		}
		if s.retiring[rec.Token] {
			return nil, released, fmt.Errorf("cleanup pending for %s: removal in progress", claims.ShortID(rec.ID))
		}
		if s.busy[rec.Netns] != nil {
			return nil, released, fmt.Errorf("cleanup pending for %s: an attach to its netns is in progress", claims.ShortID(rec.ID))
		}
		conflicts = append(conflicts, rec)
	}
	return conflicts, released, nil
}

// planLocked plans req and holds its joins as pending. Caller holds mu.
func (s *Server) planLocked(uid uint32, req wire.Request, t target) ([]claims.Planned, error) {
	var reserved []claims.Planned
	for _, a := range s.busy {
		reserved = append(reserved, a.plans...)
	}
	plans, err := claims.Plan(s.state.Add(reserved), s.cfg.Networks, uid, req.ID, t.netns, req.Joins)
	if err != nil {
		return nil, err
	}
	plans = claims.Own(plans, claims.Owner{BootID: s.boot, Pid: req.Pid, Start: t.start})
	var fresh []claims.Planned
	for _, p := range plans {
		if !p.Existing {
			fresh = append(fresh, p)
		}
	}
	if s.busy == nil {
		s.busy = map[uint64]*attachment{}
	}
	s.busy[t.netns] = &attachment{uid: uid, id: req.ID, plans: fresh}
	return fresh, nil
}

// checkJoin refuses a join that a stop cancelled or that starts past the attach's budget.
func (s *Server) checkJoin(p claims.Planned, until time.Time) error {
	s.mu.Lock()
	active := s.active(p)
	s.mu.Unlock()
	if !active {
		return errCancelled
	}
	if time.Now().After(until) {
		return errTimedOut
	}
	return nil
}

// active reports whether p's attach is still running and not stopped, and p is still reserved.
// Caller holds mu.
func (s *Server) active(p claims.Planned) bool {
	a := s.busy[p.Netns]
	return a != nil && !a.stopped && slices.Contains(a.plans, p)
}

// finish ends an attach: its netns is free again and its reservations are dropped.
func (s *Server) finish(netns uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.busy, netns)
}

func (s *Server) detach(uid uint32, id string) error {
	s.mu.Lock()
	// Stop an attach still running for this container, including one that only repeats joins.
	// Its reservations stay until it finishes, since its devices are up until then.
	for _, a := range s.busy {
		if a.uid == uid && a.id == id {
			a.stopped = true
		}
	}
	// Records of an attach still running are left to that attach.
	next, dropped := s.state.Drop(uid, id)
	if err := s.commit(next); err != nil {
		s.mu.Unlock()
		return err
	}
	released := s.releaseLocked(dropped)
	var recs []claims.Pending
	for _, rec := range s.state.Pending {
		if rec.UID == uid && rec.ID == id && s.busy[rec.Netns] == nil {
			recs = append(recs, rec)
		}
	}
	s.mu.Unlock()
	s.removeReleased(released)
	return s.retire(recs)
}
