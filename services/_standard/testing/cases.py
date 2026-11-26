"""Table-driven contract cases for repositories and services.

A repository case is one row: input binds, the answer the fake DB returns, and
the exact result/error the method must produce. A service case is one flow:
which repository answers to feed, which calls must happen (in order), which
must not, and the status the service must return.

Both runners return a list of human-readable problems instead of raising, so
a ``unittest`` wrapper can put each row in ``subTest`` and report the row name.
"""

from __future__ import annotations

from collections import deque
from contextlib import contextmanager
from dataclasses import dataclass, field
from typing import Any, Dict, Optional, Tuple

from .fakes import FakeRouter, normalise

_UNSET = object()


@dataclass
class Call:
    """One repository call, as a service made it."""

    method: str
    args: tuple = ()
    kwargs: Dict[str, Any] = field(default_factory=dict)

    def matches(self, other):
        if self.method != other.method or self.args != other.args:
            return False
        for key, value in self.kwargs.items():
            if key not in other.kwargs or other.kwargs[key] != value:
                return False
        return True

    def __str__(self):
        bits = [repr(a) for a in self.args]
        bits += ["%s=%r" % (k, v) for k, v in sorted(self.kwargs.items())]
        return "%s(%s)" % (self.method, ", ".join(bits))


def call(method, **kwargs):
    return Call(method, kwargs=dict(kwargs))


@dataclass
class RepoCase:
    """One repository statement contract."""

    name: str
    method: str
    kind: str                      # select_one|select_many|insert|update|delete|merge|truncate
    const: Optional[str] = None    # module constant name
    binds: Dict[str, Any] = field(default_factory=dict)  # expected SQL binds
    kwargs: Dict[str, Any] = field(default_factory=dict) # method call kwargs
    mode: str = ""                 # read|write; derived from kind when empty
    rows: Tuple = ()
    rowcount: int = 1
    rowid: str = "FAKE-ROWID"
    out_bind: Optional[str] = None
    returns_kind: str = ""         # rowcount|rowid|row|rows|none
    returns: Any = _UNSET
    expect_error: Optional[type] = None
    expect_message: Optional[str] = None
    error: Optional[BaseException] = None
    sql: Optional[str] = None      # explicit SQL when const is unavailable

    def expected_mode(self):
        if self.mode:
            return self.mode
        return "read" if self.kind.startswith("select") else "write"

    def expected_value(self):
        if self.returns is not _UNSET:
            return self.returns
        if self.returns_kind == "rowcount":
            return self.rowcount
        if self.returns_kind == "rowid":
            return self.rowid
        if self.returns_kind == "row":
            return self.rows[0] if self.rows else None
        if self.returns_kind == "rows":
            return list(self.rows)
        if self.returns_kind == "none":
            return None
        if self.kind == "select_one":
            return self.rows[0] if self.rows else None
        if self.kind == "select_many":
            return list(self.rows)
        if self.kind == "insert" and self.out_bind:
            return self.rowid
        return self.rowcount


def run_repo_case(module, make_repository, case):
    """Execute one ``RepoCase`` and return a list of assertion problems."""
    problems = []
    sql = case.sql or (getattr(module, case.const, None) if case.const else None)
    if not sql:
        return ["%s: no SQL (set const or sql)" % case.name]

    router = FakeRouter()
    if case.error is not None:
        router.on(sql, error=case.error)
    else:
        router.on(sql, rows=case.rows, rowcount=case.rowcount, rowid=case.rowid)
    repo = make_repository(router)

    raised = None
    try:
        value = getattr(repo, case.method)(**(case.kwargs or case.binds))
    except Exception as exc:  # noqa: BLE001 - the contract is about any failure
        raised = exc
        value = None

    if case.expect_error is not None:
        if raised is None:
            problems.append("%s: expected %s, returned %r" %
                            (case.name, case.expect_error.__name__, value))
        elif not isinstance(raised, case.expect_error):
            problems.append("%s: expected %s, got %s: %s" %
                            (case.name, case.expect_error.__name__,
                             type(raised).__name__, raised))
        elif case.expect_message and case.expect_message not in str(raised):
            problems.append("%s: message %r does not contain %r" %
                            (case.name, str(raised), case.expect_message))
        elif case.const and getattr(raised, "operation", case.const) not in (case.const, case.method):
            problems.append("%s: error names operation %r, want %r or %r" %
                            (case.name, getattr(raised, "operation", None),
                             case.const, case.method))
    else:
        if raised is not None:
            problems.append("%s: raised %s: %s" %
                            (case.name, type(raised).__name__, raised))
        else:
            expected = case.expected_value()
            if value != expected:
                problems.append("%s: returned %r, want %r" % (case.name, value, expected))

    if not router.log:
        problems.append("%s: no statement executed" % case.name)
        return problems

    if len(router.log) != 1:
        problems.append("%s: %d statements executed, want 1: %r" %
                        (case.name, len(router.log), router.sqls()))

    executed = router.log[0]
    if executed.sql != normalise(sql):
        problems.append("%s: executed SQL differs from %s\n  got:  %s\n  want: %s" %
                        (case.name, case.const or "the case SQL", executed.sql, normalise(sql)))

    actual_binds = dict(executed.binds or {})
    if case.out_bind:
        actual_binds.pop(case.out_bind, None)
    if actual_binds != case.binds:
        problems.append("%s: binds %r, want %r" %
                        (case.name, actual_binds, case.binds))

    wanted_mode = case.expected_mode().upper()
    if executed.mode != wanted_mode:
        problems.append("%s: mode %s, want %s" % (case.name, executed.mode, wanted_mode))

    txn = executed.txn
    if case.expect_error is not None:
        if wanted_mode == "WRITE" and router.rollbacks != [txn]:
            problems.append("%s: rollbacks %r, want [%d]" %
                            (case.name, router.rollbacks, txn))
    elif wanted_mode == "WRITE":
        if router.commits != [txn]:
            problems.append("%s: commits %r, want [%d]" %
                            (case.name, router.commits, txn))
        if router.rollbacks:
            problems.append("%s: unexpected rollbacks %r" % (case.name, router.rollbacks))
    else:
        if router.commits or router.rollbacks:
            problems.append("%s: read opened a write scope (commits=%r rollbacks=%r)" %
                            (case.name, router.commits, router.rollbacks))

    if problems:
        problems.append("  trace:\n" + repo.trace_text())
    return problems


@dataclass
class ServiceCase:
    """One service flow: inputs, fake repo answers, expected calls/result."""

    name: str
    kwargs: Dict[str, Any] = field(default_factory=dict)
    results: Dict[str, Any] = field(default_factory=dict)
    errors: Dict[str, Any] = field(default_factory=dict)
    expect_calls: Tuple[Call, ...] = ()
    forbid_calls: Tuple[str, ...] = ()
    expect_transactions: Optional[int] = None
    expect_raises: Optional[type] = None
    expect_message: Optional[str] = None
    expect_status: Optional[str] = None
    expect_processed: Optional[int] = None
    expect_failed: Optional[int] = None
    expect_skipped: Optional[int] = None
    expect_result: Dict[str, Any] = field(default_factory=dict)
    entrypoint: str = ""


class RecordingRepository:
    """A repository double that records calls and serves queued answers."""

    def __init__(self, results=None, errors=None):
        self._results = {name: deque(value if isinstance(value, (list, tuple)) else [value])
                         for name, value in (results or {}).items()}
        self._errors = {name: deque(value if isinstance(value, list) else [value])
                        for name, value in (errors or {}).items()}
        self.calls = []
        self.events = []

    def __getattr__(self, name):
        if name.startswith("_"):
            raise AttributeError(name)

        def method(*args, **kwargs):
            self.calls.append(Call(name, args=args, kwargs=dict(kwargs)))
            queue = self._errors.get(name)
            if queue:
                raise queue.popleft()
            queue = self._results.get(name)
            if queue:
                return queue.popleft()
            return None
        return method

    @contextmanager
    def transaction(self):
        self.events.append("transaction.begin")
        try:
            yield self
        except Exception:
            self.events.append("transaction.rollback")
            raise
        else:
            self.events.append("transaction.commit")

    def trace_text(self, limit=5):
        rows = self.calls[-limit:]
        if not rows:
            return "no repository calls"
        return "\n".join("  #%d %s" % (i + 1, c) for i, c in enumerate(rows))


def _describe(calls):
    return "[" + ", ".join(str(c) for c in calls) + "]"


def run_service_case(make_service, case):
    problems = []
    repo = RecordingRepository(case.results, case.errors)
    service = make_service(repo)
    endpoint = case.entrypoint or getattr(service, "entrypoint", "process_daily_batch")
    function = getattr(service, endpoint)

    raised = None
    result = None
    try:
        result = function(**case.kwargs)
    except Exception as exc:  # noqa: BLE001 - the contract is about any failure
        raised = exc

    if case.expect_raises is not None:
        if raised is None:
            problems.append("%s: expected %s, returned %r" %
                            (case.name, case.expect_raises.__name__, result))
        elif not isinstance(raised, case.expect_raises):
            problems.append("%s: expected %s, got %s: %s" %
                            (case.name, case.expect_raises.__name__,
                             type(raised).__name__, raised))
        elif case.expect_message and case.expect_message not in str(raised):
            problems.append("%s: message %r does not contain %r" %
                            (case.name, str(raised), case.expect_message))
    elif raised is not None:
        problems.append("%s: raised %s: %s" % (case.name, type(raised).__name__, raised))

    if case.expect_calls:
        want = list(case.expect_calls)
        got = list(repo.calls)
        if len(want) != len(got):
            problems.append("%s: %d call(s), want %d\n  got:  %s\n  want: %s" %
                            (case.name, len(got), len(want), _describe(got), _describe(want)))
        else:
            for index, (expected, actual) in enumerate(zip(want, got)):
                if not expected.matches(actual):
                    problems.append("%s: call %d is %s, want %s" %
                                    (case.name, index + 1, actual, expected))

    for name in case.forbid_calls:
        if any(c.method == name for c in repo.calls):
            problems.append("%s: forbidden call %s happened\n  trace: %s" %
                            (case.name, name, repo.trace_text()))

    if case.expect_transactions is not None:
        got = repo.events.count("transaction.begin")
        if got != case.expect_transactions:
            problems.append("%s: %d transaction(s), want %d (events=%r)" %
                            (case.name, got, case.expect_transactions, repo.events))

    if raised is None and case.expect_status is not None:
        status = getattr(result, "status", None)
        if status != case.expect_status:
            problems.append("%s: status %r, want %r" % (case.name, status, case.expect_status))
    if raised is None:
        for field_name, expected in (("processed", case.expect_processed),
                                     ("failed", case.expect_failed),
                                     ("skipped", case.expect_skipped)):
            if expected is not None and getattr(result, field_name, None) != expected:
                problems.append("%s: %s %r, want %r" %
                                (case.name, field_name, getattr(result, field_name, None), expected))
        if case.expect_result:
            actual = result.as_dict() if hasattr(result, "as_dict") else dict(result or {})
            for key, expected in case.expect_result.items():
                if actual.get(key) != expected:
                    problems.append("%s: result[%r] %r, want %r" %
                                    (case.name, key, actual.get(key), expected))

    if problems:
        problems.append("  calls:\n" + repo.trace_text())
    return problems


__all__ = [
    "Call", "RecordingRepository", "RepoCase", "ServiceCase", "call",
    "run_repo_case", "run_service_case",
]
