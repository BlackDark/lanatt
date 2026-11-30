package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"lanatt/internal/claims"
)

// heldServer has claims in netns 1, held open by a stand-in file, and records each removal's token.
func heldServer(t *testing.T, cs ...claims.Claim) (*Server, *os.File, *[]string) {
	t.Helper()
	s := reserveServer(t)
	s.state = claims.State{Claims: cs}
	f, err := os.Create(filepath.Join(t.TempDir(), "netns"))
	if err != nil {
		t.Fatal(err)
	}
	s.held = map[uint64]*os.File{1: f}
	var removed []string
	s.remove = func(rec claims.Pending) (bool, error) {
		removed = append(removed, rec.Token)
		return true, nil
	}
	return s, f, &removed
}

func heldClaim(id, token string) claims.Claim {
	return claims.Claim{ID: id, UID: 1000, Netns: 1, Network: "a", BootID: "boot", Token: token}
}

func TestDetachRemovesDeviceThroughHeldNetns(t *testing.T) {
	s, f, removed := heldServer(t, heldClaim("c1", "tok1"))
	if err := s.detach(1000, "c1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*removed, []string{"tok1"}) {
		t.Fatalf("removed %v, want tok1", *removed)
	}
	if s.held[1] != nil {
		t.Fatal("netns still held after its last claim went")
	}
	if err := f.Close(); err == nil {
		t.Fatal("held netns not closed")
	}
}

func TestDetachKeepsNetnsHeldForPod(t *testing.T) {
	s, _, removed := heldServer(t, heldClaim("c1", "tok1"), heldClaim("c2", "tok2"))
	if err := s.detach(1000, "c1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*removed, []string{"tok1"}) {
		t.Fatalf("removed %v, want only tok1", *removed)
	}
	if s.held[1] == nil {
		t.Fatal("netns released while another container's claim uses it")
	}
}

func TestDetachSkipsClaimWithoutToken(t *testing.T) {
	s, _, removed := heldServer(t, heldClaim("c1", ""))
	if err := s.detach(1000, "c1"); err != nil {
		t.Fatal(err)
	}
	if len(*removed) != 0 || s.held[1] != nil {
		t.Fatalf("removed %v, held %v", *removed, s.held)
	}
}

func TestPruneRemovesDeviceBeforePlanning(t *testing.T) {
	// No owner recorded, so admission prunes the claim.
	s, _, removed := heldServer(t, heldClaim("c1", "tok1"))
	if _, err := s.reserve(1000, attachReq("c2", "10.254.1.3", "02:00:00:00:00:03"), target{netns: 2, start: "1"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*removed, []string{"tok1"}) || s.held[1] != nil {
		t.Fatalf("removed %v, held %v", *removed, s.held)
	}
}

func TestHoldRefusesNetnsWithoutClaim(t *testing.T) {
	s, f, _ := heldServer(t, heldClaim("c1", "tok1"))
	if s.hold(1, f) {
		t.Fatal("netns held twice")
	}
	if s.hold(2, f) {
		t.Fatal("held a netns no claim is in")
	}
}
