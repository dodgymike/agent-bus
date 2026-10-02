package hub

import "testing"

// TestSetWaiterParkedHookNilStoresNil pins that SetWaiterParkedHook(nil) clears
// the hook rather than storing a pointer to a nil func (LIVE-26; the defect LIVE-24 fixed
// for the liveness hook). A reader that checked only the pointer would otherwise
// call a nil func and panic.
func TestSetWaiterParkedHookNilStoresNil(t *testing.T) {
	// Start from a known-clear hook and put back whatever was there.
	orig := waiterParkedHook.Swap(nil)
	t.Cleanup(func() { waiterParkedHook.Store(orig) })

	fired := 0
	restoreSet := SetWaiterParkedHook(func() { fired++ })
	got := waiterParkedHook.Load()
	if got == nil || *got == nil {
		t.Fatalf("SetWaiterParkedHook(fn): hook not installed (ptr nil=%v)", got == nil)
	}
	(*got)()
	if fired != 1 {
		t.Fatalf("installed hook fired %d times, want 1", fired)
	}

	restoreNil := SetWaiterParkedHook(nil)
	if p := waiterParkedHook.Load(); p != nil {
		t.Fatalf("SetWaiterParkedHook(nil) stored a non-nil pointer (nil func inside: %v); want a nil pointer", *p == nil)
	}

	// restore from the nil install puts the previous hook back.
	restoreNil()
	if p := waiterParkedHook.Load(); p != got {
		t.Fatalf("restore after SetWaiterParkedHook(nil) did not reinstate the previous hook")
	}

	// restore from the first install returns to the cleared state, still a nil pointer.
	restoreSet()
	if p := waiterParkedHook.Load(); p != nil {
		t.Fatalf("restore to the original cleared hook left a non-nil pointer")
	}
}
