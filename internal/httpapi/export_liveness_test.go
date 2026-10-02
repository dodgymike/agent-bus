package httpapi

// SetLivenessParkedHook exposes setLivenessParkedHook to package httpapi_test.
// This file is compiled only into the test binary, so production code has no
// way to install the hook.
func SetLivenessParkedHook(fn func()) (restore func()) { return setLivenessParkedHook(fn) }
