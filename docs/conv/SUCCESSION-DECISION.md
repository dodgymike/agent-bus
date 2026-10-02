# CONV-SUCCESSION — decision

Task: `422be55b` (CONV-SUCCESSION). Decision task raised by the CONSEQUENCE of the operator's
creator-only mutation rule. Ruled 2026-09-08 by the orchestrator; reported to the operator for veto.
Reads with CONV-LIFECYCLE (`fe5d14d5`), ruled `RULING_END: EXPIRING` — this ruling depends on it.

## Ruling (machine-readable)

RULING: CONVERSATION_EXPIRES

## Reasoning

When the creator's fully-qualified agent id disappears — the agent never re-enrols, or its name
suffix advanced so `<bus>.planner-3` is gone and `<bus>.planner-4` is a DIFFERENT principal — a
creator-only mutation rule leaves the conversation PERMANENTLY FROZEN: no principal is authorised to
add or remove anyone. The problem to solve is the unbounded retained state that frozen conversation
represents, NOT the frozenness itself (an immutable membership list is a coherent state).

`CONVERSATION_EXPIRES` is the ruling: a frozen conversation is collected by the CONV-LIFECYCLE idle
expiry like any other. It goes idle (a creator-gone conversation receives no new sends once its
participants drift off), and the server evicts it after the idle TTL. This is chosen over the
alternatives because:

- **vs `ADMIN_ESCAPE_HATCH`** — that ruling would make the admin principal LOAD-BEARING: CONV could
  not be considered complete on the creator arm alone, and INVMINT-2 would move onto CONV's critical
  path (see below). Expiry remedies the frozen creator with machinery that ALREADY has to exist
  (the honest-use bound), buying nothing extra and adding no new dependency. The admin arm remains a
  genuine convenience for prompt cleanup, not a correctness requirement.
- **vs `SUCCESSION_TRANSFER`** — inventing a rule by which creator rights transfer is a NEW
  authorization concept the operator did not ask for, and every candidate rule (by name, by seniority,
  by first-added) either re-introduces the suffix-advance identity hazard or picks a winner
  arbitrarily. "Simple beats clever" (invariant 8): do not invent succession authz.
- **vs `FROZEN_BY_DESIGN`** — acceptable on the authorization axis (immutable membership is fine), but
  it does NOT answer what bounds the retained state, which is the actual defect. Expiry does. So the
  membership IS frozen by design until eviction, AND the state is bounded — expiry is the superset
  answer.

## Suffix-advance case (explicit, per definition-of-done item 2)

A re-enrolled agent whose suffix ADVANCED does NOT inherit creator rights. Creator identity is the
full fully-qualified id captured at conversation creation — `<bus>.<name>-<suffix>` — compared
exactly. `<bus>.planner-4` is a different principal from `<bus>.planner-3` (invariant 2: ids are fully
qualified; invariant 1: ids/ suffixes are never reused), so the mutation-authorization check fails for
the new agent exactly as it does for a stranger. There is no by-name inheritance. Under this ruling
that conversation is simply frozen-then-expired; the new suffix gains nothing by sharing a name.

## INVMINT-2 dependency (definition-of-done item 1)

**INVMINT-2 is NOT on CONV's critical path under this ruling.** Because the frozen-creator remedy is
expiry (CONV-LIFECYCLE) and not the admin escape hatch, CONV is complete on the creator arm alone;
the admin membership arm (CONV-AUTHZ-ADMIN, `70dd573a`) and the admin principal it needs (INVMINT-2,
P3, itself blocked by INVMINT-1) remain OPTIONAL convenience work, not correctness prerequisites. Had
this been ruled `ADMIN_ESCAPE_HATCH`, INVMINT-2 would have become load-bearing and CONV could not
close without it — the operator should note that this ruling is specifically what keeps INVMINT-2 off
the critical path, and vetoing toward `ADMIN_ESCAPE_HATCH` puts it back on.

## Reported to operator

The creator-disappears case is handled by expiry, not by an admin or a succession rule. This keeps
the admin principal (INVMINT-2) optional. Operator can veto toward `ADMIN_ESCAPE_HATCH` (accepting
INVMINT-2 as load-bearing) or `SUCCESSION_TRANSFER` (a new authz concept) if a frozen conversation
must be recoverable BEFORE its idle TTL elapses.

## 2026-10-02 — the "frozen but sendable" assumption now holds in code

`CONV-DOCS-FU-DEPARTED-MEMBER` closed the gap this ruling assumed away: before it, a conversation
whose creator departed was NOT sendable — the departed creator being a member made every send
`404 unknown recipient`. It now is: departed members (creator included) are SKIPPED rather than
blocking delivery, so a creator-gone conversation stays usable by its remaining members, membership
simply frozen until it is collected by expiry, exactly as this ruling's reasoning assumed. See
`DECISIONS.md`'s `CONV-DOCS-FU-DEPARTED-MEMBER` entry (2026-10-02) for the mechanism.
