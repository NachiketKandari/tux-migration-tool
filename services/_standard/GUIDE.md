# The batch Python guide — start here

This is the friendly, end-to-end explanation of the work done on the
Pro*C → Python batch conversion. It ties together:

- the reference material we extracted,
- the repository/service/logging/external-call standards,
- the testing kit,
- what `convertbatchpy` now emits,
- how the real application (`main.py` / `api.py`) invokes batches,
- what is still unfinished.

The normative documents are `README.md` (the standard),
`APP_INVOCATION.md` (how jobs are triggered), and
`PROC_CONVERSION_RULES.md` (converter rules). This guide is the narrative
version: read it first.

## Contents

1. [The one-paragraph summary](#1-the-one-paragraph-summary)
2. [What is in the workspace](#2-what-is-in-the-workspace)
3. [The story in one picture](#3-the-story-in-one-picture)
4. [Before and after](#4-before-and-after)
5. [The repository standard](#5-the-repository-standard-sql-lives-here)
6. [The service standard](#6-the-service-standard-orchestration-lives-here)
7. [Logging standard](#7-logging-standard-three-levels-only)
8. [External calls and batch chains](#8-external-calls-and-batch-chains)
9. [Testing standard](#9-testing-standard)
10. [How the application calls batches today](#10-how-the-application-calls-batches-today)
11. [What convertbatchpy does now](#11-what-convertbatchpy-does-now)
12. [How to run the checks](#12-how-to-run-the-checks)
13. [What is still open](#13-what-is-still-open)
14. [Where to look](#14-where-to-look)
15. [Glossary](#15-glossary)

---

## 1. The one-paragraph summary

We took two dumps of the production Python batch application, split them into
real files, studied how batches are written and invoked, and turned that into
one standard:

> **one repository class for SQL, one service class for orchestration, three
> log levels, one external-call object for batches/SVCs/scripts, and two
> table-driven test suites.**

On top of that, we fixed the Go converter so it builds again, refuses to write
unparseable Python, recognizes a partial service body honestly, emits external
calls instead of dropping them, and passes the generated test suite on all
seven available batches.

> **If you only do one thing:** run
> `python3 -m unittest discover -s services/_standard -t . -p 'test_*.py' -v`.
> It proves the standard kit works with no database.

---

## 2. What is in the workspace

```
pythonBatchReal/                 local-only extracted reference tree
  main.py                        CLI job runner (split from mainapi.txt)
  api.py                         FastAPI trigger (split from mainapi.txt)
  services/...                   real batch/service sources
  tests/...                      real tests
  core/...                       router/logger/crypto helpers
  proc/...                       the four new Pro*C sources
  MANIFEST.md                    what came from where, hashes, line ranges

services/_standard/              the committed standard kit
  GUIDE.md                       this file
  README.md                      the normative repo/service/logging/test standard
  APP_INVOCATION.md              how main.py/api.py call batches today
  PROC_CONVERSION_RULES.md       Pro*C → Python rules + measured gaps
  repository.py                  BaseRepository
  service.py                     BaseService / BatchResult
  errors.py                      one error contract
  logging_setup.py               run-id logging
  externals.py                   batch/SVC/script invocation
  testing/                       fake DB, case tables, unittest base classes
  example/                       a runnable anonymized batch + tests

scripts/extract_refs_bundle.py   deterministic splitter for both dumps
```

`batchservicerefs.txt`, `mainapi.txt`, `batchtest/` and `pythonBatchReal/` are
**git-ignored** because they contain production schema identifiers. The
standard kit uses generic names (`T_ACCOUNT`, `T_LEDGER`, `T_STAGE`).

---

## 3. The story in one picture

```
                    ┌──────────────────────────────┐
  legacy .pc  ────► │ convertbatchpy (Go)          │
                    │ scan → IR → flow → plan      │
                    │      → repository + service  │
                    └──────────────┬───────────────┘
                                   │ writes
                                   ▼
             <module>.py   core/{db_router,externals,batch_runtime}.py
                 │
                 │ pygentest (structural gates)
                 ▼
        generated assertion suite: GREEN / findings

  hand-written standard
  ┌─────────────────────────────────────────────────────────────┐
  │ <Batch>Repository    SQL only, transaction(), return rules  │
  │ <Batch>Service       order/gates/counters/logs, no SQL      │
  │ Externals            call_batch / call_service / run_script │
  │ RepoCase/ServiceCase table-driven behavioural tests         │
  └─────────────────────────────────────────────────────────────┘
```

Two different test layers:

| Layer | Question it answers | Tool |
|---|---|---|
| `pygentest` | “Did the generator emit the right structure?” | generated suite over the emitted module |
| `services/_standard/testing` | “Does this batch behave correctly?” | table-driven repo + service tests |

---

## 4. Before and after

| Before | Now |
|---|---|
| The Go tree did not compile (`QueryRefs` arity) | `go build ./...` passes |
| A generated module could be invalid Python and still be written | `python3 -m py_compile` is a **write gate** |
| A partially translated body was treated as finished | `tuxconv:PARTIAL` is a distinct state; lifecycle claims are skipped |
| External calls were dropped as `TODO[seam]` | `call_service` / `call_batch` / `run_script` are emitted |
| Cursor constants were duplicated in repo shape | one constant per statement |
| Cursor FETCH guards were treated as strict failures | no-rows ends the loop |
| Multi-column `RETURNING` was tested as a single value | tested as a tuple |
| No repository/service contract | `BaseRepository` / `BaseService` + one error contract |
| Ad-hoc tests | `RepoCase` / `ServiceCase` tables + recording fakes |
| `warning` / `fatal` log levels | only `DEBUG`, `INFO`, `ERROR` |
| The reference dumps were one big text file | split, hashed, manifest-ed, deterministic |

---

## 5. The repository standard (SQL lives here)

One class per batch. One method per executable statement.

```python
class TAccountRepository(BaseRepository):
    def fetch_account(self, account_key):
        return self.fetch_one("FETCH_ACCOUNT_QUERY", FETCH_ACCOUNT_QUERY,
                              {"sql_account_key": account_key})

    def update_status(self, acc_id, status) -> int:
        return self.execute("UPDATE_ACCOUNT_STATUS_QUERY",
                            UPDATE_ACCOUNT_STATUS_QUERY,
                            {"sql_acc_id": acc_id, "sql_status": status})

    def insert_ledger(self, acc_id, amount) -> str:
        return self.insert_returning("INSERT_LEDGER_QUERY", INSERT_LEDGER_QUERY,
                                     {"sql_acc_id": acc_id, "sql_amount": amount},
                                     out_name="v_row_id")
```

Rules that matter:

- SQL is a module constant. The table name appears **only** there.
- Binds are named and passed as a dict. No f-strings, no `%`, no shell.
- One `transaction()` API. A call inside a block reuses its connection; the
  block commits once.
- The repository raises `RepositoryError` / `NoRowsError`. It does **not**
  decide business rules and does **not** call other batches.

Return contract:

| Statement | Returns | Zero rows |
|---|---|---|
| SELECT one | `Optional[Row]` | `None` |
| required SELECT one | `Row` | `NoRowsError` |
| SELECT many | `list[Row]` | `[]` |
| INSERT / UPDATE / DELETE / MERGE / TRUNCATE | `int` rowcount | `0` |
| INSERT … RETURNING | returned value | — |

Zero rows is a **value**, not an exception. The service decides whether zero
is a business failure.

---

## 6. The service standard (orchestration lives here)

```python
class TAccountService(BaseService):
    service_name = "bat_t_account"

    def __init__(self, repo=None, externals=None):
        super().__init__(repo or TAccountRepository(DatabaseRouter()),
                         externals or Externals())

    def process_daily_batch(self, workers=1, process_date=None, account_key=None):
        self.log_step("account.read", account_key=account_key)
        account = self.repo.fetch_account(account_key=account_key)

        if account is None:
            self.log_skip("account.missing", account_key=account_key)
            return self._result("SKIPPED", skipped=1)

        if account.status != "ACTIVE":
            self.log_skip("account.inactive", status=account.status)
            return self._result("SKIPPED", skipped=1)

        with self.repo.transaction():
            updated = self.repo.update_status(acc_id=account.acc_id, status="DONE")
            if updated == 0:
                raise RowError("status update matched no row", key=account.acc_id)
            rowid = self.repo.insert_ledger(acc_id=account.acc_id,
                                            amount=account.balance)

        self.log_step("account.done", rowid=rowid)
        return self._result("SUCCESS", processed=1, rowid=rowid)
```

Rules:

- `process_daily_batch(workers=1, process_date=None, ...) -> BatchResult`.
- The service reads like the source: same order, same gates, same loops.
- It never owns SQL, a cursor, `commit()`, or `rollback()`.
- Repository calls use keyword arguments.
- One `with self.repo.transaction():` per legacy transaction block.
- Recoverable row failure: log `ERROR`, record it, continue.
- Fatal failure: let it propagate; `run()` turns it into
  `BatchResult(status="FAILED")`.

---

## 7. Logging standard (three levels only)

| Level | Use |
|---|---|
| `DEBUG` | SQL operation, rowcount, branch detail, transaction begin/join/end |
| `INFO` | step start/end, business keys, counts, business skips |
| `ERROR` | any failure: recoverable row failure, failed optional external call, boundary failure |

There is deliberately **no `warning` and no `fatal` level**. Whether a failure
stops the batch is the exception/`BatchResult` contract, not the log level.
`logger.exception(...)` is used once at the process boundary and emits at
`ERROR`.

Every line carries `time level [run_id] module:line message`. Values are not
logged for personal data; external calls log input **keys** and a short hash.
Repositories keep a small execution trace (`repo.trace_text()`), and
`Externals` keeps an audit (`externals.trace_text()`), so a failure can be
understood without a debugger.

---

## 8. External calls and batch chains

One object, three explicit methods.

| Call | Use |
|---|---|
| `call_batch(name, inputs=NO_INPUTS)` | another batch, no inputs |
| `call_batch(name, inputs={"process_date": d})` | another batch, with inputs |
| `call_batch(..., mode="detached")` | legacy `nohup ... &`, fire-and-forget |
| `call_service(name, payload={...})` | SVC request/reply |
| `call_service(..., async_=True, no_tran=True)` | legacy `tpacall` + `TPNOTRAN` |
| `call_service(..., required=False)` | recoverable SVC failure |
| `run_script(name, args=(...))` | mail/status shell helper |

Rules:

- `NO_INPUTS` is the only explicit “no inputs” value. `None` is a
  `ConfigError`.
- Inputs are named values; the process transport builds argv with
  `shell=False`. A value never reaches a shell.
- `required=True` raises; `required=False` returns `FAILED`.
- A detached/async call returns `ACCEPTED`; its later failure is not raised in
  the parent.
- Every call carries `run_id`, `call_id`, `depth` and `chain`. Repeated
  targets, depth overflow and call-budget exhaustion raise
  `ExternalChainError`.
- Child processes receive `BATCH_RUN_ID`, `BATCH_CALL_ID`, `BATCH_DEPTH`,
  `BATCH_CHAIN`; `Externals.from_env()` resumes the chain.
- Common seams: `with externals.registration(service_name):` (batch
  registration), `publish_status(...)`, `pre_post_hook(stage)`.

This is the answer to “a batch can call another batch or an SVC”: use the same
`Externals` object, declare the target once, pass named inputs, choose sync /
detached / async, and let the chain guard stop loops.

---

## 9. Testing standard

Two tables, both stdlib `unittest`, both database-free.

### Repository: one row per statement variant

```python
CASES = (
    RepoCase("update: one row", "update_status", "update",
             const="UPDATE_ACCOUNT_STATUS_QUERY",
             binds={"sql_acc_id": "A1", "sql_status": "DONE"},
             kwargs={"acc_id": "A1", "status": "DONE"},
             rowcount=1),
    RepoCase("update: zero rows", ..., rowcount=0),
    RepoCase("update: driver error", ..., error=DatabaseError("constraint"),
             expect_error=RepositoryError),
    RepoCase("fetch: one row", "fetch_account", "select_one",
             const="FETCH_ACCOUNT_QUERY", binds={"sql_account_key": "A1"},
             kwargs={"account_key": "A1"}, rows=(("A1", "ACTIVE", 10.0),),
             mode="read"),
)

class TestAccountRepository(RepositoryContractTest):
    module = R
    repository = R.TAccountRepository
    CASES = CASES
```

The runner asserts SQL, binds, mode, return value or exception, one statement,
and commit/rollback scope.

### Service: one row per branch

```python
ServiceCase(
    "active account writes",
    kwargs={"account_key": "A1"},
    results={"fetch_account": [AccountRow("A1", "ACTIVE", 10.0)],
             "update_status": [1], "insert_ledger": ["ROW-1"]},
    expect_calls=(
        Call("fetch_account", kwargs={"account_key": "A1"}),
        Call("update_status", kwargs={"acc_id": "A1", "status": "DONE"}),
        Call("insert_ledger", kwargs={"acc_id": "A1", "amount": 10.0}),
    ),
    forbid_calls=("delete_ledger",),
    expect_transactions=1,
    expect_status="SUCCESS",
)
```

The runner asserts call order, forbidden calls, transaction count, returned
status/counters, and propagated exceptions.

External calls are tested with `fake_externals()` + `FakeTransport`; the real
validation, chain guard and status mapping still run, only the process/network
boundary is fake.

Run:

```sh
python3 -m unittest discover -s services/_standard -t . -p 'test_*.py' -v
```

---

## 10. How the application calls batches today

Full details, line references and the gap list are in
`APP_INVOCATION.md`. The short version:

- `main.py` has a job registry. It imports the class, constructs it with
  **no arguments**, calls `process_daily_batch(workers=..., **group_kwargs)`,
  and returns `"SUCCESS"`/`"FAILED"`.
- `api.py` has a **different, smaller whitelist** and is a FastAPI
  `POST /initiate-batch/`. One job runs in-process; everything else is a
  subprocess. Failure is scraped from stdout.
- The two entrypoints disagree on inputs, validation, return values and
  failure mapping. `process_date` is accepted but never forwarded.
- Several registry targets have no source module; one import is broken; one
  converted package exists only outside the app tree.

The target contract is one `JobSpec` registry shared by CLI and API, one
`JobRequest`/`JobResult`, one `BatchResult`, and one run id. That design is
written down in `APP_INVOCATION.md` §4; it is not implemented yet.

---

## 11. What `convertbatchpy` does now

| Piece | Status |
|---|---|
| Repository methods per SQL statement | emitted |
| Named binds, DML rowcount, RETURNING | emitted |
| Transaction blocks | emitted |
| Service body | `tuxconv:PARTIAL` (source order + recognised control flow; remaining gaps are reason-coded TODOs) |
| External calls | `self.externals.*` with `tuxconv:SEAM[...]` markers |
| `core/db_router.py`, `core/externals.py`, `core/batch_runtime.py` | written |
| Syntax gate | module not written on `py_compile` failure |
| Generated tests | `pygentest` structural suite |
| File split into `_repository.py` / `_service.py` | **pending** |
| `BatchResult` / `BaseService` / run-id logging | **emitted** |
| `BaseRepository` adoption (shared execution primitives) | **pending** |
| One `JobSpec` per batch | **pending** |

The reference batch set currently converts, compiles, and runs `pygentest`
GREEN. Each reports 5–6 skipped lifecycle claims because the body is
`PARTIAL`, not because the suite failed.

---

## 12. How to run the checks

```sh
# Go tool
go build ./...
go test ./...

# Python standard kit
python3 -m unittest discover -s services/_standard -t . -p 'test_*.py' -v

# Existing hand-converted reference suites (local)
python3 -m unittest discover -s services -p 'test_*.py'
python3 -m unittest discover -s tests -p 'test_*.py'

# Convert one batch and run the structural suite
go build -o /tmp/tc ./cmd/tuxconv
/tmp/tc convertbatchpy path/to/batch.pc -no-llm -out /tmp/bp
python3 -m py_compile /tmp/bp/*.py /tmp/bp/core/*.py
/tmp/tc pygentest path/to/batch.pc -module-dir /tmp/bp -out /tmp/bp
```

Expected today: `go test` green (44 packages), 21 standard-kit tests, 48
`services` tests, 43 `tests` tests, and seven GREEN `pygentest` runs with only
the documented partial-body skips.

---

## 13. What is still open

1. **In-file helper SQL** is not extracted (same-file `fn_*` helpers and
   the mail helpers). This is the largest remaining conversion gap.
2. **FML payload fields** are not reconstructed; those seams emit
   `NO_INPUTS` + a marker and need wiring.
3. **File split / `BaseRepository` adoption** in generated output (the trace and
   `BatchResult`/`BaseService` lifecycle are already emitted).
4. **One `JobSpec` registry** for CLI and API, plus the fixes for the
   registry drift in `APP_INVOCATION.md`.
5. **Identifier alias map** for schema names at naming time (SQL stays
   verbatim).
6. **API hardening**: auth, timeout, async offload, `500` for failed batches,
   return `BatchResult` instead of scraping stdout.

---

## 14. Where to look

| I want to… | Go to |
|---|---|
| see the exact standard | `services/_standard/README.md` |
| understand the app trigger path | `services/_standard/APP_INVOCATION.md` |
| change converter rules | `services/_standard/PROC_CONVERSION_RULES.md` |
| read a working example | `services/_standard/example/` |
| add a repository test | `services/_standard/testing/cases.py` (`RepoCase`) |
| add a service flow test | `services/_standard/testing/cases.py` (`ServiceCase`) |
| change generated Python | `internal/pygen/`, `internal/pyplan/`, `internal/pystmt/` |
| change external calls | `internal/pygen/seams.go`, `py_externals_file.tmpl` |
| change the log contract | `services/_standard/logging_setup.py`, `README.md` §5 |
| re-extract the dumps | `python3 scripts/extract_refs_bundle.py` |

---

## 15. Glossary

| Term | Meaning |
|---|---|
| **repository** | the class that owns SQL and the connection/transaction |
| **service** | the class that owns order, gates, counters and logging |
| **externals** | the object that calls another batch, an SVC or a script |
| **PARTIAL body** | a service body with recognised control flow and at least one reason-coded TODO |
| **pygentest** | the generated structural suite over the emitted module |
| **RepoCase** | one repository test row: binds → return/error |
| **ServiceCase** | one service flow row: fake answers → calls/result |
| **NO_INPUTS** | the explicit “this call has no inputs” value |
| **run_id** | the correlation id on every log line and external call |
| **JobSpec** | the proposed single registry entry for CLI and API (not implemented yet) |
