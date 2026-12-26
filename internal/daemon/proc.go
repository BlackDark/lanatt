package daemon

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"

	"lanatt/internal/claims"
)

// target is the workload netns, held open so a reused pid cannot redirect the join.
type target struct {
	ns    *os.File
	netns uint64
	start string
}

// openTarget refuses a pid that sits in the daemon's netns, or that the caller does not own
// unless anyOwner is set.
func openTarget(uid uint32, pid int, anyOwner bool) (target, error) {
	if pid <= 0 {
		return target{}, errors.New("pid is missing")
	}
	before, err := startTime(pid)
	if err != nil {
		return target{}, err
	}
	ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
	if err != nil {
		return target{}, err
	}
	t, err := checkTarget(uid, pid, ns, before, anyOwner)
	if err != nil {
		ns.Close()
		return target{}, err
	}
	t.start = before
	return t, nil
}

func checkTarget(uid uint32, pid int, ns *os.File, before string, anyOwner bool) (target, error) {
	uids, err := procUIDs(pid)
	if err != nil {
		return target{}, err
	}
	// Same start time after the open means the fd belongs to the process whose owner we read.
	if after, err := startTime(pid); err != nil || after != before {
		return target{}, fmt.Errorf("pid %d changed while being checked", pid)
	}
	if !anyOwner && !allUIDsMatch(uids, uid) {
		return target{}, fmt.Errorf("pid %d is not owned by uid %d", pid, uid)
	}
	id, err := fileNsID(ns)
	if err != nil {
		return target{}, err
	}
	self, err := nsID("/proc/self/ns/net")
	if err != nil {
		return target{}, err
	}
	if id == self {
		return target{}, errors.New("target is the host netns")
	}
	return target{ns: ns, netns: id.ino}, nil
}

type nsKey struct{ dev, ino uint64 }

func nsID(path string) (nsKey, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nsKey{}, err
	}
	return statKey(path, fi)
}

func fileNsID(f *os.File) (nsKey, error) {
	fi, err := f.Stat()
	if err != nil {
		return nsKey{}, err
	}
	return statKey(f.Name(), fi)
}

func statKey(path string, fi os.FileInfo) (nsKey, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nsKey{}, fmt.Errorf("%s: no inode", path)
	}
	return nsKey{dev: uint64(st.Dev), ino: st.Ino}, nil
}

// procUIDs returns the real, effective, saved, and filesystem host UIDs of pid.
func procUIDs(pid int) ([4]uint32, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return [4]uint32{}, err
	}
	defer f.Close()
	uids, err := parseProcUIDs(f)
	if err != nil {
		return [4]uint32{}, fmt.Errorf("pid %d: %w", pid, err)
	}
	return uids, nil
}

func parseProcUIDs(r io.Reader) ([4]uint32, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 || fields[0] != "Uid:" {
			continue
		}
		if len(fields) < 5 {
			return [4]uint32{}, errors.New("short Uid line")
		}
		var uids [4]uint32
		for i := range uids {
			u, err := strconv.ParseUint(fields[i+1], 10, 32)
			if err != nil {
				return [4]uint32{}, err
			}
			uids[i] = uint32(u)
		}
		return uids, nil
	}
	if err := sc.Err(); err != nil {
		return [4]uint32{}, err
	}
	return [4]uint32{}, errors.New("no Uid line")
}

func allUIDsMatch(uids [4]uint32, uid uint32) bool {
	return uids[0] == uid && uids[1] == uid && uids[2] == uid && uids[3] == uid
}

// startTime is field 22 of /proc/pid/stat; it tells a reused pid apart.
func startTime(pid int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	s := string(data)
	end := strings.LastIndexByte(s, ')')
	if end < 0 {
		return "", fmt.Errorf("pid %d: bad stat", pid)
	}
	// Fields after the command start at field 3, so start time is index 19 here.
	fields := strings.Fields(s[end+1:])
	if len(fields) < 20 {
		return "", fmt.Errorf("pid %d: short stat", pid)
	}
	return fields[19], nil
}

// BootID identifies this boot; a claim from another boot cannot be live.
func BootID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(data)), err
}

// DeadReason says why c is not held by a live workload, or "" when it is.
func DeadReason(c claims.Claim, boot string) string {
	if c.OwnerPid == 0 || c.OwnerStart == "" {
		return "no owner recorded"
	}
	if c.BootID != boot {
		return "other boot"
	}
	start, err := startTime(c.OwnerPid)
	if err != nil {
		return "owner gone"
	}
	if start != c.OwnerStart {
		return "owner pid reused"
	}
	// Open first, then recheck the start time: the inode must belong to the same process.
	ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", c.OwnerPid))
	if err != nil {
		return "owner gone"
	}
	defer ns.Close()
	id, err := fileNsID(ns)
	if err != nil {
		return "owner gone"
	}
	if after, err := startTime(c.OwnerPid); err != nil {
		return "owner gone"
	} else if after != start {
		return "owner pid reused"
	}
	if id.ino != c.Netns {
		return "netns changed"
	}
	return ""
}

// LiveClaim is the Prune predicate; `lanatt claims` uses DeadReason too, so both agree.
func LiveClaim(boot string) func(claims.Claim) bool {
	return func(c claims.Claim) bool { return DeadReason(c, boot) == "" }
}

// OwnerComm is the command name of pid, or "" when it cannot be read.
func OwnerComm(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
