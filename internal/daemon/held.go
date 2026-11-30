package daemon

import (
	"fmt"
	"log"
	"os"
	"slices"
	"syscall"

	"lanatt/internal/claims"
)

// hold keeps ns open for the claims in netns. It reports whether it took ns: not when the netns
// is already held, or when a stop dropped its claims first.
func (s *Server) hold(netns uint64, ns *os.File) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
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
		fd, err := syscall.Dup(int(f.Fd()))
		if err != nil {
			log.Printf("netns %d: devices of dropped claims left to the netns: %v", netns, err)
			continue
		}
		out = append(out, release{ns: os.NewFile(uintptr(fd), f.Name()), claims: byNetns[netns]})
	}
	return out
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
			if _, err := s.removeDevice(claims.Pending{Claim: c, Token: c.Token}, r.ns); err != nil {
				log.Printf("claim %s %s: device left to its netns: %v", claims.ShortID(c.ID), claims.Addresses(c), err)
			}
		}
		r.ns.Close()
	}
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
		if s.held == nil {
			s.held = map[uint64]*os.File{}
		}
		s.held[c.Netns] = ns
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
