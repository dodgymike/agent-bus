package client

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDirKeyRingCaseVariants: CaseVariants reports whether a pin or tombstone
// is held under exactly the given spelling, and every held id that differs
// from it only in letter case (SIGN-9-FU-OWNBUS-CASE-REFUSAL).
func TestDirKeyRingCaseVariants(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))

	check := func(id string, wantExact bool, want ...string) {
		t.Helper()
		exact, got, err := ring.CaseVariants(id)
		if err != nil || exact != wantExact || strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("CaseVariants(%q) = %v, %q, %v; want %v, %q", id, exact, got, err, wantExact, want)
		}
	}

	check("bus-o.carol-1", false) // missing store

	if _, err := ring.PinIfAbsent("bus-o.carol-1", pub); err != nil {
		t.Fatal(err)
	}
	check("bus-o.carol-1", true)
	check("BUS-O.carol-1", false, "bus-o.carol-1")
	check("bus-o.CAROL-1", false, "bus-o.carol-1")
	check("bus-o.carol-2", false)

	// Tombstone only.
	if _, _, err := ring.Remove("bus-o.carol-1"); err != nil {
		t.Fatal(err)
	}
	check("BUS-O.carol-1", false, "bus-o.carol-1")
	check("bus-o.carol-1", true)

	// Pin and tombstone under the same spelling are listed once; two
	// spellings are both listed, sorted.
	if _, err := ring.PinIfAbsent("bus-o.carol-1", pub); err != nil {
		t.Fatal(err)
	}
	if _, err := ring.PinIfAbsent("Bus-O.carol-1", pub); err != nil {
		t.Fatal(err)
	}
	check("BUS-O.carol-1", false, "Bus-O.carol-1", "bus-o.carol-1")
	check("Bus-O.carol-1", true, "bus-o.carol-1")

	// A planted non-ASCII name that strings.EqualFold folds to the ASCII id
	// (U+017F LATIN SMALL LETTER LONG S folds to 's') is not a variant.
	if err := os.WriteFile(filepath.Join(ring.Dir(), "bus-o.\u017fam-1.pub"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("bus-o.sam-1", false)

	// A nil ring reports nothing.
	var nilRing *DirKeyRing
	if exact, v, err := nilRing.CaseVariants("BUS-O.carol-1"); exact || v != nil || err != nil {
		t.Fatalf("nil ring: %v %q %v", exact, v, err)
	}
}
