package daemon

import (
	"os"
	"syscall"
	"testing"
)

func TestDupCloexecSetsCloseOnExec(t *testing.T) {
	f, err := os.Open("/proc/self/ns/net")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dup, err := dupCloexec(f)
	if err != nil {
		t.Fatal(err)
	}
	defer dup.Close()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, dup.Fd(), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	if flags&syscall.FD_CLOEXEC == 0 {
		t.Fatal("duplicate is inherited by exec")
	}
}
