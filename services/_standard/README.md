# The converted-batch standard

Status: reference implementation is `services/_standard/example/`; its tests
run with no database and no third-party package.

**New here?** Read `GUIDE.md` first — it is the plain-language, end-to-end
explanation. This file is the normative contract; the guide is the tour.

```sh
python3 -m unittest discover -s services/_standard -t . -p 'test_*.py' -v
```

The kit currently runs 21 tests: the anonymized repository/service example,
its external hand-off cases, the fakes, and the external-call contract.

This standard exists to make a converted Pro*C batch:

1. **Standard** — the same file layout, class shapes, return contract and
   transaction API in every batch.
2. **Simple** — plain Python: named binds, one statement per method, no
   metaprogramming, no hidden globals.
3. **Debuggable** — a run id on every line, an execution trace on every
   repository, and a log line per step with named fields.
4. **Testable** — table-driven repository tests for every SQL statement and
   flow tests that prove which repository call happens on which branch.
5. **Free of schema names outside the SQL** — services, tests, logs and the
   framework never name a table. Only the generated SQL constants do, because
   they are the source statement.

Application invocation context (`main.py` / `api.py`, split from
`mainapi.txt`) is recorded in `APP_INVOCATION.md`: the job registry, the API
trigger, per-job inputs, exit/HTTP mapping and the known registry drift.

---

## 1. File layout

Every batch is a package. Keep every file under ~400 lines and never split a
method across files.

```
services/<batch>/
    __init__.py
    <batch>_repository.py        # SQL constants + Repository class
    <batch>_service.py           # orchestration only: no SQL, no cursor
    <batch>_externals.py         # injected seams (mail, FIFO, remote service)
    test_<batch>_repository.py   # table-driven contracts (one per statement)
    test_<batch>_service.py      # flow contracts (one per branch)
```

Optional, only when the source has them:

```
    <batch>_purge.py             # extracted loop, same call order
    fn_<helper>.py               # converted sibling helper
```

The generated SQL constant is the **only** place a table name appears. It is
input-derived data, not a literal in service or test code. Do not copy it into
log messages, docstrings, fixture names or the test tables.

### Class design at a glance

| Class | Owns | Never does |
|---|---|---|
| `<Batch>Repository(BaseRepository)` | SQL constants, binds, rows, `transaction()` | business gates, logging of business events, external calls |
| `<Batch>Service(BaseService)` | source order, gates, counters, `BatchResult` | SQL, cursors, `commit()`/`rollback()`, building shell strings |
| `Externals` | target lookup, input validation, chain guard, call audit/logs | SQL, business decisions, retry policy hidden from the service |
| `Target` / `Transport` | one boundary: callable, argv process or remote adapter | policy, status mapping, logging decisions |
| `BatchResult` / `CallResult` | the machine-readable outcome | behaviour or side effects |
| `RepoCase` / `ServiceCase` | one test row | production code |

Dependency direction is one-way: service → repository, service → externals,
and nothing → service. A repository or an external adapter must be usable in
isolation.

## 2. Repository layer

One class, one public method per statement, no cursors in the signature.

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

### Names

| Thing | Rule | Example |
|---|---|---|
| constant | `<VERB>_<ENTITY>_QUERY[_<DISCRIMINATOR>]` | `UPDATE_ACCOUNT_STATUS_QUERY` |
| method | `<verb>_<entity>[_<discriminator>]` | `update_status` |
| bind | `sql_<name>` (business key), `c_<name>` (control) | `sql_acc_id`, `c_mode` |
| OUT bind | `v_<name>` | `v_row_id` |
| row type | `<Entity>Row` | `AccountRow` |

Never emit `__` or a trailing `_` in a name. The operation string passed to
`fetch_one`/`execute` is the constant name, so a log line or exception names
the statement without showing its text.

### Return contract

| Statement | Returns | Zero rows | Driver error |
|---|---|---|---|
| `SELECT` at most one | `Optional[Row]` | `None` | `RepositoryError` |
| required single row | `Row` | `NoRowsError` | `RepositoryError` |
| `SELECT` many | `list[Row]` | `[]` | `RepositoryError` |
| `INSERT` (no RETURNING) | `int` rowcount | `0` | `RepositoryError` |
| `UPDATE` | `int` rowcount | `0` | `RepositoryError` |
| `DELETE` | `int` rowcount | `0` | `RepositoryError` |
| `MERGE` | `int` rowcount | `0` | `RepositoryError` |
| `TRUNCATE` | `int` rowcount | n/a | `RepositoryError` |
| `INSERT ... RETURNING` | returned value | n/a | `RepositoryError` |

Zero affected rows is a **value**, not an exception. The service decides
whether zero is a failure (`if updated == 0: raise RowError(...)`) because only
the service knows the business rule.

### Binds

Named binds only, always a dict:

```python
{"sql_acc_id": acc_id, "sql_status": status}
```

Never build SQL with f-strings or `%`. If the legacy source built a statement
with `sprintf`, the converter keeps it as a constant template and names the
arguments; it does not inline values.

### Transactions

```python
with self.repo.transaction():
    self.repo.update_status(...)
    self.repo.insert_ledger(...)
```

- One block per legacy `tpbegin`/`tpcommit` (or `fn_equ_begintran`/`committran`).
- A call inside a block reuses the block's connection; the block commits once.
- A call outside a block owns one statement-level scope.
- Nested `transaction()` joins the outer block.
- The **router** commits on a clean exit and rolls back on an exception. The
  service never calls `commit()` or `rollback()`.
- A read inside a write block reuses that connection; a read outside uses the
  READ mode.

## 3. Service layer

The service is a readable transcript of the source. It owns ordering, gates,
counters, and logging. It owns no SQL.

```python
class TAccountService(BaseService):
    service_name = "bat_t_account"

    def __init__(self, repo=None, externals=None):
        super().__init__(repo or TAccountRepository(DatabaseRouter()), externals)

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

1. **One entry point**: `process_daily_batch(workers=1, process_date=None, ...)`.
2. **Keyword repository calls**: `repo.update_status(acc_id=..., status=...)`.
   This is what makes a flow test readable and unambiguous.
3. **One transaction per legacy block**, not per statement and not per method.
4. **Recoverable row failure**: catch `RowError`, log an error with the key,
   record the failure, continue. Fatal failure: let it propagate.
5. **Return `BatchResult`**, never `None` and never a bare dict. `run()` is the
   process boundary: it sets the run id, logs start/end, and turns an unhandled
   exception into `BatchResult(status="FAILED")`. `process_daily_batch()` itself
   propagates, so a test can assert the exact failure.
6. **External seams are injected**, never imported and called directly:
   `self.externals.send_mail(...)`, `self.externals.launch_fifo(...)`. The
   default implementation may log; it must never silently skip work.
7. **No `print`**, no f-string log messages, no `except Exception: pass`.

### Status values

| Status | Meaning |
|---|---|
| `SUCCESS` | everything intended ran |
| `PARTIAL` | some rows failed, the rest committed |
| `SKIPPED` | a gate said there was nothing to do |
| `FAILED` | the batch stopped; `error` is set |

## 4. External calls and batch chains

A batch may call another batch, an SVC, or a common script. They use one
object, `Externals`, but **three explicit methods**: the arguments and the
failure policy differ, and a generic `invoke(kind, ...)` would hide that.

```python
from services._standard.externals import Externals, NO_INPUTS, Target

externals = Externals(targets=[
    Target.inprocess("bat_followup", run_followup_callable),
    Target.process("bat_archive", ["/opt/batch/run_archive"]),
])
```

### 4.1 The call matrix

| Callee | Method | Inputs | Wait? | Failure default |
|---|---|---|---|---|
| batch, no inputs | `call_batch(name, inputs=NO_INPUTS)` | none, explicit | sync | raise |
| batch, with inputs | `call_batch(name, inputs={"process_date": d})` | named values | sync | raise |
| batch, fire-and-forget | `call_batch(name, inputs=..., mode="detached")` | named values | no | `ACCEPTED`, never raises |
| SVC, request/reply | `call_service(name, payload={...})` | payload dict | sync | raise |
| SVC, legacy `tpacall` | `call_service(..., async_=True, no_tran=True)` | payload dict | enqueue only | `ACCEPTED` |
| SVC, recoverable | `call_service(..., required=False)` | payload dict | sync | returns `FAILED` |
| mail/status script | `run_script(name, args=(...))` | argv list | sync | `FAILED` (optional) |

`NO_INPUTS` is the **only** way to say "this call has no inputs". `None` is a
`ConfigError`, so a forgotten argument cannot silently become empty.

### 4.2 How the call is made

- **In-process** (`Target.inprocess`): calls a Python callable with keyword
  arguments. Used for co-located batches and every test.
- **Process** (`Target.process`): `argv` + `--key=value` for each input,
  `shell=False`, `start_new_session=True` for detached. Values never reach a
  shell.
- **Remote/SVC**: implement a `Transport` (or a target handler) that maps the
  `Request` to the Tuxedo/HTTP call. The caller still uses `call_service`.
- A detached call records `pid` and `log_path`; its later failure is not
  raised in the parent. That is the legacy `nohup ... &` contract.
- A synchronous call has a deadline (`timeout_s`). A timeout is
  `ExternalTimeoutError` when `required`, `TIMEOUT` when optional.

### 4.3 Chain safety

Every call carries `run_id`, `call_id`, `depth` and `chain`. Before dispatch:

- a repeated `kind:target` in the chain raises `ExternalChainError`;
- `depth > max_depth` (default 8) raises `ExternalChainError`;
- more than `max_calls` (default 500) raises `ExternalChainError`.

Child processes receive `BATCH_RUN_ID`, `BATCH_CALL_ID`, `BATCH_DEPTH` and
`BATCH_CHAIN`. A child that builds `Externals.from_env(...)` resumes the same
chain. This is what stops `bat_a -> bat_b -> bat_a`.

### 4.4 Common seams

| Legacy | Standard |
|---|---|
| `fn_rgstr_bat('R'/'U', ...)` | `with externals.registration(service_name): ...` (or `claim`/`release`) |
| `fn_bat_pst_msg(...)` | `externals.publish_status(message, tag=...)` |
| `fn_pre_prcs_varg(..., 0/1, ...)` | `externals.pre_post_hook(stage)` |
| mail scripts | `externals.send_mail(template, inputs=...)` (sugar over `run_script`) |

These are log/audit seams by default. A real single-instance registration
adapter may override `claim`/`release`; it must still release in `finally`.

### 4.5 Logging and audit

Two INFO lines per call:

```
batch.call target=bat_followup mode=sync required=True call_id=... run_id=... depth=1 input_keys=['process_date'] inputs_hash=1a2b3c4d
batch.end  target=bat_followup status=SUCCESS exit_code=0 duration_ms=12.4 error=None
```

- Values are never logged; keys and an 8-character hash are.
- `externals.audit` is the bounded record; `trace_text()` is the failure
  summary a service can log.
- A detached call's stdout/stderr goes to `log/<call_id>.log`.

### 4.6 Testing external calls

```python
externals, transport = T.fake_externals()
transport.on("service", "SVC_X", status="ACCEPTED")
service = MyService(repo=repo, externals=externals)
...
req = transport.requests_of("service", "SVC_X")[0]
assert req.mode == "async" and req.options["no_tran"] is True
```

`fake_externals()` keeps the real validation, chain guard, status mapping and
logging; only the process/network boundary is fake.

### 4.7 What the generator emits

`convertbatchpy` emits `self.externals.call_service(...)` for `tpcall`/
`tpacall`, `self.externals.run_script(...)` for `system`, `call_batch(...,
mode="detached")` when the preceding `sprintf` is a `nohup bat_*` command,
and `claim`/`publish_status`/`pre_post_hook` for the common seams. The
service constructor takes `externals=None`, and the output contains
`core/externals.py`. A payload the converter cannot reconstruct is
`NO_INPUTS` plus a visible `tuxconv:SEAM[...]` marker — never an invented
field.

## 5. Logging and runtime debugging

Configure once at the process entry:

```python
from services._standard.logging_setup import configure
configure("INFO", logfile="log/batch.log")
```

Every line then carries `time level [run_id] module:line message`.

| Level | Use |
|---|---|
| `debug` | SQL operation name, rowcount, branch detail (off by default) |
| `info` | step start/end, business key, counts, business skips |
| `error` | any failure: a recoverable row failure, a failed optional external call, or the one boundary failure |

There is deliberately **no `warning` and no `fatal` level**. Whether a failure
stops the batch is the exception/`BatchResult` contract, not the log level.
`logger.exception(...)` is used once at the process boundary and emits at
`ERROR`.

Rules:

- `self.log_step("step.name", key=value)` for entries; `self.log_skip(...)` for
  gates; `logger.exception` once in `BaseService.run`.
- Log **names**, not values, for personal data. Bind *values* never appear in
  an exception or the trace.
- Each repository keeps a bounded `trace` and `trace_text()`. On failure, the
  service can log it; tests print it automatically. This is the "what did the
  DB layer actually execute?" answer without a debugger.

Example failure:

```
ERROR [bat_t_account-20261119-12345] app.services.bat_t_account:104 batch.failed
Traceback (most recent call last): ...
  last 2 statement(s):
    #1 FETCH_ACCOUNT_QUERY READ binds=['sql_account_key'] rowcount=1
    #2 UPDATE_ACCOUNT_STATUS_QUERY WRITE binds=['sql_acc_id', 'sql_status'] rowcount=0
```

## 6. Testing standard

Two tables, both stdlib `unittest`, both no database.

### Repository: one row per statement variant

```python
CASES = (
    RepoCase("update: one row", "update_status", "update",
             const="UPDATE_ACCOUNT_STATUS_QUERY",
             binds={"sql_acc_id": "A1", "sql_status": "DONE"},
             kwargs={"acc_id": "A1", "status": "DONE"},
             rowcount=1),                       # returns 1
    RepoCase("update: zero rows", ..., rowcount=0),          # returns 0
    RepoCase("update: driver error", ..., error=DatabaseError("constraint"),
             expect_error=RepositoryError),                  # raises
    RepoCase("fetch: one row", "fetch_account", "select_one",
             const="FETCH_ACCOUNT_QUERY",
             binds={"sql_account_key": "A1"}, kwargs={"account_key": "A1"},
             rows=(("A1", "ACTIVE", 10.0),), mode="read"),
)

class TestAccountRepository(RepositoryContractTest):
    module = R
    repository = R.TAccountRepository
    CASES = CASES
```

The runner asserts: exact SQL constant, exact bind dict, read/write mode, the
return value or exception (type + message), one statement, and commit/rollback
scope. A row can set `rows`, `rowcount`, `rowid`, `error`, `expect_error`,
`expect_message`, `returns`, `out_bind`.

### Service: one row per branch

```python
CASES = (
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
        expect_status="SUCCESS"),
    ServiceCase("missing account skips", results={"fetch_account": [None]},
                expect_calls=(Call("fetch_account", kwargs={"account_key": "A1"}),),
                forbid_calls=("update_status", "insert_ledger"),
                expect_transactions=0, expect_status="SKIPPED"),
)

class TestAccountService(ServiceContractTest):
    service = TAccountService
    CASES = CASES
```

The runner asserts: exact call order (method + keyword arguments), forbidden
calls (the branch did not run), transaction count, returned status/counters, or
the propagated exception. This is the "the service calls the DB layer in this
flow" contract.

### Why two tables

- A repository row answers *"what does this statement return?"*.
- A service row answers *"which statements run on this branch?"*.

Neither re-parses Pro*C, and neither needs a DSN. The generated suite in
`pygentest` remains the structural gate; this kit is the behavioural gate.

## 7. Anonymization rule

- The real bundle (`batchservicerefs.txt`) and its extracted tree
  (`pythonBatchReal/`) are **git-ignored**: they contain production schema
  identifiers.
- Committed framework/example/test code uses generic names only
  (`T_ACCOUNT`, `T_LEDGER`, `T_STAGE`).
- Generated SQL constants necessarily contain the source table names. Treat
  generated output as data: keep it out of the repo, or run the converter with
  the local mapping config and commit only the review artifacts.
- Do not copy a table or column name into a docstring, a fixture, a log
  message, or a constant name in service/test code.

## 8. Adopting it in the converter

The Go pipeline already emits the pieces; encode this standard by changing the
emitters, not by hand-editing each batch. Current status:

1. **Pending** — split the flat module into `<module>_repository.py` /
   `_service.py`.
2. **Partial** — repository methods have named binds, an operation name, a
   bounded execution trace (`repo.trace`/`trace_text()`) and the DML
   rowcount/RETURNING contract; the generated class still owns its
   transaction shell rather than subclassing `BaseRepository`.
3. **Done** — `with self.repo.transaction():` from the recognised
   `tpbegin`/`tpcommit` pairs; never per statement.
4. **Done** — the service subclasses the generated `BaseService`, returns
   `BatchResult`, and `core/batch_runtime.py` carries the run-id logging and
   the process boundary. Repository calls use keyword arguments.
5. **Pending** — split into `test_<module>_repository.py` and
   `test_<module>_service.py`; the existing `pygentest` suite is the
   structural gate, not this behavioural table.
6. **Done** — a module that fails `python3 -m py_compile` is not written and
   fails the run.
7. **Done** — external seams emit `call_service`/`call_batch`/`run_script` and
   the output writes `core/externals.py`.
8. **Pending** — a local identifier alias map at naming time (SQL text stays
   verbatim).

See `PROC_CONVERSION_RULES.md` for the per-construct rules and the measured
gaps on the four new Pro*C sources.
