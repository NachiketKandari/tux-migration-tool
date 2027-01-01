# Service (.pc) → Python package: process specification

Scope: turn one Tuxedo **service** source file into the Python package shape
already demonstrated by a hand-built reference port (service module, repository,
externals, consumer adapter, docs, tests).

This document is deliberately **symbolic**. It must never name a real FML field
or database column: everything below is `<PLACEHOLDER>` and is derived at run
time from the input source. See §8 for why that is enforced, not requested.

## 0. One pipeline, extended

Service support is a **new shape inside the existing chain**, not a parallel
toolchain. Every capability below is added to `tsscan` / `ir` / `pyplan` /
`pygen` so the batch path gains it too; nothing is duplicated into a separate
emitter. A shared capability that only a service needs is still added to the
shared layer, behind a shape check.

Status of the shared layer:

| Capability | Layer | Status |
|---|---|---|
| in-place field rewrite classified as its own operation | `ir` | **done** |
| select-list expression paired with each `INTO` target, with an arity refusal | `ir` | **done** |
| outbound payload built from the call's field set | `svcgen` | **done** |
| field order preserved (folded state currently sorts by name) | `ir` | **done** (op log order + unique send fields) |
| guard attached to each field write | `svcgen` | **done** (translated control flow) |
| transaction spans (`begin`/`commit`/`abort` and project wrappers) | `svcgen` | **done** (`with self.repo.transaction():`, rollback-only abort) |
| loop membership for the driving statement | `pystmt` | **done** (statement tree reused) |
| service shape: package tree instead of a flat module | `svcgen` | **done** |
| generated suite for a service shape | `svcgen` | repository provenance done; service-shape tier still pending |

## 1. Invariants

1. **No literals from the input.** No field name, column name, table name,
   business remark text, or error code may appear in generator source, templates,
   or tests. All of it is data parsed from the `.pc`.
2. **SQL is canonicalized, never semantically rewritten.** Statements keep
   their token text and source order, but go through the shared
   `sqltext.CanonicalSQL`: the Pro*C SELECT host-variable `INTO` list is
   stripped (the row shape still carries those targets), spaced binds collapse,
   the trailing semicolon is trimmed and layout is formatted. Oracle's
   executable `RETURNING … INTO` is kept. Binds are derived from the *emitted*
   text so the constant and its caller cannot disagree.
3. **Every citation is derived.** Line references in generated comments come from
   parse spans. Hand-typed references drift (observed: four wrong in the
   reference port).
4. **Every judgement is a flag.** If a decision cannot be derived, it is a named
   option with a default and a documented rationale — never an implicit choice.
5. **Nothing is silently repaired.** An unparseable statement is emitted as-is and
   pinned by a sentinel test, unless `sql_fidelity=repair` is set explicitly.

## 2. Inputs

| Input | Required | Supplies |
|---|---|---|
| service `.pc` | yes | entry function, FML calls, `tpcall`, SQL, control flow |
| host-variable headers (`table/*.h`) | no | C type and blank width per bind variable |
| consumer contract | no | arity/return shape of the adapter, when another port calls this service |
| config | yes | output root, wrapper import/class, transaction owner |

**Not derivable from the `.pc` alone** (documented consequence, not a gap to
paper over):

- Python types and blank widths for bind variables — the `INCLUDE` headers are
  absent, so type inference is a heuristic. Emit `Optional[<inferred>]` and record
  the inference in the transport ledger.
- The consumer's call signature — that lives in the *caller's* file. Without it,
  no adapter is emitted and the seam is exported with its natural signature.

## 3. Stages

Mirrors the existing batch pipeline hop-for-hop so both share machinery.

| Stage | New function | Mirrors |
|---|---|---|
| S0 dispatch | `runServicepy` | `runBatchpy` |
| S1 scan | `tsscan.ScanFile` (reuse) | same |
| S2 extract | `ir.ExtractFileOpts` (reuse) | same |
| S3 flow | `serviceflow.Build` | `batchflow.Build` |
| S4 plan | `pyplan.BuildService` | `pyplan.Build` |
| S5 body | `pystmt.Build` (reuse) + `translatedServiceBody` | `service_body.go` |
| S6 emit | `pygen.GenerateService` | `pygen.Generate` |
| S7 gates | `pychk`, `sqlchk`, census | same |
| S8 write | ordered write of the package tree | `batchpy.go:207` |

Reject the wrong input shape at S2/S3, in both directions: the batch pipeline
already refuses a service entry; the service pipeline must refuse a `main`/batch
entry.

## 4. IR contract

Available today and sufficient: `ir.Query` (SQL, binds, row shape, spans),
`ir.Condition` (dispatch arms), `ir.TPCall` (service, buffers, send/recv fields),
`ir.FmlOp` (get/add/del), `ir.HostVar`, `ir.BufferRole`.

**Added (shared):**

1. ~~In-place field rewrite~~ — a change is now a distinct operation kind, not
   folded into add, because the runtime contracts differ: an add appends and
   succeeds, a change requires the field to be present and fails otherwise.
   A service that rebuilds its request in place is made entirely of these.
2. ~~Column-to-variable pairing~~ — each row column now carries its select-list
   expression. The pairing refuses on an arity mismatch instead of zipping,
   because the corpus contains a statement whose list does not balance and a
   positional zip would shift every later column silently.

**Still required before S4:**

3. **Outbound payload.** The call emitter hardcodes an empty payload and the
   prompt forbids inventing fields. Build it from the call's field set in
   source order.
4. **Field ordinal.** Emit order is semantic (a later write to the same field
   wins), and the folded state currently sorts by name. Preserve position.
5. **Guard per write.** The op record has no guard, so "absent unless
   condition" cannot be expressed.
6. **Transaction spans and loop membership.** Neither is modelled, so a
   transaction scope and the driving statement's loop have to be inferred.

## 5. Output tree

```
<out>/<svc>/
  __init__.py
  <svc>_service.py       entry, request record, field mapping, disposition
  <svc>_repository.py    statement constants + transaction scope
  <svc>_externals.py     outbound call + helper seams
  <svc>_adapter.py       only when a consumer contract is supplied
  TRANSPORT.md           fidelity ledger
  README.md              wiring
```

Two choke points to change: the support-file renderer and the write loop, plus
the header template's import lines — all three must agree on the package layout
or the modules will not import.

## 6. Derivation rules

| Construct | Emitted as |
|---|---|
| `EXEC SQL SELECT … INTO` | one statement constant; single row → `Optional[dict]`; empty result → `None` |
| `EXEC SQL UPDATE/DELETE` | one constant; rowcount returned |
| field get | read from the request record |
| field add | set on the outbound payload |
| field change | set on the outbound payload, **in order** |
| guarded write | `None` when the guard is false — absence, not blank |
| never-assigned host var | `None`, plus a ledger entry |
| `tpcall` | injected callable; failure carries code + user return code |
| `tpalloc`/`tpfree`/`Finit32` | dropped; the record is the buffer |
| begin/commit pair | one repository transaction scope per legacy block |
| unbounded loop | preserved, with the terminator documented and `loop_guard` controlling a cap |

## 7. Flags (judgement calls that must be explicit)

`field_identity` (near-identical fields kept separate) · `guard_cmp`
(exact-width vs strip) · `duplicate_gate` (user return code alone, or gated on
call status) · `sql_fidelity` (verbatim | repair) · `entry_return`
(none | attempted | succeeded) · `dropped_args` (consumer args accepted and
ignored, with rationale) · `uninit_policy` (absent | blank | reproduce) ·
`split_policy` (single module vs repository slices) · `tx_owner` ·
`loop_guard` · `keep_errlog_codes` · `seam_resolution` (external vs
reconstructed vs logged).

## 8. Test generation

Two tiers, both derived:

- **Tier 1 — mechanical (17 of the reference port's 29).** Provenance of each
  statement against the source, statement order, INTO-count vs row-map, fetch
  round-trip, empty-result contract, loop drain, request field count, one
  assertion per disposition branch, adapter arity and pass-through.
- **Tier 2 — one test per declared quirk.** A quirk exists only because the ledger
  declares it. Emit exactly one test per ledger entry, nothing more.

Fixtures are synthesised: one row with every key present, base polarity = the
"absent/blank" side so each guard test flips a single key.

## 9. Enforcement of the no-literals rule

A test derives the forbidden token set **from the input corpus at run time** —
every field token and every column-like identifier the sources contain — then
walks the generator's own source and fails on any match. The commit therefore
carries no real names, and the rule cannot rot into a stale hand-maintained
denylist. Fixtures use synthetic tokens.

## 10. Acceptance gates

1. Emitted package imports cleanly and its generated suite passes.
2. Every statement is proven equivalent to its source span after the
   documented executable-SQL canonicalization (SELECT INTO removal, bind-space
   collapse, semicolon trim and layout formatting).
3. Every ledger quirk has exactly one test.
4. The literal guard is green.
5. Re-running the pipeline on the same input is a no-op (deterministic output).
