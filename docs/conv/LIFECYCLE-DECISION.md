# CONV-LIFECYCLE — decision

Task: `fe5d14d5` (CONV-LIFECYCLE). Decision task. Ruled 2026-09-08 by the orchestrator; reported to
the operator for veto. Reads with CONV-SUCCESSION (`422be55b`), which is ruled `CONVERSATION_EXPIRES`
against this document — the two are one coherent choice.

## Rulings (machine-readable, one per line)

RULING_END: EXPIRING
RULING_LEAVE: REMOVAL_ONLY
RULING_EVICT: a conversation is evicted when it has been IDLE — no send to it and no membership change — for longer than the conversation idle TTL (proposed 720h / 30 days, a server constant); ANY send or membership change to it resets the idle clock and RETAINS it. Eviction removes the conversation record and its membership records; a subsequent send to an evicted id is an ordinary unknown-id 404 (byte-identical to a non-member 404, per the CONV-SEND-BY-ID authz ruling). The hard `MaxConversations` ceiling (65536) and the per-peer `CONV-PEERQUOTA` bound remain in force above this; idle expiry is what keeps HONEST use from ever approaching them.

## Reasoning

**RULING_END = EXPIRING (not CLOSEABLE-only, not RETAINED_FOREVER).**
- `RETAINED_FOREVER` is rejected outright: the task's own point is that a conversation never collected
  is unbounded state from HONEST use — the honest-traffic twin of the adversarial bound in
  CONV-PEERQUOTA. An unbounded honest path is a defect regardless of adversaries.
- `CLOSEABLE` alone does not bound state: it depends on a participant remembering to close, and the
  frozen-creator case in CONV-SUCCESSION produces conversations that no one is even AUTHORIZED to
  close. A bound that relies on voluntary action is not a bound.
- `EXPIRING` bounds state automatically and needs no new authorization concept: the server collects
  what has gone idle. It also RESOLVES the CONV-SUCCESSION frozen-creator problem without an admin
  escape hatch or a succession-transfer rule — a frozen conversation simply goes idle and is
  collected. This is why the two tasks are ruled together.
- Explicit close MAY be added later as a convenience (an early-collect of a conversation the creator
  is done with), but it is NOT required for the bound and is out of scope here. The bound is expiry.

**RULING_LEAVE = REMOVAL_ONLY (no self-leave).**
- The operator specified only that the creator or an admin may CHANGE the recipient list
  (CONV-AUTHZ-CREATOR). Self-departure is a DIFFERENT authorization concept the operator did not ask
  for, and it would be the sole membership change a non-creator could make — a deliberate exception
  worth avoiding unless needed. "Simple beats clever" (invariant 8): do not invent an authz path.
- With EXPIRING lifecycle the use case for self-leave is already served: an agent that wants out
  stops sending; if every participant does, the conversation expires. No principal is stranded.
- If the operator later wants explicit self-leave, it is a clean additive change (a new
  `convmember` change kind authorised for the departing principal on its OWN row only) and would be
  recorded as the stated exception to CONV-AUTHZ-CREATOR at that time.

## Resulting per-bus state bound under HONEST use

Let `R` = the aggregate rate of NEW conversation creation across all local agents (conversations/hour)
and `T` = the idle TTL in hours (proposed 720). A conversation occupies state only while it is within
`T` of its last activity. Under honest use the number of live conversation records is therefore
bounded by the number created-or-touched within the trailing `T` window:

    live_conversations  ≤  R × T   (and hard-capped at MaxConversations = 65536)

So honest steady-state memory is `O(creation_rate × TTL)`, not `O(all conversations ever)`. With the
proposed `T = 720h`, a bus sustaining even 10 new conversations/hour holds ≤ 7200 records — an order
of magnitude under the 65536 ceiling — and a bus that goes quiet drains to zero within 30 idle days.
The membership-record count is bounded the same way (each evicted conversation takes its `convmember`
rows with it). This is the honest-use bound the task requires.

## Reported to operator

The two questions the operator did not specify are answered conservatively:
1. Conversations EXPIRE on idleness (30-day TTL proposed); they are not retained forever and do not
   require an explicit close to be collected.
2. Participants may NOT self-leave; removal is creator/admin-only (unchanged from CONV-AUTHZ-CREATOR).

Operator can veto either: e.g. choose CLOSEABLE-plus-EXPIRING, a different TTL, or authorise
self-leave as the stated CONV-AUTHZ-CREATOR exception. The TTL value (720h) is a proposed constant,
not a load-bearing part of the ruling — only "EXPIRING" is.
