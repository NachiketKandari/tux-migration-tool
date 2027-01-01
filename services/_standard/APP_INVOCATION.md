# How the application invokes batches (main.py / api.py)

This note is the context behind the service standard: the extracted
`<app>/main.py` and `<app>/api.py` show how jobs are actually triggered. The
source files are local-only (git-ignored), so the contract is recorded here.

The short version: **the sample application has two divergent registries and
two divergent call paths.** The standard below is what a converted batch should
look like; the gap list is what the current entrypoints still do.

## 1. CLI path (`main.py`)

`run_job(...)` (`main.py:37`) does:

1. generate a UUID and set it as the runtime request id (`main.py:39-40`);
2. resolve `JOB_REGISTRY[job_name]` → `(module, class)` (`main.py:57-59`);
3. `importlib.import_module(module)`, `getattr(module, class)`, and
   `service_class()` — a **no-argument constructor** (`main.py:60-61`);
4. call `service_instance.process_daily_batch(workers=..., **group_kwargs)`
   (`main.py:64-79`);
5. catch every `Exception`, set `status = "FAILED"` (`main.py:81-83`);
6. log start/end metrics and return `"SUCCESS"` or `"FAILED"`
   (`main.py:85-101`).

The CLI (`main.py:104-140`) requires `--job_name` and accepts
`--workers=4`, `--process_date`, and the per-job arguments below. A
`"FAILED"` return becomes `sys.exit(1)`; validation failures also exit 1;
argparse errors exit 2.

### Registry

`main.py:14-27` maps every job name to `(module, class)`. The entries are
conventional batch modules; the names differ per installation, so represent
them as data rather than hard-coding them in code:

```
JOB_REGISTRY = {
    "<job-a>": ("services.<job_a_module>", "<JobAService>"),
    "<job-b>": ("services.<job_b_module>", "<JobBService>"),
    ...
}
```

### Input groups

`main.py` does not pass a generic kwargs bag; it adds fields only for four
job sets (`main.py:31-34`, applied at `66-78`):

| Jobs | Extra kwargs |
|---|---|
| one date-driven job | `target_year` |
| one entity job | `item_key`, `tenant_code`, `category_code`, `source_ref`, `target_ref` |
| one transfer job | `from_channel`, `to_channel`, `item_name`, `stop_flag`, `record_id`, `mode_code` |
| one upload job | `run_mode` |
| everything else | only `workers` |

`--process_date` is declared (`main.py:108`) but **never reaches `run_job`**
(`main.py:37,135`). A batch that accepts `process_date` cannot be back-dated
through this CLI.

## 2. API path (`api.py`)

`api.py` is a FastAPI trigger with **no authentication** and one endpoint:

- `POST /initiate-batch/` (`api.py:52-53`), `async def`;
- `BatchRequest` (`api.py:22-38`) mirrors the CLI fields, with
  `tenant_code` / `source_ref` / `target_ref` typed as `int`;
- `create_response` (`api.py:48-50`) returns `400` for a body whose
  `status == "FAILED"`, otherwise `200`.

It validates a **five-name subset** (`api.py:40-46`) and then takes one of two
paths:

1. **one in-process job** (`api.py:145-148`): imports the service class,
   constructs it with no arguments, calls `process_daily_batch(...)`, and feeds
   the **returned dict** directly to `create_response`.
2. **everything else via subprocess** (`api.py:151`): builds a `main.py`
   command line and runs the configured binary with
   `subprocess.run(..., stdout=PIPE, stderr=STDOUT, text=True)`. There is no
   timeout, no `check`, and no cwd/env.

Failure text is scraped from stdout: the first line containing `[ERROR`,
`[CRITICAL` or `Exception`, else the last non-empty line
(`api.py:153-166`). Success discards stdout entirely; the batch's own
`BatchResult`, run id and log path are not returned.

`run_uuid` is generated (`api.py:141-142`) but never logged or returned, and
`set_runtime_request_id` is never called. The API therefore has no
correlation with the child batch's logs.

### API/CLI drift

| Point | `main.py` | `api.py` |
|---|---|---|
| Registry | every job, module+class | subset, no mapping |
| Dispatch | in-process import | subprocess, one job in-process |
| Per-job params | full set | reduced set |
| `process_date` | accepted, dropped | forwarded to CLI, then dropped |
| Failure detection | exception only | exit code + stdout scrape |
| Return value | ignored | used only for the in-process job |

## 3. What the current services actually expose

The registry is not verified against the code. Typical mismatches found in the
extracted tree:

| Job | Status |
|---|---|
| most registered jobs | class + constructor + `process_daily_batch` present |
| one in-process job | present, but annotated `-> None` while returning dicts |
| one calculator job | class present, module import is broken (the helper module does not exist) |
| one upload job | source exists only in the root tree, not under the app package |
| several registry entries | no source module in this checkout |

Signature drift is common: a service accepts `process_date=None` but the CLI
never forwards it; another returns a dict that the CLI ignores. Some
implemented services are **not registered at all**.

## 4. The invocation contract a batch should satisfy

This is the target; it is not what `main.py`/`api.py` do today.

### 4.1 Service entry point

```python
def process_daily_batch(self, workers=1, process_date=None, **job_inputs) -> BatchResult:
```

- `workers` and `process_date` are invocation-level, always accepted.
- Job inputs are explicit named parameters, validated by the runner.
- **No inputs** is explicit: a job with no inputs takes only `workers` /
  `process_date`; the runner passes no business keys.
- Return `BatchResult` (status/processed/failed/skipped/run_id). Never return
  `None` or a raw dict; the runner cannot tell success from a dict.

### 4.2 Constructor

```python
def __init__(self, repo=None, externals=None):
    super().__init__(repo or <Repo>(DatabaseRouter()), externals)
```

The runner injects `repo`/`externals`; defaults keep unit tests and
standalone use working. No DB work at import time.

### 4.3 Job metadata

A job should be declared once, not in two registries:

```python
JobSpec(
    name="<job-a>",
    service="services.<job_a_module>:<JobAService>",
    fields=(
        Field("item_key", required=True, group="entity"),
        Field("tenant_code", required=True, group="entity"),
        Field("category_code", group="entity"),
        Field("source_ref", required=True, group="entity"),
        Field("target_ref", required=True, group="entity"),
    ),
    singleton=True,
)
```

Both the CLI and the API consume the same `JobSpec`; one validates inputs,
builds a `JobRequest`, injects dependencies, calls `BaseService.run`, and maps
the `JobResult`. This removes the "silently ignored argument" and "two
registries" classes of bug.

### 4.4 Inputs

- Encode values as named inputs, never positional argv assembled by hand.
- Dates are `YYYY-MM-DD`; entity/item/tenant codes stay **strings**
  (leading zeros matter). The current API's `int` typing is a bug.
- Unknown keys are a `ConfigError`, not silently ignored.
- A child batch invoked from another batch uses
  `Externals.call_batch(name, inputs=...)` (see `README.md` §4), not
  `os.system` and not a second registry.

### 4.5 Status, exit codes and HTTP

| Outcome | CLI exit | HTTP | Body/`error_code` |
|---|---:|---:|---|
| `SUCCESS` | 0 | 200 | `SUCCESS` |
| `PARTIAL` | 0 | 200 | `PARTIAL`, counts |
| `SKIPPED` | 0 | 200 | `SKIPPED` |
| invalid input / unknown job | 2 | 400 | `INVALID_INPUT` |
| already running | 3 | 409 | `LOCKED` |
| external timeout | 1 | 504 | `EXTERNAL` |
| fatal batch error | 1 | 500 | `BATCH` |
| unexpected exception | 1 | 500 | `INTERNAL` |
| accepted detached run | 0 | 202 | `ACCEPTED`, `run_id` |

A failed batch is a **server-side failure**, so HTTP `500`, not `400`.
Detached runs return `202` with a `run_id`; the client polls a status
endpoint rather than holding the request open for hours.

### 4.6 Correlation and duplicate runs

- One `run_id` per invocation, created at the outer boundary (CLI/API) and
  carried by `BaseService.run`; child batches keep the parent run id and get a
  `call_id`/`depth` (see `externals.py`).
- `singleton=True` jobs wrap the run in `externals.registration(name)`.
  That is the single-instance seam; a process-local set is not sufficient
  under multiple API workers.
- The runner logs `job`, `caller` (`cli`/`api`/`batch`), `run_id`, input keys
  and the final status.

## 5. Open work

1. One `services/_standard/jobs.py` (`JobSpec`, `Field`, `JobRequest`,
   `JobResult`, `classify`, `run_job`) and one registry consumed by CLI/API.
2. A `legacy=True` adapter so dict/None-returning services can migrate
   without a flag day.
3. Fix the extracted registry drift: missing modules, a broken import, a
   source-path mismatch, and `process_date` forwarding.
4. Let `convertbatchpy` emit a `JobSpec` next to each converted service so
   the registry is generated, not hand-edited.
5. Make the API async-safe (`asyncio.to_thread` or a queue), add timeouts,
   authenticate, and return `BatchResult.as_dict()` rather than scraping
   stdout.

Until 1-4 land, treat `main.py`/`api.py` as **evidence of the current
invocation surface**, not as the standard.
