package daemon

import (
	"fmt"
	"log"
	"os"
	"slices"
	"syscall"

	"lanatt/internal/claims"
)

// holdLocked keeps ns open for the claims in netns. It reports whether it took ns: not when the
// netns is already held or has no claim. Caller holds mu.
func (s *Server) holdLocked(netns uint64, ns *os.File) bool {
	if s.held[netns] != nil || !s.claimed(netns) {
		return false
	}
	if s.held == nil {
		s.held = map[uint64]*os.File{}
	}
	s.held[netns] = ns
	return true
}

// claimed reports whether a claim is in netns. Caller holds mu.
func (s *Server) claimed(netns uint64) bool {
	return slices.ContainsFunc(s.state.Claims, func(c claims.Claim) bool { return c.Netns == netns })
}

// release is a held netns and the dropped claims whose devices are removed through it.
type release struct {
	ns     *os.File
	claims []claims.Claim
}

// releaseLocked hands out the held netns of dropped claims. A netns other claims still use, as in
// a pod, stays held and is handed out as a duplicate. Caller holds mu.
func (s *Server) releaseLocked(dropped []claims.Claim) []release {
	var order []uint64
	byNetns := map[uint64][]claims.Claim{}
	for _, c := range dropped {
		if byNetns[c.Netns] == nil {
			order = append(order, c.Netns)
		}
		byNetns[c.Netns] = append(byNetns[c.Netns], c)
	}
	var out []release
	for _, netns := range order {
		f := s.held[netns]
		if f == nil {
			continue
		}
		if !s.claimed(netns) {
			delete(s.held, netns)
			out = append(out, release{ns: f, claims: byNetns[netns]})
			continue
		}
		dup, err := dupCloexec(f)
		if err != nil {
			log.Printf("netns %d: devices of dropped claims left to the netns: %v", netns, err)
			continue
		}
		out = append(out, release{ns: dup, claims: byNetns[netns]})
	}
	return out
}

// dupCloexec duplicates f close-on-exec. ForkLock keeps a concurrent exec from inheriting the fd
// between the dup and the flag, as package os does.
func dupCloexec(f *os.File) (*os.File, error) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), f.Name()), nil
}

// removeReleased removes each released claim's device and closes the netns. The netns can
// outlive its workload, for example while orphaned TCP sockets retransmit, and its device would
// hold the MAC and address on the parent until then (ADR-0007). A device that is not removed
// is logged and goes with its netns.
func (s *Server) removeReleased(rs []release) {
	for _, r := range rs {
		for _, c := range r.claims {
			if c.Token == "" {
				continue
			}
			if err := s.removeClaimed(r.ns, c); err != nil {
				log.Printf("claim %s %s: device left to its netns: %v", claims.ShortID(c.ID), claims.Addresses(c), err)
			}
		}
		r.ns.Close()
	}
}

// removeClaimed deletes c's device in ns. s.remove stands in for the kernel in tests.
func (s *Server) removeClaimed(ns *os.File, c claims.Claim) error {
	rec := claims.Pending{Claim: c, Token: c.Token}
	if s.remove != nil {
		_, err := s.remove(rec)
		return err
	}
	return deleteClaimed(ns, rec)
}

// holdLive reopens the netns of each live claim after a restart, through its owner.
func (s *Server) holdLive() {
	for _, c := range s.state.Claims {
		if s.held[c.Netns] != nil {
			continue
		}
		ns, err := openOwnerNetns(c)
		if err != nil {
			log.Printf("claim %s %s: netns not held, a stop leaves its device to the netns: %v", claims.ShortID(c.ID), claims.Addresses(c), err)
			continue
		}
		s.holdLocked(c.Netns, ns)
	}
}

// openOwnerNetns opens c's netns through its owner, then checks that the owner is the same process.
func openOwnerNetns(c claims.Claim) (*os.File, error) {
	ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", c.OwnerPid))
	if err != nil {
		return nil, err
	}
	id, err := fileNsID(ns)
	if err == nil && id.ino != c.Netns {
		err = fmt.Errorf("owner %d is in netns %d, not %d", c.OwnerPid, id.ino, c.Netns)
	}
	if start, serr := startTime(c.OwnerPid); err == nil && (serr != nil || start != c.OwnerStart) {
		err = fmt.Errorf("owner %d is gone", c.OwnerPid)
	}
	if err != nil {
		ns.Close()
		return nil, err
	}
	return ns, nil
}
