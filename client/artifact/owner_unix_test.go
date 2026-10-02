//go:build unix

package artifact

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
)

// On Unix, TestWriteFileRefusesWorldWritableNonStickyDestination runs this as
// its "owner wiring" subtest. fs_test.go cannot name syscall.Stat_t because it
// also builds on Windows.
func init() { ownerWiringTest = testOwnerWiring }

// testOwnerWiring checks that checkDestinationOwner passes the owner uid that
// statUID reads from the stat result into the owner rule. checkOwnerMode is
// tested on its own; this catches a checkDestinationOwner that ignores the
// directory's real owner.
func testOwnerWiring(t *testing.T) {
	euid := os.Geteuid()
	other := uint32(euid + 1)
	if euid == 0 {
		other = 1
	}
	cases := []struct {
		name   string
		uid    uint32
		refuse bool
	}{
		{"self", uint32(euid), false},
		{"root", 0, false},
		{"other user", other, true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			fi := fakeDirInfo{mode: os.ModeDir | 0o700, sys: &syscall.Stat_t{Uid: tc.uid}}
			if uid, ok := statUID(fi); !ok || uid != uint64(tc.uid) {
				t.Fatalf("statUID(Stat_t{Uid: %d}) = %d, %v; want %d, true", tc.uid, uid, ok, tc.uid)
			}
			err := checkDestinationOwner("/d", fi)
			if !tc.refuse {
				if err != nil {
					t.Fatalf("checkDestinationOwner(owner uid %d) = %v, want nil", tc.uid, err)
				}
				return
			}
			if !errors.Is(err, ErrDestination) || !strings.Contains(err.Error(), "is owned by uid") {
				t.Fatalf("checkDestinationOwner(owner uid %d) = %v, want ErrDestination naming the owner", tc.uid, err)
			}
		})
	}
}
