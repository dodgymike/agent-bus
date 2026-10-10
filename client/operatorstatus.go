package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
)

// GET /v1/operator/status (ADMIN-8): in-process counters for an authenticated
// operator. The client half of internal/httpapi/operatorstatus.go.
//
// Every field is an aggregate: a count, a sequence number, a duration, the
// build version or the bus id. The bus sends no id, token, path or
// configuration value on this route, and this decoder refuses a body with any
// key it does not model.

const routeOperatorStatus = "/v1/operator/status"

// operatorStatusOp names this operation in *Error.Op.
const operatorStatusOp = "operator status"

// OperatorStatus is GET /v1/operator/status' answer. A section is nil when the
// bus build does not wire its source (the bus sends JSON null), which is
// different from a section of zeros.
type OperatorStatus struct {
	BusID            string                  `json:"bus_id"`
	Version          string                  `json:"version"`
	UptimeSeconds    float64                 `json:"uptime_seconds"`
	Messages         *OperatorStatusMessages `json:"messages"`
	Agents           *OperatorStatusAgents   `json:"agents"`
	OperatorSessions int                     `json:"operator_sessions"`
	Invites          *OperatorStatusInvites  `json:"invites"`
}

// OperatorStatusMessages is the bus's in-memory message store. OldestSeq and
// HeadSeq are message SEQUENCES, not cursor positions.
type OperatorStatusMessages struct {
	Retained      int    `json:"retained"`
	RetainedBytes int64  `json:"retained_bytes"`
	OldestSeq     uint64 `json:"oldest_seq"`
	HeadSeq       uint64 `json:"head_seq"`
	Dropped       uint64 `json:"dropped"`
}

// OperatorStatusAgents is the enrolment roster size and the number of agent
// sessions held, pending and active together.
type OperatorStatusAgents struct {
	Enrolled int `json:"enrolled"`
	Sessions int `json:"sessions"`
}

// OperatorStatusInvites is the invite table. Retained counts records in any
// state until their retention window passes; it is not a count of usable
// invites. ReplayDiscards is what the bus's startup replay discarded.
type OperatorStatusInvites struct {
	Retained       int                          `json:"retained"`
	ReplayDiscards OperatorStatusInviteDiscards `json:"replay_discards"`
}

// OperatorStatusInviteDiscards counts invite records discarded at replay.
type OperatorStatusInviteDiscards struct {
	Undecodable  int `json:"undecodable"`
	Unattributed int `json:"unattributed"`
	Refused      int `json:"refused"`
	Withdrawn    int `json:"withdrawn"`
	Unremembered int `json:"unremembered"`
}

// The wire shapes. Each implements strictEnvelope, so decodeStrict refuses a
// MISSING key as well as an unknown one, at every level. Sections are decoded
// separately because a strictEnvelope check applies to the top level of the
// value being decoded only.
type operatorStatusWire struct {
	BusID            string          `json:"bus_id"`
	Version          string          `json:"version"`
	UptimeSeconds    float64         `json:"uptime_seconds"`
	Messages         json.RawMessage `json:"messages"`
	Agents           json.RawMessage `json:"agents"`
	OperatorSessions int             `json:"operator_sessions"`
	Invites          json.RawMessage `json:"invites"`
}

func (*operatorStatusWire) requiredResponseFields() []string {
	return []string{"bus_id", "version", "uptime_seconds", "messages", "agents", "operator_sessions", "invites"}
}

type operatorStatusMessagesWire OperatorStatusMessages

func (*operatorStatusMessagesWire) requiredResponseFields() []string {
	return []string{"retained", "retained_bytes", "oldest_seq", "head_seq", "dropped"}
}

type operatorStatusAgentsWire OperatorStatusAgents

func (*operatorStatusAgentsWire) requiredResponseFields() []string {
	return []string{"enrolled", "sessions"}
}

type operatorStatusInvitesWire struct {
	Retained       int             `json:"retained"`
	ReplayDiscards json.RawMessage `json:"replay_discards"`
}

func (*operatorStatusInvitesWire) requiredResponseFields() []string {
	return []string{"retained", "replay_discards"}
}

type operatorStatusDiscardsWire OperatorStatusInviteDiscards

func (*operatorStatusDiscardsWire) requiredResponseFields() []string {
	return []string{"undecodable", "unattributed", "refused", "withdrawn", "unremembered"}
}

// Status reads the bus's counters as the operator. It writes nothing on the
// bus. It establishes or reuses an operator session like every other online
// operator call.
//
// The body is decoded strictly: an unknown key, a missing key, a negative
// count, a non-finite or negative uptime, or a bus id or version outside the
// id alphabet fails the call with KindServer. A 404 is KindVersionSkew: the
// bus predates ADMIN-8.
func (o *Operator) Status(ctx context.Context) (OperatorStatus, error) {
	const op = operatorStatusOp
	ctx, cancel := o.withTimeout(ctx)
	defer cancel()
	var raw json.RawMessage
	if err := o.authed(ctx, op, http.MethodGet, routeOperatorStatus, nil, &raw); err != nil {
		var e *Error
		if errors.As(err, &e) && e.Status == http.StatusNotFound {
			e.Message = "the bus does not serve the operator status route (" + routeOperatorStatus + ")"
			e.Remedy = "the bus predates ADMIN-8; upgrade the bus"
		}
		return OperatorStatus{}, err
	}
	return decodeOperatorStatus(raw)
}

// decodeOperatorStatus is Status' body check, separate so a test can feed it
// bodies directly.
func decodeOperatorStatus(raw []byte) (OperatorStatus, error) {
	const op = operatorStatusOp
	bad := func(what string, cause error) (OperatorStatus, error) {
		return OperatorStatus{}, wrapError(KindServer, op,
			"the bus answered operator status with "+what,
			"check the bus URL and fingerprint point at an agent-bus server built with ADMIN-8", cause)
	}
	var w operatorStatusWire
	if err := decodeStrict(raw, &w); err != nil {
		return bad("a body that is not the expected JSON", err)
	}
	if err := refuseNullFields(raw, "bus_id", "version", "uptime_seconds", "operator_sessions"); err != nil {
		return bad("a body that is not the expected JSON", err)
	}
	if w.BusID == "" || !serverIDPattern.MatchString(w.BusID) {
		return bad("an empty or malformed bus_id", nil)
	}
	if w.Version == "" || !serverIDPattern.MatchString(w.Version) {
		return bad("an empty or malformed version", nil)
	}
	if math.IsNaN(w.UptimeSeconds) || math.IsInf(w.UptimeSeconds, 0) || w.UptimeSeconds < 0 {
		return bad("a negative or non-finite uptime_seconds", nil)
	}
	if w.OperatorSessions < 0 {
		return bad("a negative operator_sessions", nil)
	}
	out := OperatorStatus{
		BusID:            w.BusID,
		Version:          w.Version,
		UptimeSeconds:    w.UptimeSeconds,
		OperatorSessions: w.OperatorSessions,
	}

	if !isJSONNull(w.Messages) {
		var m operatorStatusMessagesWire
		if err := decodeStrict(w.Messages, &m); err != nil {
			return bad("a malformed messages section", err)
		}
		if err := refuseNullFields(w.Messages, m.requiredResponseFields()...); err != nil {
			return bad("a malformed messages section", err)
		}
		if m.Retained < 0 || m.RetainedBytes < 0 {
			return bad("a negative message count", nil)
		}
		v := OperatorStatusMessages(m)
		out.Messages = &v
	}
	if !isJSONNull(w.Agents) {
		var a operatorStatusAgentsWire
		if err := decodeStrict(w.Agents, &a); err != nil {
			return bad("a malformed agents section", err)
		}
		if err := refuseNullFields(w.Agents, a.requiredResponseFields()...); err != nil {
			return bad("a malformed agents section", err)
		}
		if a.Enrolled < 0 || a.Sessions < 0 {
			return bad("a negative agent count", nil)
		}
		v := OperatorStatusAgents(a)
		out.Agents = &v
	}
	if !isJSONNull(w.Invites) {
		var iw operatorStatusInvitesWire
		if err := decodeStrict(w.Invites, &iw); err != nil {
			return bad("a malformed invites section", err)
		}
		if err := refuseNullFields(w.Invites, "retained"); err != nil {
			return bad("a malformed invites section", err)
		}
		var d operatorStatusDiscardsWire
		if err := decodeStrict(iw.ReplayDiscards, &d); err != nil {
			return bad("a malformed invites.replay_discards section", err)
		}
		if err := refuseNullFields(iw.ReplayDiscards, d.requiredResponseFields()...); err != nil {
			return bad("a malformed invites.replay_discards section", err)
		}
		if iw.Retained < 0 || d.Undecodable < 0 || d.Unattributed < 0 || d.Refused < 0 || d.Withdrawn < 0 || d.Unremembered < 0 {
			return bad("a negative invite count", nil)
		}
		out.Invites = &OperatorStatusInvites{Retained: iw.Retained, ReplayDiscards: OperatorStatusInviteDiscards(d)}
	}
	return out, nil
}

// refuseNullFields fails when any named key of the JSON object obj is the
// literal null. encoding/json leaves a non-pointer field untouched for null,
// so without this a null count would decode as 0, which is the null-vs-zero
// confusion the route is designed to avoid. Presence is decodeStrict's job;
// an absent key is not reported here.
func refuseNullFields(obj []byte, keys ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(obj, &fields); err != nil {
		return err
	}
	for _, k := range keys {
		if v, ok := fields[k]; ok && isJSONNull(v) {
			return fmt.Errorf("field %q is null", k)
		}
	}
	return nil
}

// isJSONNull reports whether a raw value is the JSON literal null. A required
// key is checked for PRESENCE by decodeStrict before this runs, so an absent
// section never reaches here as an empty RawMessage.
func isJSONNull(r json.RawMessage) bool {
	return string(bytes.TrimSpace(r)) == "null"
}
