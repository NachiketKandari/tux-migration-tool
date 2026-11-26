"""A stdlib-only recording fake of the DB router and driver.

No database, no oracledb install, no monkeypatching per test class. Import
``services._standard.testing`` once; it installs stub modules for ``oracledb``
and ``core.db_router`` before any repository module is imported. Then:

    router = FakeRouter()
    router.on("FETCH_ACCOUNT_QUERY", rows=[("A1", "ACTIVE", 10)])
    repo = TAccountRepository(router)
    row = repo.fetch_account("A1")

    router.sqls()             # ["SELECT ..."]
    router.commits            # [1]   (one clean write block)
    router.rollbacks          # []

Matching is by a *fragment* of the normalised SQL (usually the constant name
is not in the SQL, so pass a distinctive fragment such as ``"FROM T_ACCOUNT"``
or the full statement). Every answer can be a single ``Answer`` or a list of
answers consumed in order, which is how a test expresses "first call has a
row, second call is empty".
"""

from __future__ import annotations

import re
from collections import defaultdict, deque
from contextlib import contextmanager
from dataclasses import dataclass, field
from typing import Any, Optional

from services._test_support import harness

from services._standard.externals import Externals, NO_INPUTS, Request, Response

DatabaseError = harness.DatabaseError
DbMode = harness.DbMode


def install_driver():
    """Install the oracledb/router stubs. Idempotent."""
    return harness.install()


def normalise(sql):
    return re.sub(r"\s+", " ", sql or "").strip()


@dataclass
class Answer:
    rows: tuple = ()
    rowcount: int = 1
    rowid: str = "FAKE-ROWID"
    out_value: Any = None
    error: Optional[BaseException] = None


class FakeBindVar:
    def __init__(self, value=None):
        self._value = value

    def getvalue(self):
        return self._value

    def setvalue(self, value):
        self._value = value


@dataclass(frozen=True)
class Executed:
    txn: int
    sql: str
    binds: Any
    mode: str

    def bind(self, name):
        if isinstance(self.binds, dict):
            return self.binds.get(name)
        return None


class FakeCursor:
    def __init__(self, conn):
        self.conn = conn
        self.router = conn.router
        self._rows = []
        self.rowcount = 0

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def var(self, typecode=None, size=None):
        return FakeBindVar()

    def execute(self, sql, binds=None):
        statement = normalise(sql)
        self.router.log.append(Executed(self.conn.txn, statement, binds, self.conn.mode))
        answer = self.router._answer_for(statement)
        if answer.error is not None:
            raise answer.error
        if statement.upper().startswith("SELECT"):
            self._rows = list(answer.rows)
            self.rowcount = len(self._rows)
        else:
            self.rowcount = int(answer.rowcount)
        if "RETURNING" in statement.upper():
            value = answer.out_value if answer.out_value is not None else answer.rowid
            for bind in _values(binds):
                if isinstance(bind, FakeBindVar):
                    bind.setvalue(value)
        return self

    def executemany(self, sql, seq_of_binds):
        statement = normalise(sql)
        self.router.log.append(Executed(self.conn.txn, statement, list(seq_of_binds), self.conn.mode))
        answer = self.router._answer_for(statement)
        if answer.error is not None:
            raise answer.error
        self.rowcount = len(seq_of_binds)
        return self

    def fetchone(self):
        return self._rows.pop(0) if self._rows else None

    def fetchall(self):
        rows, self._rows = self._rows, []
        return rows

    def fetchmany(self, size=1):
        rows, self._rows = self._rows[:size], self._rows[size:]
        return rows

    def __iter__(self):
        while self._rows:
            yield self._rows.pop(0)

    def close(self):
        self._rows = []


class FakeConnection:
    def __init__(self, router, txn, mode):
        self.router = router
        self.txn = txn
        self.mode = mode

    def cursor(self):
        return FakeCursor(self)

    def commit(self):
        self.router.commits.append(self.txn)

    def rollback(self):
        self.router.rollbacks.append(self.txn)

    def close(self):
        pass


class FakeRouter:
    """A router that records statements and serves configured answers."""

    def __init__(self, *, default_rowcount=1, default_rowid="FAKE-ROWID"):
        self.default_rowcount = default_rowcount
        self.default_rowid = default_rowid
        self.log = []
        self.commits = []
        self.rollbacks = []
        self.txn_ends = []
        self.modes = {}
        self._answers = defaultdict(deque)
        self._fallback = []
        self._n = 0

    # -- configuration ----------------------------------------------------

    def on(self, fragment, *, rows=(), rowcount=1, rowid=None, out_value=None,
           error=None, times=1):
        """Queue ``times`` identical answers for statements containing fragment."""
        answer = Answer(tuple(rows), rowcount, rowid or self.default_rowid,
                        out_value, error)
        for _ in range(times):
            self._answers[normalise(fragment).upper()].append(answer)
        return self

    def fail(self, fragment, error=None, *, times=1):
        return self.on(fragment, error=error or DatabaseError("injected failure: " + fragment),
                       times=times)

    def fallback(self, **kwargs):
        self._fallback.append(Answer(**kwargs))
        return self

    # -- router contract --------------------------------------------------

    @contextmanager
    def get_connection(self, mode=None):
        self._n += 1
        txn = self._n
        name = getattr(mode, "name", str(mode))
        self.modes[txn] = name
        conn = FakeConnection(self, txn, name)
        try:
            yield conn
        except Exception:
            if name == "WRITE":
                conn.rollback()
            self.txn_ends.append((txn, True))
            raise
        else:
            if name == "WRITE":
                conn.commit()
            self.txn_ends.append((txn, False))

    # -- read-out ---------------------------------------------------------

    def sqls(self):
        return [e.sql for e in self.log]

    def statements(self):
        return list(self.log)

    def binds(self, fragment):
        fragment = normalise(fragment).upper()
        for entry in self.log:
            if fragment in entry.sql.upper():
                return entry.binds
        raise AssertionError("no statement contains %r; executed: %r" % (fragment, self.sqls()))

    def _answer_for(self, statement):
        key = statement.upper()
        for fragment, queue in self._answers.items():
            if fragment in key and queue:
                return queue.popleft()
        if self._fallback:
            return self._fallback[0]
        if key.startswith("SELECT"):
            return Answer(rows=(), rowcount=0)
        return Answer(rowcount=self.default_rowcount, rowid=self.default_rowid)


def _values(binds):
    if binds is None:
        return []
    if isinstance(binds, dict):
        return list(binds.values())
    return list(binds)


@dataclass
class ExternalAnswer:
    ok: bool = True
    exit_code: Optional[int] = 0
    payload: Any = None
    error: Optional[str] = None
    pid: Optional[int] = None
    log_path: Optional[str] = None


class FakeTransport:
    """Records every external Request; answers by ``(kind, target)``.

    This is the fake for ``services._standard.externals.Externals``: the real
    validation, chain guard, status mapping and logging still run. Only the
    process/network boundary is replaced.
    """

    def __init__(self):
        self.requests = []
        self._answers = defaultdict(deque)

    def on(self, kind, target, *, status="SUCCESS", payload=None,
           exit_code=0, error=None, pid=None, log_path=None, times=1):
        ok = status not in ("FAILED", "TIMEOUT")
        answer = ExternalAnswer(ok=ok, exit_code=exit_code, payload=payload,
                                error=error, pid=pid, log_path=log_path)
        for _ in range(times):
            self._answers[(kind, target)].append(answer)
        return self

    def send(self, request):
        self.requests.append(request)
        queue = self._answers.get((request.kind, request.target))
        if queue:
            answer = queue.popleft()
            return Response(ok=answer.ok, exit_code=answer.exit_code,
                            payload=answer.payload, error=answer.error,
                            pid=answer.pid, log_path=answer.log_path)
        return Response(ok=True, exit_code=0)

    def requests_of(self, kind=None, target=None):
        return [r for r in self.requests
                if (kind is None or r.kind == kind)
                and (target is None or r.target == target)]

    def trace_text(self):
        if not self.requests:
            return "no external calls"
        return "\n".join("  %s:%s %s" % (r.kind, r.target, r.mode)
                         for r in self.requests)


def fake_externals():
    """``(Externals, FakeTransport)`` wired together. No process/network."""
    transport = FakeTransport()
    return Externals(transport=transport), transport


__all__ = [
    "Answer", "DatabaseError", "DbMode", "Executed", "ExternalAnswer",
    "FakeBindVar", "FakeConnection", "FakeCursor", "FakeRouter",
    "FakeTransport", "NO_INPUTS", "Request", "Response", "fake_externals",
    "install_driver", "normalise",
]
