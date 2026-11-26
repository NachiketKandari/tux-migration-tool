# Pro*C → Python conversion rules (measured on the four new sources)

This note is the pipeline side of the standard in `README.md`. It records what
the current converter does with the four Pro*C files in the local bundle, and
the rules the emitter needs so the output fits the standard. The sources are
local-only; this note deliberately refers to **batch A–D** and to statement
numbers, not to schema names.

Measured with:

```sh
go build -o /tmp/tc ./cmd/tuxconv
/tmp/tc convertbatchpy <source>.pc -no-llm -out /tmp/bp
python3 -m py_compile /tmp/bp/*.py
```

## 1. Current result

| Batch | Source lines | Entry/helper functions | SQL sites seen | Unique statements | Constants emitted | Constants in the hand-written counterpart | `py_compile` |
|---|---:|---:|---:|---:|---:|---:|---|
| A | 762 | 1 + 2 helpers | 14 | 14 | 14 | 16 | ok |
| B | 659 | 1 | 13 | 11 | 11 | 13 | ok |
| C | 1187 | 1 | 39 | 31 | 33 | 31 | ok |
| D | 941 | 1 + 6 helpers | 9 | 5 | 5 | 13 | ok |

The generated service body is `tuxconv:PARTIAL` for all four (reason-coded
TODOs remain), and the repository half is emitted and importable. One older
fixture used to emit `&(x)`, which is not Python; the
unary-address-of renderer is fixed, and the converter now **refuses to write**
a module that fails `python3 -m py_compile` (the write gate in
`cmd/tuxconv/batchpy.go`).

## 2. The dominant gap: non-entry functions are not converted

The converter converts the entry function (`main`) and, with
`batchpy.helpers: auto`, a *sibling file* whose function the entry calls. It
does **not** extract SQL from helper functions defined in the same file.

That explains the largest count gaps:

- **Batch A** loses two statements from its in-file error helper.
- **Batch B** folds two duplicate updates; the rest match.
- **Batch D** loses eight statements from six in-file helpers. The hand
  conversion has 13 statements; the emitter sees 5.

This is not a parsing failure: the statements are in the file. It is a
selection failure. The fix belongs in the plan stage: walk every non-entry
function, apportion its SQL to a repository method, and emit the helper as a
service method (or a `fn_*.py` module) that calls those methods. A helper that
is unreachable should be recorded as an `UnsupportedSite`, not dropped.

**Acceptance:** batch D emits 13 statements, batch A emits 16, and the census
reports `residue=0` with the helper statements counted.

## 3. Rules by construct

### Transactions

| Source | Emit |
|---|---|
| `tpbegin` … `tpcommit` | one `with self.repo.transaction():` around the exact range |
| `fn_equ_begintran` … `fn_equ_committran` | same |
| `tpabort` / `fn_equ_aborttran` | no call; the exception path rolls back |
| nested `begintran` inside a helper's failure writer | mark `TODO[txn]` unless the nesting is provably a savepoint; never silently commit per statement |

Current emitters already recognise the pairs (`internal/pygen/service_body.go`).
The remaining work is to verify ranges per batch and to stop any per-statement
commit the templates may add. Do not emit `conn.commit()` in a repository
method.

### `RETURNING … INTO`

- One column → `insert_returning(..., out_name="v_row_id")`.
- Several columns → one `cursor.var` per column; return a small `NamedTuple`,
  not a list whose order the caller must remember.
- `SQLCODE = 1403` after an `UPDATE ... RETURNING` is the legacy "no row"
  check → compare the rowcount to `0`; do not raise a driver error.

### Rowcount

`sqlca.sqlerrd[2]` → `cursor.rowcount`. Never re-derive it, never concatenate
it into a free-text remark unless the legacy contract is a message: in that
case format in the service from the integer the repository returned.

### Cursors

| Source | Emit |
|---|---|
| `DECLARE`/`OPEN`/`FETCH`/`CLOSE` with a body | `for row in repo.fetch_<cursor>(...)` or `while True` + `fetchone` + a `break` on `None` |
| `ROWNUM < 2` polling loop | keep the loop; call `fetch_one` and break on `None`; do not batch-fetch |
| Fetch status feeds the body | `while True` + explicit `None` break; never a `for` that hides the status |

Every unbounded loop gets an explicit cap or a recorded stop rule. The census
already lists them; the emitter should turn each into `for _ in range(CAP)` or
a documented guard, not leave `while True` bare.

### Conditions and expressions

- `&&` → `and`, `||` → `or`, `!` → `not`.
- `strcmp(a, "X") == 0` → `a == "X"`; `strcmp(a, b) != 0` → `a != b`.
- Casts: `(char *)x` → `_text(x)`, integer casts → `int(x)`, float → `float(x)`.
- Unary `&` / `*` → drop the operator (host variable is already a value). This
  must never emit `&(x)`.
- `DECODE(:b, 'NA', COL, :b)` stays as SQL with a named bind, even though the
  bind is repeated; never inline the value.
- `rtrim`/`strncpy`/`sprintf` → `_text(...)`, slicing, `%` formatting helpers.
- Unknown expression → `# tuxconv:TODO[expr]: <source>`; never a silent
  `None`.

### Branch ladders

A ladder that chooses a statement by a business key must compare **the same
column** the source compares. Do not infer the column from the branch body.
This is the class of bug where `type` is checked as `status` and the wrong
statement runs.

### External seams

The generator now emits the standardized seam, not a bare TODO:

| Source | Emit |
|---|---|
| `tpacall("SVC_*", buf, 0, TPNOTRAN)` | `self.externals.call_service("SVC_*", payload=NO_INPUTS, async_=True, no_tran=True, required=False)` |
| `tpcall("SVC_*", ...)` | the same with `async_=False` |
| `if (tpacall(...) == -1)` | `if not (...).ok:` plus a `tuxconv:SEAM[external]` marker |
| `system("nohup bat_* <date> &")` | `self.externals.call_batch("bat_*", inputs={"process_date": <date>}, mode="detached", required=False)` |
| other `system(...)` | `self.externals.run_script(<target>, required=False)` |
| `fn_rgstr_bat('R'/'U', ...)` | `claim(...)` / `release(...)` (or the `registration()` block) |
| `fn_bat_pst_msg(...)` | `publish_status(...)` |
| `fn_pre_prcs_varg(..., stage, ...)` | `pre_post_hook(stage)` |
| FML payload fields | not reconstructed: `NO_INPUTS` plus a `SEAM` marker; never invent values |
| `Fchg32` / FML buffers / unknown `fn_*` | `TODO[seam]`; keep the call site visible |

Rules:

1. A payload the converter cannot reconstruct is `NO_INPUTS`, not a guessed
   dict. The marker says the fields still need wiring.
2. `required=False` is the default for `tpacall`/`system`: the source decides
   what failure means. A post-commit detached batch must never fail the
   parent.
3. The service constructor takes `externals=None`; the output writes
   `core/externals.py`.
4. Never build a shell string. Values go through `inputs`/`payload`, and the
   process transport uses argv with `shell=False`.
5. Never delete a seam because it has no Python equivalent. A silent deletion
   is a behaviour change; a visible seam is a review item.

### Dates and host strings

- `argv` dates are strings in C. Emit `TO_DATE(:bind, 'YYYY-MM-DD')` or parse
  and validate in Python; never rely on NLS.
- `varchar.arr` + `SETLEN`/`SETNULL` → `str` + `None`; `rtrim` → `.rstrip()`.
- A date predicate keeps its literal exactly (fidelity), but the service
  validates the input shape before the call.

## 4. Repository vs service split

Put in the **repository**:

- every SQL statement (one method each), constants, binds, row type;
- `transaction()`, connection reuse, `rowcount`, RETURNING;
- `RepositoryError` wrapping.

Put in the **service**:

- branch ladders, mode/date gates, loops, counters;
- deciding that rowcount `0` is a business failure;
- transaction blocks (as `with self.repo.transaction():` around repository
  calls, not around SQL text);
- per-row recovery (`RowError` → log + record + continue);
- injected seams.

Never put SQL, a cursor, or a commit in the service.

## 5. Ordered pipeline changes

1. **Write gate** — done: `py_compile` failure prevents the file from being
   written and fails the run.
2. **Body state** — done: `tuxconv:PARTIAL` is a distinct state; `pygentest`
   reports lifecycle claims as skipped instead of executing a partial body.
3. **External seams** — done: `tpcall`/`tpacall` → `call_service`,
   `system("nohup bat_*")` → `call_batch(..., mode="detached")`, other
   `system` → `run_script`, `fn_rgstr_bat`/`fn_bat_pst_msg`/`fn_pre_prcs_varg`
   → `claim`/`publish_status`/`pre_post_hook`. The generated module imports
   `core/externals.py` and the service constructor accepts `externals=None`.
4. **Non-entry function extraction** — highest value; closes the 8-statement
   gap on batch D and the 2-statement gap on batch A.
5. **Repository emitter** — use the return-contract table from `README.md`:
   select one/many, DML rowcount, RETURNING value; operation name on every
   call.
6. **Service emitter** — keyword repository calls, `BatchResult` returns,
   `with transaction()` from the recognised pairs, named-field logs.
7. **Test emitter** — split into `test_<module>_repository.py` and
   `test_<module>_service.py`, with the `RepoCase`/`ServiceCase` tables driven
   by the plan (`RepoMethod`, `Queries`, `Sites`, transaction ranges).
8. **Naming** — keep `<VERB>_<ENTITY>_QUERY`; add a local alias map for
   identifiers so a committed artifact need not contain a real schema name.
   Never rewrite the SQL text; fidelity is the contract.
9. **Census gate** — fail on SQL residue, on uncapped loops without a recorded
   reason, and on a helper statement that has no accounting rule.

## 6. Verification

```sh
go test ./internal/pyplan/... ./internal/pystmt/... ./internal/pygentest/... ./internal/pygen/... ./cmd/tuxconv/...
python3 -m unittest discover -s services/_standard -t . -p 'test_*.py' -v
```

Then, for each `.pc`:

```sh
/tmp/tc convertbatchpy <source>.pc -no-llm -out /tmp/bp
python3 -m py_compile /tmp/bp/*.py          # must be silent
/tmp/tc pygentest <source>.pc -module-dir /tmp/bp -out /tmp/bp
```

Expected today: repository tier green, service tier reports the partial body
honestly, and no `not audited` / syntax failure. The measured state is seven
batches GREEN (the reference batch set) with 5–6 skipped
lifecycle claims each. The generated service body carries visible
`tuxconv:SEAM[...]` markers for every external call; `call_batch(...,
mode="detached")` appears for the `nohup bat_*` hand-off.
