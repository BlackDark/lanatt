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

func tempFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "netns")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestStopAfterCompleteRemovesThroughHeldNetns(t *testing.T) {
	s := reserveServer(t)
	var removed []string
	s.remove = func(rec claims.Pending) (bool, error) {
		removed = append(removed, rec.Token)
		return true, nil
	}
	_, rec := intendOne(t, s, "c1", "10.254.1.2", "02:00:00:00:00:02", 1)
	f := tempFile(t)
	if err := s.complete(1, f); err != nil {
		t.Fatal(err)
	}
	if s.held[1] != f {
		t.Fatal("complete did not hold the netns")
	}
	if err := s.detach(1000, "c1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []string{rec.Token}) || s.held[1] != nil {
		t.Fatalf("removed %v, held %v", removed, s.held)
	}
}

func TestCompleteClosesFdOfHeldNetns(t *testing.T) {
	s := reserveServer(t)
	first, second := tempFile(t), tempFile(t)
	s.held = map[uint64]*os.File{1: first}
	if _, err := s.reserve(1000, attachReq("c1", "10.254.1.2", "02:00:00:00:00:02"), target{netns: 1, start: "1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.complete(1, second); err != nil {
		t.Fatal(err)
	}
	if s.held[1] != first {
		t.Fatal("held netns replaced")
	}
	if err := second.Close(); err == nil {
		t.Fatal("second fd not closed")
	}
}

func TestServerCloseClosesHeldNetns(t *testing.T) {
	s, f, _ := heldServer(t, heldClaim("c1", "tok1"))
	s.Close()
	if s.held != nil {
		t.Fatalf("held not cleared: %v", s.held)
	}
	if err := f.Close(); err == nil {
		t.Fatal("held netns fd not closed")
	}
}
