package daemon

import (
	"fmt"
	"log"
	"os"
	"slices"
	"syscall"

	"lanatt/internal/claims"
)

// holdLocked owns ns: it closes ns when netns is already held or has no claim.
func (s *Server) holdLocked(netns uint64, ns *os.File) {
	if s.held[netns] != nil || !s.claimedLocked(netns) {
		ns.Close()
		return
	}
	if s.held == nil {
		s.held = map[uint64]*os.File{}
	}
	s.held[netns] = ns
}

func (s *Server) claimedLocked(netns uint64) bool {
	return slices.ContainsFunc(s.state.Claims, func(c claims.Claim) bool { return c.Netns == netns })
}

type release struct {
	ns     *os.File
	claims []claims.Claim
}

// releaseLocked hands out the held netns of dropped claims. A netns other claims still use, as in
// a pod, stays held and is handed out as a duplicate.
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
		if !s.claimedLocked(netns) {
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

// ForkLock keeps a concurrent exec from inheriting the fd between the dup and the flag, as package
// os does.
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

func (s *Server) removeClaimed(ns *os.File, c claims.Claim) error {
	rec := claims.Pending{Claim: c, Token: c.Token}
	if s.remove != nil {
		_, err := s.remove(rec)
		return err
	}
	return deleteClaimed(ns, rec)
}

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

func openOwnerNetns(c claims.Claim) (*os.File, error) {
	ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", c.OwnerPid))
	if err != nil {
		return nil, err
	}
	if err := checkOwnerNetns(c, ns); err != nil {
		ns.Close()
		return nil, err
	}
	return ns, nil
}

// The start time is read after the open, so a reused pid cannot pass with its own netns.
func checkOwnerNetns(c claims.Claim, ns *os.File) error {
	id, err := fileNsID(ns)
	if err != nil {
		return err
	}
	if id.ino != c.Netns {
		return fmt.Errorf("owner %d is in netns %d, not %d", c.OwnerPid, id.ino, c.Netns)
	}
	if start, err := startTime(c.OwnerPid); err != nil || start != c.OwnerStart {
		return fmt.Errorf("owner %d is gone", c.OwnerPid)
	}
	return nil
}
