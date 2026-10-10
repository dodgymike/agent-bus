package main

// The monitor's health row (TUI-20): the bus's own report of its id, build
// version, uptime and health, from client.Health and client.Info (ADMIN-2).
//
// # Source
//
// Both calls go through the TUI's *client.Client, which uses the same pinned
// mutual-TLS transport as every other call (invariant 11). The routes are on
// the bus's unauthenticated allow-list, so no session token is sent, and the
// row shows nothing the bus did not send in those two bodies: no token, no key,
// no invite. This file constructs no HTTP client and builds no request
// (invariant 7).
//
// The monitor reaches these calls through monitorHealthBus, a narrow interface
// satisfied by a runtime type assertion in newMonitorHealth (the monitorLiveBus
// pattern), so participant.go's busClient is unchanged and a roster-only bus
// value still drives the rest of the view; the row then says "not connected".
//
// # Timing
//
// One check is Health followed by Info under ONE context.WithTimeout
// (monitor.callTimeout), run as an asynchronous tea.Cmd on the roster's
// refresh cadence while the view is open, and on r. At most one check is
// outstanding. A call that ignores its deadline blocks only its own goroutine:
// the row keeps the last result and reports how long the check has been
// outstanding. Info is skipped when Health fails, so a dead bus costs one
// deadline per check, not two.
//
// # Failure
//
// A failed check never blanks the row. It reads "UNREACHABLE since <age>
// (<kind>)", where the age runs from the FIRST failure of the current run of
// failures and the kind is the client.Error Kind ("network", "server", ...),
// "timeout" for an expired deadline, or "error" otherwise. The last values
// the bus reported stay on the row with their age.
//
// Every bus-supplied string (status, bus id, version, error detail) goes
// through client.TerminalSafe (safe) in healthRow, before truncation.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// monitorHealthBus is the slice of client/ the health row uses.
type monitorHealthBus interface {
	Health(ctx context.Context) (client.HealthStatus, error)
	Info(ctx context.Context) (client.BusInfo, error)
}

// monitorHealthMsg is the result of one health check.
type monitorHealthMsg struct {
	health    client.HealthStatus
	healthErr error
	info      client.BusInfo
	infoErr   error
}

// monitorHealth is the health row's state. It holds no credential.
type monitorHealth struct {
	bus monitorHealthBus // nil: the bus value offers no Health/Info

	inFlight  time.Time // start of the outstanding check; zero = none
	lastStart time.Time

	checkedAt time.Time // last completed check, success or failure
	okAt      time.Time // last check whose Health call succeeded
	status    client.HealthStatus
	info      client.BusInfo
	hasInfo   bool
	infoErr   string // Info failed on the last check that reached the bus
	infoKind  string

	errMsg    string    // last failure; "" = the last check reached the bus
	errKind   string    // "network", "server", "timeout", "error", ...
	downSince time.Time // first failure of the current run of failures
}

func newMonitorHealth(bus interface{}) monitorHealth {
	var h monitorHealth
	if hb, ok := bus.(monitorHealthBus); ok {
		h.bus = hb
	}
	return h
}

func (mon *monitor) healthDue() bool {
	h := &mon.health
	return h.bus != nil && h.inFlight.IsZero() &&
		(h.lastStart.IsZero() || mon.clock().Sub(h.lastStart) >= mon.refreshEvery)
}

// healthFetch starts one health check under its own deadline, unless one is
// already outstanding or the bus offers no Health/Info. It never blocks.
func (mon *monitor) healthFetch() tea.Cmd {
	h := &mon.health
	if h.bus == nil || !h.inFlight.IsZero() {
		return nil
	}
	now := mon.clock()
	h.inFlight, h.lastStart = now, now
	bus, parent, timeout := h.bus, mon.ctx, mon.callTimeout
	if parent == nil {
		parent = context.Background()
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		var msg monitorHealthMsg
		msg.health, msg.healthErr = bus.Health(ctx)
		if msg.healthErr == nil {
			msg.info, msg.infoErr = bus.Info(ctx)
		}
		return msg
	}
}

// healthFetchIfDue is healthFetch on the refresh cadence.
func (mon *monitor) healthFetchIfDue() tea.Cmd {
	if !mon.healthDue() {
		return nil
	}
	return mon.healthFetch()
}

// healthDone applies one check's result.
func (mon *monitor) healthDone(msg monitorHealthMsg) {
	h := &mon.health
	now := mon.clock()
	h.inFlight = time.Time{}
	h.checkedAt = now
	if msg.healthErr != nil {
		if h.errMsg == "" {
			h.downSince = now
		}
		h.errMsg, h.errKind = msg.healthErr.Error(), errKindOf(msg.healthErr)
		return
	}
	h.errMsg, h.errKind, h.downSince = "", "", time.Time{}
	h.status, h.okAt = msg.health, now
	if msg.infoErr != nil {
		h.infoErr, h.infoKind = msg.infoErr.Error(), errKindOf(msg.infoErr)
		return
	}
	h.info, h.hasInfo = msg.info, true
	h.infoErr, h.infoKind = "", ""
}

// errKindOf names an error's category for the operator: the client.Error
// Kind when there is one, "timeout" for an expired deadline, else "error".
func errKindOf(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var ce *client.Error
	if errors.As(err, &ce) {
		if ce.Kind == client.KindInternal {
			return "internal"
		}
		return string(ce.Kind)
	}
	return "error"
}

// uptime formats the bus's reported uptime in whole seconds.
func uptime(seconds float64) string {
	if seconds < 0 || seconds != seconds { // negative or NaN
		seconds = 0
	}
	// Whole seconds, bounded well inside time.Duration: a float at the
	// int64 limit rounds up to 2^63 and would convert to a negative
	// Duration. +Inf and anything larger read as the bound.
	const maxS = (1<<63 - 1) / int64(time.Second)
	if seconds >= float64(maxS) {
		return age(time.Duration(maxS) * time.Second)
	}
	return age(time.Duration(int64(seconds)) * time.Second)
}

// healthRow is the monitor's health row. Every bus-supplied string in it has
// been through client.TerminalSafe.
func healthRow(s monitorState) monitorRow {
	h := s.health
	label := fmt.Sprintf("%-10s ", "health")
	if h.bus == nil {
		return monitorRow{rowDim, label + "not connected"}
	}
	var parts []string
	warn := false

	// Last values the bus reported, if any.
	var known []string
	if !h.okAt.IsZero() {
		known = append(known, safe(h.status.Status))
		if h.status.Status != "ok" {
			warn = true
		}
	}
	if h.hasInfo {
		known = append(known,
			"bus "+safe(h.info.BusID),
			"version "+safe(h.info.Version),
			"up "+uptime(h.info.UptimeSeconds))
	}

	switch {
	case h.errMsg != "":
		warn = true
		parts = append(parts, fmt.Sprintf("UNREACHABLE since %s (%s): %s",
			age(s.now.Sub(h.downSince)), safe(h.errKind), truncate(safe(h.errMsg), monitorErrMax)))
		if h.okAt.IsZero() {
			parts = append(parts, "never reached")
		} else {
			parts = append(parts, "last ok "+age(s.now.Sub(h.okAt))+" ago: "+strings.Join(known, " · "))
		}
	case h.checkedAt.IsZero():
		parts = append(parts, "not checked yet")
	default:
		parts = append(parts, known...)
		if h.infoErr != "" {
			warn = true
			parts = append(parts, fmt.Sprintf("info failed (%s): %s", safe(h.infoKind), truncate(safe(h.infoErr), monitorErrMax)))
		}
		parts = append(parts, "checked "+age(s.now.Sub(h.checkedAt))+" ago")
	}

	if !h.inFlight.IsZero() {
		out := s.now.Sub(h.inFlight)
		if s.callTimeout > 0 && out > s.callTimeout {
			parts = append(parts, "health check outstanding "+age(out)+", past its "+age(s.callTimeout)+" deadline: the bus is not responding")
			warn = true
		} else {
			parts = append(parts, "checking")
		}
	}

	row := monitorRow{rowPlain, label + strings.Join(parts, " · ")}
	if h.checkedAt.IsZero() {
		row.kind = rowDim
	}
	if warn {
		row.kind = rowWarn
	}
	return row
}
