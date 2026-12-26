package daemon

import (
	"strings"
	"testing"
)

func TestParseProcUIDsAndMatch(t *testing.T) {
	cases := map[string]struct {
		status    string
		uid       uint32
		wantErr   bool
		wantMatch bool
	}{
		"matching process":  {"Name:\tsleep\nUid:\t1000\t1000\t1000\t1000\n", 1000, false, true},
		"setuid root":       {"Uid:\t1000\t0\t0\t0\n", 1000, false, false},
		"saved setuid root": {"Uid:\t1000\t1000\t0\t1000\n", 1000, false, false},
		"fsuid root":        {"Uid:\t1000\t1000\t1000\t0\n", 1000, false, false},
		"different owner":   {"Uid:\t1001\t1001\t1001\t1001\n", 1000, false, false},
		"short Uid line":    {"Uid:\t1000\t1000\n", 1000, true, false},
		"missing Uid line":  {"Name:\tsleep\nPid:\t42\n", 1000, true, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			uids, err := parseProcUIDs(strings.NewReader(c.status))
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if err != nil {
				return
			}
			if got := allUIDsMatch(uids, c.uid); got != c.wantMatch {
				t.Errorf("allUIDsMatch(%v, %d) = %v, want %v", uids, c.uid, got, c.wantMatch)
			}
		})
	}
}
