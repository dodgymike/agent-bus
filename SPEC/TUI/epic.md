# EPIC TUI — TUI: a user-facing TERMINAL interface — administrate, monitor, and communicate as a person

[← all epics](../../SPEC.md)

**8 open / 53 total.** Full records live in `SPEC/TUI/<task>/task.md`.

_Relations (real)_ are authoritative edges from the Spec Server. _Referenced (derived)_ are guesses parsed out of description free text — useful, but not a dependency list.

## Open tasks (8)

| Key | Title | Status | Prio | Task | Relations (real) | Referenced (derived) |
| --- | --- | --- | --- | --- | --- | --- |
| SIGN-9-FU-TUI-QUARANTINE | SIGN-9-FU-TUI-QUARANTINE: show quarantined message count in the TUI | todo | P2 | [task.md](SIGN-9-FU-TUI-QUARANTINE--718f0b7c/task.md) | follow-up [37d8fd74-5338-4c0c-8ab3-936832336e62](../SIGN/SIGN-recipients-verify-message-signatures-on-receive-wai--37d8fd74/task.md) | — |
| TUI-19-DEPLOY | TUI-19-DEPLOY: rebuild + redeploy bus and every agent's CLI/TUI, then verify conversation… | todo | P2 | [task.md](TUI-19-DEPLOY--74a92b82/task.md) | follow-up of [TUI-19](TUI-19--8228d24a/task.md) | [TUI-19](TUI-19--8228d24a/task.md) |
| 4eef3dc6-32ac-45de-a84f-36149f2045db | TUI non-member marker skips broadcasts; revisit once SIGN-3 allows relayed broadcasts wit… | blocked | P3 | [task.md](TUI-non-member-marker-skips-broadcasts-revisit-once-SIGN--4eef3dc6/task.md) | blocked by [SIGN-3](../SIGN/SIGN-3--f2daa6bc/task.md)<br>follow-up [TUI-19-FU-NONMEMBERMARKER](TUI-19-FU-NONMEMBERMARKER--cd25d32a/task.md) | [TUI-19-FU-NONMEMBERMARKER](TUI-19-FU-NONMEMBERMARKER--cd25d32a/task.md) [SIGN-3](../SIGN/SIGN-3--f2daa6bc/task.md) |
| TUI-23 | TUI-23: TUI monitor: render node telemetry once ADMIN-C3 lands | blocked | P3 | [task.md](TUI-23--677db9a9/task.md) | blocked by [ADMIN-C3](../ADMIN/ADMIN-C3--ca0653e3/task.md)<br>follow-up of [TUI-4](TUI-4--11898d9b/task.md) | [TUI-4](TUI-4--11898d9b/task.md) [ADMIN-C3](../ADMIN/ADMIN-C3--ca0653e3/task.md) |
| TUI-29-FU-UNASSIGNED-BASE | TUI-29-FU-UNASSIGNED-BASE: an unassigned codepoint still counts as a variation-selector b… | todo | P3 | [task.md](TUI-29-FU-UNASSIGNED-BASE--06a52423/task.md) | follow-up [TUI-29](TUI-29--fb18e182/task.md) | [TUI-29](TUI-29--fb18e182/task.md) [TUI-16-FU-VSANDDOCS](TUI-16-FU-VSANDDOCS--4221f4e1/task.md) |
| TUI-36-FU-LIST-AUDITLOG | TUI-36-FU-LIST-AUDITLOG: log the operator id when an operator reads the roster via GET /v… | todo | P3 | [task.md](TUI-36-FU-LIST-AUDITLOG--c4c45e69/task.md) | follow-up of [TUI-36](TUI-36--67745bd9/task.md) | [TUI-36](TUI-36--67745bd9/task.md) |
| TUI-36-FU-LIST-MALFORMED-QUERY | TUI-36-FU-LIST-MALFORMED-QUERY: refuse malformed query pairs on GET /v1/operator/agents | todo | P3 | [task.md](TUI-36-FU-LIST-MALFORMED-QUERY--e726e2e2/task.md) | follow-up of [TUI-36](TUI-36--67745bd9/task.md) | [TUI-36](TUI-36--67745bd9/task.md) |
| TUI-36-FU-OPERATOR-USAGE | TUI-36-FU-OPERATOR-USAGE: list \`operator agent list\` in the top-level \`agent-bus operator… | todo | P3 | [task.md](TUI-36-FU-OPERATOR-USAGE--2f20e767/task.md) | follow-up of [TUI-36](TUI-36--67745bd9/task.md) | [TUI-36](TUI-36--67745bd9/task.md) |

## Closed tasks (45) — done, cancelled, superseded

| Key | Title | Status | Prio | Task | Relations (real) | Referenced (derived) |
| --- | --- | --- | --- | --- | --- | --- |
| TUI-1 | TUI-1: DECIDE whether the terminal interface REPLACES ADMIN's browser console (D1) or com… | done | P2 | [task.md](TUI-1--3ea68265/task.md) | blocks [TUI-3](TUI-3--140aadf7/task.md)<br>blocks [TUI-4](TUI-4--11898d9b/task.md)<br>blocks [TUI-5](TUI-5--b2a44ce9/task.md)<br>blocks [TUI-6](TUI-6--cb4e3fd7/task.md)<br>relates to [ADMIN-3](../ADMIN/ADMIN-3--76bfce36/task.md)<br>supersedes [ADMIN-3](../ADMIN/ADMIN-3--76bfce36/task.md) | [TUI-3](TUI-3--140aadf7/task.md) [TUI-4](TUI-4--11898d9b/task.md) [TUI-5](TUI-5--b2a44ce9/task.md) [TUI-6](TUI-6--cb4e3fd7/task.md) [ADMIN-3](../ADMIN/ADMIN-3--76bfce36/task.md) [INVMINT-1](../INVMINT/INVMINT-1--1bed65a8/task.md) +5 more |
| TUI-16 | TUI-16: client.TerminalSafe does not neutralise U+2028/U+2029, U+061C, U+FFF9-FFFB | done | P2 | [task.md](TUI-16--bca5cc9d/task.md) | follow-up [TUI-16-FU-CRTEXT](TUI-16-FU-CRTEXT--236f31e7/task.md)<br>follow-up [TUI-16-FU-VSANDDOCS](TUI-16-FU-VSANDDOCS--4221f4e1/task.md)<br>follow-up of [TUI-5](TUI-5--b2a44ce9/task.md)<br>relates to [PLUGIN-7](../PLUGIN/PLUGIN-7--93393e32/task.md) | [TUI-5](TUI-5--b2a44ce9/task.md) |
| TUI-16-FU-CRTEXT | TUI-16-FU-CRTEXT: watch.go plainText lets CR into the NDJSON text field, letting jq -r .t… | done | P2 | [task.md](TUI-16-FU-CRTEXT--236f31e7/task.md) | follow-up [TUI-28](TUI-28--c2942376/task.md)<br>follow-up of [TUI-16](TUI-16--bca5cc9d/task.md) | [TUI-16](TUI-16--bca5cc9d/task.md) |
| TUI-19 | TUI-19: delivered messages carry no conversation id, so the TUI (and any other client) gr… | done | P2 | [task.md](TUI-19--8228d24a/task.md) | follow-up [TUI-19-DEPLOY](TUI-19-DEPLOY--74a92b82/task.md)<br>follow-up [TUI-19-FU-NONMEMBERMARKER](TUI-19-FU-NONMEMBERMARKER--cd25d32a/task.md)<br>follow-up of [TUI-5](TUI-5--b2a44ce9/task.md)<br>relates to [CONV-TRACK-WIRE](../CONV/CONV-TRACK-WIRE--8bf8d87f/task.md) | [CONV-TRACK-WIRE](../CONV/CONV-TRACK-WIRE--8bf8d87f/task.md) [TUI-5](TUI-5--b2a44ce9/task.md) [CONV-TRACK-ON-RECEIPT](../CONV/CONV-TRACK-ON-RECEIPT--ed1e70ac/task.md) [CONV-SEND-BY-ID](../CONV/CONV-SEND-BY-ID--ce8bff7b/task.md) |
| TUI-2 | TUI-2: DECIDE the TUI rendering dependency — this would be the project's FIRST third-part… | done | P2 | [task.md](TUI-2--4b669f76/task.md) | blocks [TUI-3](TUI-3--140aadf7/task.md) | [TUI-1](TUI-1--3ea68265/task.md) [TUI-3](TUI-3--140aadf7/task.md) [DEPLOY-4](../DEPLOY/DEPLOY-4--48b5d5b4/task.md) |
| TUI-25 | TUI-25: client/artifact/gitadapter should Setsid, not Setpgid, so git has no controlling… | done | P2 | [task.md](TUI-25--1b487f23/task.md) | follow-up [TUI-25-FU-BUSYBOXSKIP](TUI-25-FU-BUSYBOXSKIP--87ccf71c/task.md)<br>follow-up of [TUI-12](TUI-12--b216b490/task.md) | [TUI-12](TUI-12--b216b490/task.md) [TUI-14](TUI-14--ff752e04/task.md) [ART-15](../ART/ART-15--b88c1c59/task.md) |
| TUI-3 | TUI-3: GUARD — the TUI sits on the client package and cannot bypass it, and agent-busctl'… | done | P2 | [task.md](TUI-3--140aadf7/task.md) | blocked by [TUI-1](TUI-1--3ea68265/task.md)<br>blocked by [TUI-2](TUI-2--4b669f76/task.md)<br>blocks [TUI-4](TUI-4--11898d9b/task.md)<br>blocks [TUI-5](TUI-5--b2a44ce9/task.md)<br>blocks [TUI-6](TUI-6--cb4e3fd7/task.md)<br>follow-up of [TUI-10](TUI-10--a568fab2/task.md)<br>+3 more (see task.md) | [TUI-1](TUI-1--3ea68265/task.md) [CLI-4](../CLI/CLI-4--137465b9/task.md) [TUI-4](TUI-4--11898d9b/task.md) [INVMINT-6](../INVMINT/INVMINT-6--cedb8d6f/task.md) |
| TUI-32 | TUI-32: operator view pane registry -- each operator pane in its own file, no edits to op… | done | P2 | [task.md](TUI-32--1c18bb06/task.md) | blocks [TUI-22](TUI-22--01d7b2ec/task.md)<br>blocks [TUI-33](TUI-33--9418cd01/task.md)<br>blocks [TUI-34](TUI-34--5ff7de27/task.md)<br>blocks [TUI-35](TUI-35--2fbf861b/task.md) | [TUI-22](TUI-22--01d7b2ec/task.md) [TUI-34](TUI-34--5ff7de27/task.md) [TUI-33](TUI-33--9418cd01/task.md) [TUI-31](TUI-31--e853c875/task.md) |
| TUI-35 | TUI-35: TUI operator view: audit pane over the operator audit route (ADMIN-7) | done | P2 | [task.md](TUI-35--2fbf861b/task.md) | blocked by [ADMIN-7](../ADMIN/ADMIN-7--2147523d/task.md)<br>blocked by [TUI-32](TUI-32--1c18bb06/task.md) | [ADMIN-7](../ADMIN/ADMIN-7--2147523d/task.md) [TUI-32](TUI-32--1c18bb06/task.md) |
| TUI-7 | TUI-7: GUARD follow-up — TestBusctlNeverPrompts must ban syscall.Read/Dup/Dup2/Dup3 (toda… | done | P2 | [task.md](TUI-7--61bd48db/task.md) | follow-up [TUI-12](TUI-12--b216b490/task.md)<br>follow-up [TUI-13](TUI-13--87bb8d54/task.md)<br>follow-up [TUI-14](TUI-14--ff752e04/task.md)<br>follow-up [TUI-3](TUI-3--140aadf7/task.md) | [TUI-3](TUI-3--140aadf7/task.md) |
| TUI-9 | TUI-9: GUARD — go list -deps test pinning agent-bus, agent-busctl and client link ZERO th… | done | P2 | [task.md](TUI-9--c2986710/task.md) | follow-up [TUI-11](TUI-11--12a5ba96/task.md)<br>follow-up [TUI-3](TUI-3--140aadf7/task.md) | [TUI-3](TUI-3--140aadf7/task.md) |
| TUI-10 | TUI-10: doc follow-up — no-prompt guard comment must state the concatenated-path blind sp… | done | P3 | [task.md](TUI-10--a568fab2/task.md) | follow-up [TUI-3](TUI-3--140aadf7/task.md) | [TUI-3](TUI-3--140aadf7/task.md) |
| TUI-11 | TUI-11: non-blocking review follow-ups on cmd/agent-busctl/deps_guard_test.go (TUI-9) | done | P3 | [task.md](TUI-11--12a5ba96/task.md) | follow-up of [TUI-9](TUI-9--c2986710/task.md) | [TUI-9](TUI-9--c2986710/task.md) |
| TUI-12 | TUI-12: GUARD follow-up — ban syscall.Pread/Exec/ForkExec/Splice/Tee/Sendfile/Open on fd 0 | done | P3 | [task.md](TUI-12--b216b490/task.md) | follow-up [TUI-24](TUI-24--b8e3f669/task.md)<br>follow-up [TUI-25](TUI-25--1b487f23/task.md)<br>follow-up of [TUI-7](TUI-7--61bd48db/task.md) | [TUI-7](TUI-7--61bd48db/task.md) [TUI-8](TUI-8--a5d796ad/task.md) [TUI-10](TUI-10--a568fab2/task.md) |
| TUI-13 | TUI-13: GUARD follow-up — ban unsafe.Pointer / reflect.FieldByName bypass of check 5 (std… | done | P3 | [task.md](TUI-13--87bb8d54/task.md) | follow-up of [TUI-7](TUI-7--61bd48db/task.md) | [TUI-7](TUI-7--61bd48db/task.md) [TUI-8](TUI-8--a5d796ad/task.md) [TUI-10](TUI-10--a568fab2/task.md) |
| TUI-14 | TUI-14: GUARD follow-up — runtime-built os.Open/os.OpenFile device paths, and os/exec inh… | done | P3 | [task.md](TUI-14--ff752e04/task.md) | follow-up of [TUI-7](TUI-7--61bd48db/task.md) | [TUI-7](TUI-7--61bd48db/task.md) [TUI-8](TUI-8--a5d796ad/task.md) [TUI-10](TUI-10--a568fab2/task.md) [ART-15](../ART/ART-15--b88c1c59/task.md) [TUI-12](TUI-12--b216b490/task.md) [TUI-13](TUI-13--87bb8d54/task.md) |
| TUI-15 | TUI-15: no broadcast affordance in the participant view (client.Broadcast exists but is u… | done | P3 | [task.md](TUI-15--527ca29c/task.md) | follow-up of [TUI-5](TUI-5--b2a44ce9/task.md) | [TUI-5](TUI-5--b2a44ce9/task.md) |
| TUI-16-FU-VSANDDOCS | TUI-16-FU-VSANDDOCS: variation-selector smuggling + missing watch-omission test + three d… | done | P3 | [task.md](TUI-16-FU-VSANDDOCS--4221f4e1/task.md) | follow-up [TUI-29](TUI-29--fb18e182/task.md)<br>follow-up of [TUI-16](TUI-16--bca5cc9d/task.md) | [TUI-16](TUI-16--bca5cc9d/task.md) |
| TUI-17 | TUI-17: participant view can overflow on short terminals (&lt;~15 rows in compose, or before… | done | P3 | [task.md](TUI-17--8d96ef17/task.md) | follow-up of [TUI-5](TUI-5--b2a44ce9/task.md)<br>follow-up of [TUI-17-FU-MONITORBUDGET](TUI-17-FU-MONITORBUDGET--e9af3f63/task.md)<br>relates to [TUI-26](TUI-26--c9ebc34b/task.md) | [TUI-5](TUI-5--b2a44ce9/task.md) |
| TUI-17-FU-MONITORBUDGET | TUI-17-FU-MONITORBUDGET: monitor.go render budget can overflow a short terminal, same bug… | done | P3 | [task.md](TUI-17-FU-MONITORBUDGET--e9af3f63/task.md) | follow-up [TUI-17](TUI-17--8d96ef17/task.md) | [TUI-17](TUI-17--8d96ef17/task.md) [TUI-26](TUI-26--c9ebc34b/task.md) |
| TUI-18 | TUI-18: participant view prints the cosmetic "(key )" when the idempotency key is empty | done | P3 | [task.md](TUI-18--886be98f/task.md) | follow-up of [TUI-5](TUI-5--b2a44ce9/task.md) | [TUI-5](TUI-5--b2a44ce9/task.md) |
| TUI-19-FU-NONMEMBERMARKER | TUI-19-FU-NONMEMBERMARKER: mark TUI conversation messages from a non-member sender; fix w… | done | P3 | [task.md](TUI-19-FU-NONMEMBERMARKER--cd25d32a/task.md) | follow-up of [4eef3dc6-32ac-45de-a84f-36149f2045db](TUI-non-member-marker-skips-broadcasts-revisit-once-SIGN--4eef3dc6/task.md)<br>follow-up of [TUI-19](TUI-19--8228d24a/task.md) | [TUI-19](TUI-19--8228d24a/task.md) |
| TUI-20 | TUI-20: TUI monitor: render bus info/health once ADMIN-2 lands | done | P3 | [task.md](TUI-20--9ea0162c/task.md) | blocked by [ADMIN-2](../ADMIN/ADMIN-2--786e0de1/task.md)<br>blocks [TUI-22](TUI-22--01d7b2ec/task.md)<br>follow-up of [TUI-4](TUI-4--11898d9b/task.md) | [TUI-4](TUI-4--11898d9b/task.md) [ADMIN-2](../ADMIN/ADMIN-2--786e0de1/task.md) [TUI-31](TUI-31--e853c875/task.md) |
| TUI-21 | TUI-21: TUI monitor: render per-agent liveness once LIVE-6 lands | done | P3 | [task.md](TUI-21--e443884a/task.md) | blocked by [LIVE-6](../LIVE/LIVE-6--5825cf57/task.md)<br>follow-up of [TUI-27](TUI-27--986ef97e/task.md)<br>follow-up of [TUI-4](TUI-4--11898d9b/task.md)<br>relates to [LIVE-1](../LIVE/LIVE-1--354e378c/task.md)<br>relates to [LIVE-6](../LIVE/LIVE-6--5825cf57/task.md) | [TUI-4](TUI-4--11898d9b/task.md) [LIVE-6](../LIVE/LIVE-6--5825cf57/task.md) |
| TUI-22 | TUI-22: TUI operator view: status counters pane from client.Operator.Status (ADMIN-8) | done | P3 | [task.md](TUI-22--01d7b2ec/task.md) | blocked by [ADMIN-8](../ADMIN/ADMIN-8--7f550309/task.md)<br>blocked by [TUI-20](TUI-20--9ea0162c/task.md)<br>blocked by [TUI-32](TUI-32--1c18bb06/task.md)<br>follow-up [TUI-22-FU-MONITOR](TUI-22-FU-MONITOR--a9838aec/task.md)<br>follow-up of [TUI-4](TUI-4--11898d9b/task.md)<br>relates to [ADMIN-2](../ADMIN/ADMIN-2--786e0de1/task.md) | [ADMIN-8](../ADMIN/ADMIN-8--7f550309/task.md) [TUI-32](TUI-32--1c18bb06/task.md) |
| TUI-22-FU-MONITOR | TUI-22-FU-MONITOR: monitor's counters row points at the operator status pane | done | P3 | [task.md](TUI-22-FU-MONITOR--a9838aec/task.md) | follow-up of [TUI-22](TUI-22--01d7b2ec/task.md) | [TUI-22](TUI-22--01d7b2ec/task.md) [ADMIN-8](../ADMIN/ADMIN-8--7f550309/task.md) |
| TUI-24 | TUI-24: GUARD follow-ups (F2/F5/F6/F7) — module-internal scope, /dev/input, type-based ch… | done | P3 | [task.md](TUI-24--b8e3f669/task.md) | follow-up of [TUI-12](TUI-12--b216b490/task.md) | [TUI-12](TUI-12--b216b490/task.md) [TUI-14](TUI-14--ff752e04/task.md) |
| TUI-25-FU-BUSYBOXSKIP | TUI-25-FU-BUSYBOXSKIP: TestGitAdapterNoControllingTerminal should skip, not fail, when sc… | done | P3 | [task.md](TUI-25-FU-BUSYBOXSKIP--87ccf71c/task.md) | follow-up of [TUI-25](TUI-25--1b487f23/task.md) | [TUI-25](TUI-25--1b487f23/task.md) |
| TUI-26 | TUI-26: monitor view polish -- quit keys, hung-call r, short-terminal roster overflow, (y… | done | P3 | [task.md](TUI-26--c9ebc34b/task.md) | follow-up of [TUI-4](TUI-4--11898d9b/task.md)<br>relates to [TUI-17](TUI-17--8d96ef17/task.md) | [TUI-4](TUI-4--11898d9b/task.md) [TUI-17](TUI-17--8d96ef17/task.md) |
| TUI-27 | TUI-27: mon.liveness is never pruned against the roster -- unbounded growth from a hostil… | done | P3 | [task.md](TUI-27--986ef97e/task.md) | follow-up [TUI-21](TUI-21--e443884a/task.md) | [TUI-21](TUI-21--e443884a/task.md) |
| TUI-28 | TUI-28: artifact receive --json emits git.untrusted_output raw to jq -r, reaching the ter… | done | P3 | [task.md](TUI-28--c2942376/task.md) | follow-up [TUI-30](TUI-30--9a2d72bd/task.md)<br>follow-up of [TUI-16-FU-CRTEXT](TUI-16-FU-CRTEXT--236f31e7/task.md) | [TUI-16-FU-CRTEXT](TUI-16-FU-CRTEXT--236f31e7/task.md) [TUI-16](TUI-16--bca5cc9d/task.md) |
| TUI-29 | TUI-29: variation selector after a combining mark still passes TerminalSafe and watch pla… | done | P3 | [task.md](TUI-29--fb18e182/task.md) | follow-up of [TUI-29-FU-UNASSIGNED-BASE](TUI-29-FU-UNASSIGNED-BASE--06a52423/task.md)<br>follow-up of [TUI-16-FU-VSANDDOCS](TUI-16-FU-VSANDDOCS--4221f4e1/task.md) | [TUI-16-FU-VSANDDOCS](TUI-16-FU-VSANDDOCS--4221f4e1/task.md) |
| TUI-30 | TUI-30: artifact receive --json entry.error and top-level error can carry multi-line git… | done | P3 | [task.md](TUI-30--9a2d72bd/task.md) | follow-up of [TUI-28](TUI-28--c2942376/task.md) | [TUI-28](TUI-28--c2942376/task.md) |
| TUI-31 | TUI-31: participant.go/monitor.go tab legends do not list key 5 (operator view) | done | P3 | [task.md](TUI-31--e853c875/task.md) | follow-up of [ADMIN-10](../ADMIN/ADMIN-10--958d66e8/task.md) | [ADMIN-10](../ADMIN/ADMIN-10--958d66e8/task.md) |
| TUI-33 | TUI-33: operator view -- remove an agent (ADMIN-11), typed confirmation, refusal visible | done | P3 | [task.md](TUI-33--9418cd01/task.md) | blocked by [ADMIN-11](../ADMIN/ADMIN-11--07926508/task.md)<br>blocked by [TUI-32](TUI-32--1c18bb06/task.md)<br>blocked by [TUI-34](TUI-34--5ff7de27/task.md)<br>follow-up [TUI-33-FU-XKEY-DOCS](TUI-33-FU-XKEY-DOCS--a960c063/task.md)<br>follow-up [TUI-33-FU-REMOVE-WORDING](TUI-33-FU-REMOVE-WORDING--b688aeb3/task.md) | [ADMIN-11](../ADMIN/ADMIN-11--07926508/task.md) [TUI-34](TUI-34--5ff7de27/task.md) |
| TUI-33-FU-REMOVE-WORDING | TUI-33-FU-REMOVE-WORDING: removeDone misreads Replayed-and-already-removed as a replayed… | done | P3 | [task.md](TUI-33-FU-REMOVE-WORDING--b688aeb3/task.md) | follow-up [TUI-33-FU-REMOVE-WORDING-FU-CLI](TUI-33-FU-REMOVE-WORDING-FU-CLI--127da621/task.md)<br>follow-up [TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT](TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT--4ffda7db/task.md)<br>follow-up of [TUI-33](TUI-33--9418cd01/task.md) | [TUI-33](TUI-33--9418cd01/task.md) |
| TUI-33-FU-REMOVE-WORDING-FU-CLI | TUI-33-FU-REMOVE-WORDING-FU-CLI: CLI remove-agent output claims sessions dropped for a re… | done | P3 | [task.md](TUI-33-FU-REMOVE-WORDING-FU-CLI--127da621/task.md) | follow-up of [TUI-33-FU-REMOVE-WORDING](TUI-33-FU-REMOVE-WORDING--b688aeb3/task.md) | [TUI-33-FU-REMOVE-WORDING](TUI-33-FU-REMOVE-WORDING--b688aeb3/task.md) [ADMIN-7](../ADMIN/ADMIN-7--2147523d/task.md) |
| TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT | TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT: AlreadyRemoved outcomes omit a nonzero session-… | done | P3 | [task.md](TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT--4ffda7db/task.md) | follow-up of [TUI-33-FU-REMOVE-WORDING](TUI-33-FU-REMOVE-WORDING--b688aeb3/task.md) | [TUI-33-FU-REMOVE-WORDING](TUI-33-FU-REMOVE-WORDING--b688aeb3/task.md) |
| TUI-33-FU-XKEY-DOCS | TUI-33-FU-XKEY-DOCS: operator-key enumeration sentence missing the x remove-agent key | done | P3 | [task.md](TUI-33-FU-XKEY-DOCS--a960c063/task.md) | follow-up of [TUI-33](TUI-33--9418cd01/task.md) | [ADMIN-11](../ADMIN/ADMIN-11--07926508/task.md) [TUI-33](TUI-33--9418cd01/task.md) [ADMIN-12](../ADMIN/ADMIN-12--f7078389/task.md) |
| TUI-34 | TUI-34: operator view -- clear one agent's sessions (AUTH-7), typed confirmation, refusal… | done | P3 | [task.md](TUI-34--5ff7de27/task.md) | blocked by [AUTH-7](../AUTH/AUTH-7--4ba67a7b/task.md)<br>blocked by [TUI-32](TUI-32--1c18bb06/task.md)<br>blocks [TUI-33](TUI-33--9418cd01/task.md)<br>follow-up of [TUI-36](TUI-36--67745bd9/task.md) | [AUTH-7](../AUTH/AUTH-7--4ba67a7b/task.md) [TUI-32](TUI-32--1c18bb06/task.md) [ADMIN-12](../ADMIN/ADMIN-12--f7078389/task.md) |
| TUI-36 | TUI-36: operator view -- pick the agent to act on from an operator-side agent list | done | P3 | [task.md](TUI-36--67745bd9/task.md) | follow-up [TUI-36-FU-OPERATOR-USAGE](TUI-36-FU-OPERATOR-USAGE--2f20e767/task.md)<br>follow-up [TUI-34](TUI-34--5ff7de27/task.md)<br>follow-up [TUI-36-FU-LIST-AUDITLOG](TUI-36-FU-LIST-AUDITLOG--c4c45e69/task.md)<br>follow-up [TUI-36-FU-LIST-MALFORMED-QUERY](TUI-36-FU-LIST-MALFORMED-QUERY--e726e2e2/task.md) | [TUI-34](TUI-34--5ff7de27/task.md) [TUI-33](TUI-33--9418cd01/task.md) [ADMIN-11](../ADMIN/ADMIN-11--07926508/task.md) |
| TUI-4 | TUI-4: the read-only MONITOR view — renders LIVE/ADMIN data, re-specifies none of it | done | P3 | [task.md](TUI-4--11898d9b/task.md) | blocked by [TUI-1](TUI-1--3ea68265/task.md)<br>blocked by [TUI-3](TUI-3--140aadf7/task.md)<br>follow-up [TUI-20](TUI-20--9ea0162c/task.md)<br>follow-up [TUI-21](TUI-21--e443884a/task.md)<br>follow-up [TUI-22](TUI-22--01d7b2ec/task.md)<br>follow-up [TUI-23](TUI-23--677db9a9/task.md)<br>+15 more (see task.md) | [TUI-1](TUI-1--3ea68265/task.md) [TUI-3](TUI-3--140aadf7/task.md) [LIVE-1](../LIVE/LIVE-1--354e378c/task.md) [LIVE-6](../LIVE/LIVE-6--5825cf57/task.md) [LIVE-8](../LIVE/LIVE-8--742dd0ec/task.md) [ADMIN-8](../ADMIN/ADMIN-8--7f550309/task.md) +5 more |
| TUI-5 | TUI-5: the human as a bus PARTICIPANT — read and send messages as a person (message bodie… | done | P3 | [task.md](TUI-5--b2a44ce9/task.md) | blocked by [TUI-1](TUI-1--3ea68265/task.md)<br>blocked by [TUI-3](TUI-3--140aadf7/task.md)<br>follow-up [TUI-15](TUI-15--527ca29c/task.md)<br>follow-up [TUI-16](TUI-16--bca5cc9d/task.md)<br>follow-up [TUI-17](TUI-17--8d96ef17/task.md)<br>follow-up [TUI-18](TUI-18--886be98f/task.md)<br>+2 more (see task.md) | [TUI-1](TUI-1--3ea68265/task.md) [TUI-3](TUI-3--140aadf7/task.md) [CLI-4](../CLI/CLI-4--137465b9/task.md) [CLI-3-FU-SAFETEXT](../CLI/CLI-3-FU-SAFETEXT--e4baf8c5/task.md) [TUI-4](TUI-4--11898d9b/task.md) [INVMINT-6](../INVMINT/INVMINT-6--cedb8d6f/task.md) |
| TUI-6 | TUI-6: "and other people" — multiple humans as distinct enrolled identities, DMs between… | done | P3 | [task.md](TUI-6--cb4e3fd7/task.md) | blocked by [TUI-1](TUI-1--3ea68265/task.md)<br>blocked by [TUI-3](TUI-3--140aadf7/task.md)<br>relates to [INVMINT-7](../INVMINT/INVMINT-7--174c7ba9/task.md) | [TUI-1](TUI-1--3ea68265/task.md) [TUI-3](TUI-3--140aadf7/task.md) [LIVE-7](../LIVE/LIVE-7--09bc72d0/task.md) [INVMINT-6](../INVMINT/INVMINT-6--cedb8d6f/task.md) |
| TUI-8 | TUI-8: GUARD follow-up — exempt send.go's .stdin bool field by receiver TYPE (bodySource)… | done | P3 | [task.md](TUI-8--a5d796ad/task.md) | follow-up [TUI-3](TUI-3--140aadf7/task.md) | [TUI-3](TUI-3--140aadf7/task.md) |

## Epic description

A user-facing TERMINAL interface to administrate, monitor, and instruct/communicate with agents AND OTHER
PEOPLE. Operator request, verbatim, 2026-08-15: "a user-facing terminal interface to administrate, monitor,
instruct / communicate with agents and other people". FILED ONLY -- not started. Critical path is relay egress.

## EXTEND-vs-NEW RULING (spec-keeper, 2026-08-15): NEW EPIC, DELIBERATELY NARROW

This was checked against ADMIN, CLI, COMMS and LIVE before filing, by searching all 621 task files in the
`SPEC/` mirror (NOT the task-list API, which silently truncates to 200). Prior art for a terminal UI:
`grep -rliE '\bTUI\b|bubbletea|tcell|ncurses|curses|terminal user interface' SPEC/` returns exactly ONE
file, and it is a `proof-check.sh` recursion bug -- an incidental match. There is NO prior art. Likewise
`human participant|humans on the bus|person on the bus|chat` returns ZERO files.

Why NOT extend each candidate:

- **ADMIN is a BROWSER console, not a terminal one.** Its ruling D1 is explicit and was ruled, not
  defaulted: "plaintext HTTP on loopback + a per-process capability token, strict Origin / Sec-Fetch-Site
  checks, plus a 0600 unix socket for non-browser access... this is a console surface, not a bus surface, and
  TLS here would reintroduce the browser trust-store problem the architecture exists to eliminate." The epic
  ships `agent-busadm serve` and "serves a read-first UI over loopback so that no browser ever terminates a
  pinned connection". A terminal interface is a DIFFERENT SURFACE with different trust properties (no browser,
  no origin checks, no capability token in a URL).
- **ADMIN explicitly EXCLUDES the two things that make this request new.** Its "EXPLICITLY NOT COVERED" list
  names "message bodies" and "multi-user auth". The operator asked to "instruct / communicate with agents and
  other people" -- that IS message bodies, and "other people" IS more than one human. Those are outside
  ADMIN's charter by its own text, not by oversight.
- **CLI (`agent-busctl`) is NON-INTERACTIVE BY CONTRACT and must stay so.** CLI-4 (done) states the standing
  rule for all three audiences: "an AGENT SHELLING OUT (--json, stable exit codes, NO interactive prompts, NO
  TTY-dependent credential input)". CLI-4's word "interactive" means reading a message body from stdin, NOT a
  full-screen UI. A TUI cannot be bolted onto `agent-busctl` without endangering that guarantee -- see TUI-3.
- **LIVE and ADMIN-8 are the DATA SOURCE, not the UI.** "Monitor" is mostly what LIVE already specifies
  (liveness contract, status subscriptions, `GET /v1/status`). This epic DEPENDS on them and MUST NOT
  re-specify them. If a monitoring capability is missing, the task belongs in LIVE or ADMIN, not here.
- **COMMS is measurement, not a surface.** It measures inter-agent message quality against a corpus. No
  overlap beyond vocabulary.

So: NEW epic for the TERMINAL SURFACE and the HUMAN-PARTICIPANT semantics. Everything else is a dependency.

## THE FIRST QUESTION IS WHETHER THIS REPLACES ADMIN'S BROWSER CONSOLE (TUI-1)

ADMIN has 14 OPEN tasks and its console is unbuilt. The operator has now asked for a TERMINAL interface
covering "administrate, monitor" -- which is ADMIN's core. Building a browser console AND a TUI over the same
data is duplicated effort on 14 open tasks, and D1 was an explicit operator ruling that a NEW operator request
may or may not be intended to supersede. THIS IS NOT SPEC-KEEPER'S CALL TO MAKE SILENTLY. TUI-1 puts it to
the operator and blocks the rest of the epic. Three outcomes are all legitimate: the TUI REPLACES the browser
console (ADMIN-3/D1 superseded, several ADMIN tasks re-homed); the TUI COMPLEMENTS it (both ship, sharing the
client package); or the TUI is a THIN VIEW and ADMIN stays the console. Do not start TUI-3..6 before this
lands.

## INVARIANT 7 GOVERNS THIS EPIC ABSOLUTELY

The compiled Go CLI is THE client; nobody hand-writes HTTP. Three audiences are ALL requirements: a human
interactively; an agent shelling out (`--json` everywhere, stable documented exit codes, NEVER an interactive
prompt); and an agent embedding it -- which is why the client package CANNOT live under `internal/`.

**A TUI IS A FOURTH SURFACE AND MUST NOT BECOME A WAY TO BYPASS THAT.** It sits ON the `client/` package; it
does not reach past it to hand-built HTTP, and it does not grow a second, divergent implementation of enrol /
send / wait. `scripts/bus-*.sh` wrappers are RETIRED and adding one is FORBIDDEN (invariant 7); only
`bus-serve.sh` survives. This is mechanically enforceable -- see TUI-3.

## THE INTERACTIVITY TENSION, NAMED

A TUI is interactive by definition. `agent-busctl` is forbidden from ever prompting. These are not reconcilable
in one binary by good intentions; they are reconciled by SEPARATION (a different binary, or a mode that cannot
be reached non-interactively) plus a GUARD TEST that fails if the non-interactive guarantee regresses. The
guarantee that must survive: an agent shelling out to `agent-busctl` in a pipeline NEVER blocks on a prompt
and never depends on a TTY.

## MESSAGE BODIES: THE INVARIANT-6 DISTINCTION THAT MUST NOT BE FUMBLED

Invariant 6 says THE APPEND-ONLY LOG records metadata and routing ONLY, never message bodies. It does NOT say
a client may not see bodies -- every agent reads its own inbox bodies over `/v1/wait` today, and a human
participant doing the same is ORDINARY, not a violation. The violation would be sourcing other principals'
bodies from the LOG or the audit view. State which side of that line every view sits on. ADMIN-5 already
established the safe pattern: the console reads from its OWN long-poll and sees metadata.

## THIRD-PARTY DEPENDENCY: THIS WOULD BE THE PROJECT'S FIRST

`go.mod` today declares `module github.com/dodgymike/agent-bus` and `go 1.19` and NOTHING ELSE -- ZERO
third-party dependencies. A realistic TUI wants `bubbletea`/`tcell`/`termbox`, which would make this the first
external dependency in the entire project. Invariant 8 requires a `DECISIONS.md` justification for any
third-party dependency, and invariant 9's "never write your own crypto" does NOT extend a blanket licence
here. TUI-2 decides it explicitly, including the stdlib-only option. Do not let a library arrive as an
incidental import in a feature task.

## IN THIS EPIC vs STAYS ELSEWHERE

IN: the terminal surface; the client-package boundary guard; the human-as-participant semantics (reading and
sending message bodies as a person); multiple humans as distinct enrolled identities.
STAYS IN ADMIN: the browser console, telemetry leases, the allow-list authorisation model, the audit reader.
STAYS IN CLI: every non-interactive subcommand and the `--json` contract.
STAYS IN LIVE: the liveness contract, heartbeats, status subscriptions.
STAYS IN INVMINT: minting invites without stopping the bus.
OUT: any new bus route invented solely for the UI; any privilege tier inside the bus; remote/multi-user
console auth (ADMIN excluded it and this epic does not reopen it).

Reservations: epic key `TUI` = `epic-key` #6; task keys TUI-1..TUI-6 = `task-key-TUI` #1..#6 (fresh namespace,
deliberately unseeded). Filed by spec-keeper 2026-08-15, FILE ONLY.

---

_Generated by `scripts/gen-spec-mirror.sh`; never hand-edit._
