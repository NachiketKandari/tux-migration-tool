# Deterministic TODO Resolution Plan

Status: **partially implemented** (2027-01-02; baseline code state `43e92bb`,
first push landed at `214ff37`). W0–W2 plus integration follow-ups are
implemented and measured below; W3–W7 remain open.
Scope: deterministic (`-no-llm`) controller and fn-helper gaps only; excludes
the LLM completion seam, Tuxedo runtime, and a schema/type-system redesign.
All counts are from the gitignored local verification runs at `43e92bb` and
are reproducible via `walkreport` / generated-tree census. Corpus services
are referred to as **Service A** (small read-oriented), **Service B** (large
transactional update), and **Service C** (large service with helper logic).

## Goal

Understand and reduce the deterministic `tuxconv:TODO` inventory with sound,
repeatable analysis and code generation, while preserving the existing
invariants: never guess unresolved semantics, never hoist guarded work, keep
handler/DB/model templates stable unless explicitly scoped, keep omitted and
emitted call sets a partition of planned work, and keep reruns
byte-identical and offline-compilable.

`tuxconv:TODO` is not an LLM artifact. Under `-no-llm` it is the deterministic
synthesizer's explicit gap marker.

## Why the TODOs exist: it is not AST-to-AST today

The deterministic pipeline is a fact-driven partial semantic converter, not a
full C-to-Go AST translator:

```text
.pc bytes
  -> prescan/mask EXEC SQL + tree-sitter-c fact walk (line spans only:
     functions, branches, loops, returns, var decls, calls, directives, comments)
  -> IR facts (queries, FML ops, tpcalls, host vars, defines, externals)
  -> line-span flow/scenario tree (raw statement runs; no CFG/SSA/type model)
  -> plan/mapping decomposition (units, pins, stubs, helpers, tpcalls)
  -> templates for models/DB/interfaces/handlers/router/mocks
  -> deterministic event walker for controller/helper bodies:
     store/helper calls, simple transliterable guards/loops, response shaping
  -> reason-coded tuxconv:TODO for anything outside that subset
```

Key code locations: `internal/tsscan/{scan,walk}.go`,
`internal/ir/{extract,query,fml,tpcall}.go`, `internal/flow/{flow,scenario,cursor}.go`,
`internal/plan/plan.go`, `internal/gen/deterministic.go`, `internal/gen/detflow.go`,
`internal/gen/detderived.go`, `internal/gen/detcond.go`,
`internal/gen/detresponse.go`, `internal/gen/fncontrolflow.go`, and
`internal/convert/pipeline.go`. The flow tree stores raw statement text for
unmodeled lines; the deterministic body renderer places store/helper events
and transliterates a small Go-compatible predicate subset rather than
translating arbitrary C statements/expressions.

A real AST-to-AST deterministic converter would need a retained C AST (or
Pro*C frontend with EXEC SQL host-bind expression linkage), a typed semantic
IR (scopes, structs/arrays/pointers, CFG/dominance/def-use, interprocedural
helpers), and a statement/expression-to-Go backend plus the same external
specs below. That is a large rewrite with high output churn; extending the
existing pipeline as staged frontend/IR/backend strengthening is the
recommended path. Full AST retention would still not remove gaps that depend
on absent external facts.

## Baseline census (all comment positions; 409 token hits)

408 are real marker comments; 1 is a generated doc-comment mention of the
marker string in the tpcall placeholder file. Service B totals 288 markers
(286 in the main controller file + 2 tpcall markers) plus 1 doc mention.

| Reason code | Service A | Service B | Service C | Combined |
|---|---:|---:|---:|---:|
| `R-STORE-ARG-UNRESOLVED` | 2 | 197 | 19 | 218 |
| `R-CALL-NOT-RENDERED` | 0 | 69 | 33 | 102 |
| `R-CONTROL-FLOW-NOT-RENDERED` | 2 | 10 | 25 | 37 |
| `R-UNCLASSIFIED` | 5 | 7 | 7 | 19 |
| `R-RESPONSE-READ-KEPT` (informational, finished work) | 1 | 2 | 10 | 13 |
| `R-HELPER-ARG-UNRESOLVED` | 0 | 0 | 8 | 8 |
| `R-RESPONSE-FIELD-UNRESOLVED` | 0 | 2 | 2 | 4 |
| `R-NESTED-HELPER-ARG-UNRESOLVED` | 0 | 0 | 4 | 4 |
| `R-TPCALL` | 0 | 2 | 0 | 2 |
| `R-NO-STORE-CALLS` | 0 | 0 | 2 | 2 |
| **Total** | **10** | **289** | **110** | **409** |

Sub-cuts:

- `R-STORE-ARG-UNRESOLVED`: 140 plain/no-provenance, 66 loop-carried, 12
  branch-dependent.
- `R-CALL-NOT-RENDERED`: 69 "not projected" (all Service B, one loop bug
  below), 25 guarded store calls + 8 guarded helper calls (Service C).
- `R-CONTROL-FLOW-NOT-RENDERED`: 28 cursor-dispatch/variant lines + 9 method
  summaries.
- `R-UNCLASSIFIED`: 9 unresolved-helper omission notes, 6 unused-scalar
  notes, 2 `tp:` placeholder markers, 1 fn-helper store-arg wording mismatch,
  1 doc-comment false positive.

Class breakdown: 382 comments (93.4%) are true semantic gaps; 13 (3.2%) are
declared external-dependency handoffs (external typed seams + tpcall); 14
(3.4%) are informational/formatting noise. The 409 token hits collapse to
about 70 semantic root causes: 339/409 (82.9%) are repeat occurrences of an
existing root cause, and 230/409 (56.2%) are exact-text repeats.

Non-TODO deterministic gaps at the same state: 6 typed external seam
functions (`return -1`, explicit-failure contract), 2 tpcall placeholder
stubs, 5 deterministic helper skeletons in one service (3 effectively
body-less), 13 ledger-skipped units, 1 SQL fidelity deviation (unmodeled
array host bind), 4 response-shape summary lines, and 13 informational
"response read kept" notes.

## Top root causes and emitters

| Rank | Root cause (generic) | Comments | Emitter / cause |
|---|---|---:|---|
| 1 | Outer business loop misclassified as an error-op-check loop and elided before rendering | 69 | `internal/flow/patterns.go` `isErrOpLoop` searches nested branches; `internal/gen/detflow.go` renderer treats the hint as elidable and records no gap |
| 2 | Loop-carried store-bind variable never dominates call site | 61 | `internal/gen/detderived.go` conservative dominance refusal; repeated per call |
| 3–8 | Plain/unresolved store-bind variables inside the same dropped loop (6 distinct root variables) | 127 | `internal/gen/deterministic.go` `detCallArgs` zero-value + TODO; repeated per call/endpoint |
| 9 | Branch-dependent store bind whose declaration initializer/branch chain is not resolved | 10 | `internal/gen/detderived.go` does not parse declaration initializers; branch chain partially resolved |
| 9 tie | Cursor variant guard family cannot be mapped to Go (duplicated across alias endpoints) | 18+10 | `internal/flow/cursor.go` innermost guard only; `internal/gen/detcond.go` rejects `NULL`/derived predicates; `detflow.go` emits `if false` scaffold when any guard fails |
| — | Remaining calls under unrendered branches/loops (Service C) | 33 | `detflow.go` branch/loop projection fails on complex predicates/array loops; calls recorded as `R-CALL-NOT-RENDERED` |
| — | Helper argument/nested-helper provenance | 12 | `internal/gen/controller_calls.go` resolver cannot bind loop/branch locals or computed values |
| — | Unresolved response fields / unused scalar / empty helpers | 12 | `internal/gen/detresponse.go`, `deterministic.go` shaping and helper accounting |

The three largest mechanisms — store-arg provenance (218), omitted calls
(102), unrendered control flow (37) — account for 87.3% of all comments. The
single Service B loop misclassification contributes 69 comments (16.9%) and
masks producers behind most of the store-arg TODOs.

## Known emitters and reason-code hygiene

- Emitters are intentionally centralized in `internal/gen/deterministic.go`,
  `detflow.go`, `detderived.go`, `detcond.go`, `detresponse.go`,
  `detrender.go`, `fncontrolflow.go`, `internal/gen/tpcall.go`, and
  `internal/gen/fncontrolflow.go`; classification lives in
  `internal/walkreport/walkreport.go`.
- Duplicate per-site/per-endpoint comments inflate the raw count; they are
  not extra semantic failures. Reporting must keep occurrence counts and
  root-cause counts separate.
- 19 unclassified comments come from missing classifier patterns plus one
  generated doc-comment mention. Registering them (and rewording the doc
  comment) is zero-risk measurement hygiene.

## Can it be resolved deterministically?

Yes for a substantial portion of the in-scope Pro*C/SQL/FML subset; no for
classes that require absent external facts or general C semantics not yet
modeled.

| Gap class | Deterministically resolvable? | Required work (recommended incremental path) |
|---|---|---|
| Loop/control-flow rendering and hint safety | Yes | Fix `isErrOpLoop` to direct loop-condition shape or require no planned events; never elide a subtree carrying planned calls; render C `for`/occurrence loops and resolve already-emitted fetch wrappers |
| Store-call argument provenance | Yes for in-corpus values | Parse declaration initializers as dominating assignments; expose derived-local analysis to predicate context; type row/scalar producers; resolve helper return/out-param values, casts, `.arr`/array subscripts, simple `sprintf` literals; keep unresolved loud |
| Cursor variant dispatch | Yes when guards map | Preserve full guard path (ancestor conjunction/`else` semantics), handle `NULL`/presence and `strcmp`/`strncmp` shapes, map scenario-axis/known derived locals; one real `if/else` chain per family; unmappable guard stays explicit dead-safe scaffold, never hoist |
| Helper call/return provenance | Partly | Resolve same-file helper return/out-param locals; for general C pointer/struct/malloc/list helper bodies keep explicit gap/typed seam unless a statement-level C subset backend is added |
| Response shaping | Partly | Source branch/helper/derived values; keep response-read-kept informational; cardinality-conflict fields need the documented P3 emission redesign, otherwise explicit |
| SQL array-host binds | Yes with a defined contract | Model bind dimensions/subscripts in IR/plan and choose slice/per-element call convention; update SQL fidelity; otherwise keep explicit bind deviation |
| External helper functions, tpcall, dynamic SQL | No without specs/code | Keep typed explicit-failure seams and Option A tpcall placeholders; no speculative synthesis |
| FML field types/schema, DB column types/Oracle semantics, preprocessor/includes | No from source alone | Accept as documented external-input boundaries; add optional field-table/schema/config inputs only as a separate feature |
| General C pointers/structs/global state/malloc logic | Not with current event walker | Requires statement/expression/type lowerer or explicit manual/typed seam; do not guess list rewrites |

## Workstreams

| ID | Workstream | Concrete touchpoints | Effort | Risk | Dependencies |
|---|---|---|---:|---|---|
| W0 | Census hygiene: register unclassified shapes, remove marker-string doc false positive, report root-cause vs occurrence counts | `internal/walkreport/walkreport.go`, its tests, `internal/gen/tpcall.go` | S | Low | none |
| W1 | Never silently elide planned work + render `for`/occurrence loops + resolve fetch-loop wrappers | `internal/flow/patterns.go`, `internal/gen/{detflow.go,fncontrolflow.go,deterministic.go}`, `internal/ir/occurrence.go` | L | High | W2 for inner predicates; W0 for measurement |
| W2 | Condition/provenance completion: declaration initializers, derived locals in predicates, row/scalar producer types, `NULL`/presence/`strncmp` policy, SQLCODE policy arms | `internal/gen/{detderived.go,detcond.go,detflow.go,deterministic.go}`, `internal/flow/errorpolicy.go` | M–L | Medium | W1 partial, can slice |
| W3 | Cursor selector dispatch completion: full guard paths, axis/derived mapping, real disjoint chain | `internal/flow/cursor.go`, `internal/gen/{detflow.go,deterministic.go}` | S–M | Medium | W2 |
| W4 | Helper call/return/derived-expression provenance; fold per-arg TODOs for already-omitted calls | `internal/gen/{controller_calls.go,deterministic.go,detderived.go,detresponse.go}` | M | Medium | W1/W2 |
| W5 | Response-shaping completion for sourced fields; optional P3 cardinality emission redesign | `internal/gen/{detresponse.go,deterministic.go}`, `internal/walk` | M–L | Medium | W2/W4 |
| W6 | Explicit boundaries: stable boundary codes for external seams/array binds/helper list logic; keep typed seams and tpcall Option A | `internal/walkreport`, `internal/gen/{fntpcall.go,fncontrolflow.go}`, `internal/plan`, `internal/convert/stubsynth.go` | S | Low | W0 |
| W7 | Reporting-only duplicate-comment consolidation (must remain separate from resolution metrics; keep structured occurrence inventory) | `internal/gen/deterministic.go`, `detrender.go`, `internal/walkreport`, `internal/convert/accounting.go` | S | Low–Medium | W0; after W1–W5 |

### Acceptance contract for every slice

- Synthetic fixtures (inline Go strings or `testdata/stripped/` mappings) per
  archetype; compile gate green; deterministic byte-identical rerun; generated
  handler/DB/model templates unchanged unless explicitly scoped; no invented
  constants; emitted + omitted sets partition planned calls/helpers; every
  omitted call/helper keeps a reason-coded TODO and structured inventory entry;
  `walkreport` has zero unclassified shapes; strict findings limited to
  declared boundary codes/waivers.

## Expected impact (after W1–W5)

| Service | Baseline | Expected after root-cause fixes | Residual explicit/boundary items |
|---|---:|---:|---|
| Service A | 10 | 6–8 | kept reads, external-helper seam calls, scalar role, fetch-loop resolution |
| Service B | 289 | 20–45 (expected ~30) | 2 tpcall placeholders + placeholder-file tokens, external helpers, small residual store/call gaps, kept reads |
| Service C | 110 | 25–50 (expected ~38) | array-loop/CF residual, date/helper/array store args, helper CF summaries, empty helper markers, response/cardinality notes, external seams, kept reads |
| **Combined** | **409** | **~51–103 (expected ~75)** | Explicit boundaries + informational notes |

Separately, duplicate-comment consolidation has a ceiling of ~254 lines but
must **not** be counted as semantic resolution. W1 alone affects ~240–260
comments in Service B (69 calls restored plus producer-dependent store args);
if inner predicates remain unmappable after W2, some calls shift from
`R-CALL-NOT-RENDERED` to `R-CONTROL-FLOW-NOT-RENDERED` rather than vanishing —
honest progress, not full closure.

## Minimum first push

1. **W0 (measurement hygiene, tiny):** classify the 19 unclassified comments,
   reword the tpcall doc marker, and emit root-cause vs occurrence counts.
2. **W1a then W1b:** first make hint elision safe ("never elide a subtree
   carrying planned events; record a gap instead"), then render C `for` and
   occurrence loops and resolve already-emitted fetch wrappers. W1a is small
   and immediately prevents silent call loss; W1b unlocks the largest TODO
   reduction in Service B.
3. **W2 (condition/provenance completion):** declaration initializers,
   derived locals in predicate context, row/scalar producer typing,
   `NULL`/presence and `strcmp`/`strncmp` policy, SQLCODE policy arms. This
   unlocks Service C branch-dependent args, cursor guard chains, guarded calls,
   and loop-body branches prepared by W1.

W7 duplicate consolidation is tempting numerically but deferred (or clearly
labelled reporting-only) so comments never masquerade as resolved behavior.
External seams and tpcall placeholders remain explicit by design.

## Key fixtures/tests to extend

- `internal/gen/detflow_test.go`, `detcursor_dispatch_test.go`,
  `detderived_controlflow_test.go`, `det_regression_fixtures_test.go`,
  `detresponse`/shaping tests, `fncontrolflow_test.go`.
- `internal/convert/det_gate_regression_test.go`, `p0_det_test.go`
  (compile gate, ledger/accounting, byte-identical rerun).
- `internal/walkreport/walkreport_test.go` classification table and shape
  fixtures (zero unclassified shapes).
- `internal/sqlchk/compare_test.go` / `normalize_test.go` if array-bind
  modeling is added (separate W6+/future feature).

## Implementation status: first push (2027-01-02, HEAD `214ff37`)

### Landed

- **W0 complete.** The remaining unclassified TODO shapes are registered on
  existing reason codes, the generated tpcall package comment no longer emits
  a marker-string false positive, and `walkreport` now reports occurrences
  alongside exact-message and normalized message-shape uniqueness/repeats
  (`total`, `unique_messages`, `repeat_occurrences`, etc.). The shape counter
  is explicitly a deterministic message-shape grouping, not a semantic
  dataflow root-cause analysis.
- **W1 complete (W1a + W1b).** `isErrOpLoop` now requires a counted `for` loop
  whose direct child checks an indexed result slot; it no longer recurses
  through nested business branches. Elidable hints cannot drop a subtree that
  carries planned store/helper events; unmappable constructs record a gap and
  calls remain omitted (never hoisted). C counted loops render for literal,
  resolved-`#define`, and proven `Foccur`/request-slice bounds; empty-header
  `for(;;)` renders only with non-empty work; ambiguous/multi-variant fetch
  loop captures resolve by the FETCH cursor name and otherwise become an
  explicit loop gap instead of ranging over an arbitrary store capture.
- **W2 complete (plus integration follow-ups).** Added simple declaration
  initializers, address-escape invalidation, assignment-aware derived locals in
  predicates, typed row/scalar producers, `strncmp(..., N)` →
  `strings.HasPrefix` only when `N == len(literal)`, explicit refusal of
  `strcmp(x, NULL)`, SQLCODE policy-arm coverage, loop-scoped repeated request
  element resolution (`request.Field[loopVar]` only when the rendered loop is
  bounded by the same repeated field and the host's latest dominating `Fget32`
  read uses the same field/index), chain-scoped else derivation (a standalone
  preceding `if` no longer contaminates the chain), numeric type inference for
  header-declared hosts with numeric SQL/default or arithmetic-assignment
  evidence, and simplification of provably tautological `!=`/`!=` disjunctions
  to `true` (avoiding go-vet suspect-or failures while preserving semantics).
  Assignment resolution now lets a dominating in-body assignment over a
  fetched host (for example `counter = counter + 1`) override the raw read
  producer.
- Synthetic regression coverage was added/extended in
  `internal/flow/patterns_test.go`, `internal/gen/detflow_loop_test.go`,
  `internal/gen/detflow_loop_scope_test.go`,
  `internal/gen/detcond_policy_test.go`, and
  `internal/gen/det_regression_fixtures_test.go`; local-only fixtures were
  updated where literal `for` loops are now intentionally renderable.
- Deterministic verification at `214ff37`: all three service runs exit 0,
  `compile_ok=true`, staged trees are byte-identical on rerun, and `walkreport`
  reports zero unclassified shapes. Strict `walkreport` passes for Service A
  and Service C; Service B's only strict finding is the declared tpcall
  placeholder boundary.

### Measured result vs baseline (`43e92bb` → `214ff37`)

| Service | Baseline TODO occurrences | Final TODO occurrences | Final breakdown |
|---|---:|---:|---|
| Service A | 10 | 8 | 1 kept-read + 3 unresolved-helper boundary + 4 semantic |
| Service B | 289 | 56 | 31 kept-read + 4 tpcall boundary + 2 unresolved-helper + 19 semantic |
| Service C | 110 | 107 | 10 kept-read + 4 unresolved-helper + 93 semantic |
| **Combined** | **409** | **171** | **42 informational + 13 declared boundary + 116 semantic** |

Semantic TODO occurrences therefore drop from 382 to 116 (about 70%); raw
occurrence total drops 58%. Service B drops from 289 to 56 (mostly because the
large previously omitted loop/branch chain now renders and its producers feed
store arguments). Service C is the main remaining opportunity: its 93 semantic
occurrences are dominated by unrendered cursor-variant guards, helper-argument
gaps, and response-shaping gaps (W3–W5), which were intentionally not part of
the minimum first push.

### Deliberately deferred / observations

- W3 (full cursor selector guard-path mapping/real disjoint chain), W4
  (helper return/out-param and derived-expression provenance), W5
  (response-shaping completion/cardinality redesign), W6 (boundary-code
  polish), and W7 (reporting-only duplicate consolidation) remain open.
- The raw combined count is still above the earlier post-W1–W5 estimate
  because Service C was largely untouched; the plan's expected range assumed
  W3–W5 as well. No duplicate-comment consolidation was counted as resolution.
- `strcmp(x, NULL)` remains an explicit refusal because in C it is undefined
  behavior rather than an emptiness check; `strncmp` lengths other than the
  literal's exact byte length remain refused.
- Hosts declared only in included headers are typed only when source facts
  prove numeric kind; otherwise predicates keep the explicit gap rather than
  guessing.

