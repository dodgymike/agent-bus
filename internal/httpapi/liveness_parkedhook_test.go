package httpapi

import "testing"

// TestSetLivenessParkedHookNilClears (LIVE-24): installing a nil hook clears
// it. Before the fix setLivenessParkedHook(nil) stored a pointer to a nil func,
// so Load() returned non-nil and handleLivenessWait called (*fn)() on nil and
// panicked. The restore funcs put back exactly what was there before.
func TestSetLivenessParkedHookNilClears(t *testing.T) {
	if livenessParkedHook.Load() != nil {
		t.Fatal("fixture: a liveness parked hook is already installed")
	}
	called := 0
	restoreOuter := setLivenessParkedHook(func() { called++ })
	defer restoreOuter()

	restoreNil := setLivenessParkedHook(nil)
	if p := livenessParkedHook.Load(); p != nil {
		t.Fatalf("after setLivenessParkedHook(nil), Load() = %p (pointer to a nil func: %v), want nil", p, *p == nil)
	}

	restoreNil()
	p := livenessParkedHook.Load()
	if p == nil || *p == nil {
		t.Fatal("restore did not reinstall the previous hook")
	}
	(*p)()
	if called != 1 {
		t.Fatalf("the restored hook ran %d times, want 1", called)
	}

	restoreOuter()
	if livenessParkedHook.Load() != nil {
		t.Fatal("the outer restore did not clear the hook")
	}
}
