// Package crashinject is TEST SUPPORT ONLY: the shared crash-injection harness
// for durability tests that must SIGKILL a child process at a chosen point in
// the WAL's two-phase write path and then assert what recovery yields.
//
// # WHY IT IS A PACKAGE AND NOT A _test.go FILE
//
// It started life in internal/ack/crash_ack8_test.go (ACK-8). A _test.go file
// is not importable from another package, and ACK-8-FU-HOPBOUNDARY needed the
// same harness from internal/relay. The two options were to copy it — a third
// crash harness beside internal/hub/ack_crash_test.go, with its own copy of the
// "did the child really die of SIGKILL" check free to drift — or to move it
// here. It was MOVED: internal/ack now uses this package too.
//
// # NO PRODUCTION CODE MAY IMPORT THIS PACKAGE
//
// KillOnNth sends SIGKILL to its own process. It is only safe inside a test
// binary's env-gated child. TestNoProductionImport (guard_test.go) walks every
// non-test .go file in the module and fails if one imports this package.
package crashinject
