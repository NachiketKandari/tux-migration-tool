"""One repository shape for every converted batch.

A repository is the only place that knows SQL. A service calls it; it never
sees a connection, a cursor or a commit.

Contract
--------
- ``__init__(router)``: the router is the project's ``core.db_router`` object.
  The router owns commit/rollback for a ``get_connection()`` block.
- one public method per statement, named ``<verb>_<entity>``;
- named binds only, passed as a dict, prefixed ``sql_`` / ``c_``;
- single-row read -> ``Optional[tuple]`` (or ``NoRowsError`` via ``required``);
- multi-row read   -> ``list[tuple]``;
- INSERT/UPDATE/DELETE/MERGE -> affected ``rowcount`` (``int``);
- ``INSERT ... RETURNING`` -> the returned value;
- driver failures raise ``RepositoryError`` with the operation name;
- ``transaction()`` is the only transaction API; calls inside it share one
  connection and commit once. Calls outside it own one statement-level scope.

The repository also keeps a small execution trace. It is off the hot path
(only appended in memory) and is what a service prints when a batch fails, so
runtime debugging does not need a debugger::

    Traceback (most recent call last): ...
    last 3 statement(s):
      #2 UPDATE_ITEM_STATUS_QUERY write rowcount=0 OK
      #3 INSERT_ITEM_DETAIL_QUERY write rowcount=1 OK
"""

from __future__ import annotations

import logging
import time
from collections import deque
from contextlib import contextmanager
from dataclasses import dataclass
from typing import Any, Optional

import oracledb

from core.db_router import DbMode

from .errors import NoRowsError, RepositoryError

logger = logging.getLogger(__name__)


@dataclass(frozen=True)
class Execution:
    """One statement, as the repository saw it. Never contains values."""

    operation: str
    mode: str
    bind_names: tuple
    rowcount: Optional[int] = None
    outcome: str = "ok"
    error: Optional[str] = None
    elapsed_ms: float = 0.0

    def line(self):
        head = "%s %s binds=%s" % (self.operation, self.mode, list(self.bind_names))
        if self.rowcount is not None:
            head += " rowcount=%s" % self.rowcount
        if self.outcome != "ok":
            head += " %s: %s" % (self.outcome.upper(), self.error)
        return head


def _mode_name(mode):
    return getattr(mode, "name", str(mode))


def _bind_names(binds):
    if binds is None:
        return ()
    if isinstance(binds, dict):
        return tuple(binds.keys())
    return tuple(":%d" % (i + 1) for i in range(len(binds)))


class BaseRepository:
    """Shared transaction/execution plumbing. Subclasses add SQL methods."""

    trace_limit = 50

    def __init__(self, router, *, log=None, trace_limit=None):
        self._router = router
        self._log = log or logging.getLogger("app.%s" % type(self).__name__)
        self._tx_conn = None
        self._tx_depth = 0
        if trace_limit is not None:
            self.trace_limit = trace_limit
        self._trace = deque(maxlen=self.trace_limit)

    # -- introspection ----------------------------------------------------

    @property
    def trace(self):
        """The recent statements, oldest first. Safe to log."""
        return tuple(self._trace)

    def trace_text(self, limit=5):
        rows = list(self._trace)[-limit:]
        if not rows:
            return "no statements executed"
        return "\n".join("  #%d %s" % (i + 1, row.line()) for i, row in enumerate(rows))

    def _record(self, execution):
        self._trace.append(execution)

    # -- transaction / connection ----------------------------------------

    @contextmanager
    def transaction(self):
        """One legacy transaction block: one connection, one commit.

        Nested blocks join the outer one; a repository method called inside
        therefore cannot commit half the block. The router commits on a clean
        exit and rolls back when an exception leaves the block.
        """
        if self._tx_conn is not None:
            self._tx_depth += 1
            self._log.debug("transaction.join depth=%d", self._tx_depth)
            try:
                yield self._tx_conn
            finally:
                self._tx_depth -= 1
            return
        with self._router.get_connection(mode=DbMode.WRITE) as conn:
            self._tx_conn, self._tx_depth = conn, 1
            self._log.debug("transaction.begin")
            try:
                yield conn
            except Exception:
                self._log.debug("transaction.abort")
                raise
            finally:
                self._tx_conn, self._tx_depth = None, 0
                self._log.debug("transaction.end")

    @contextmanager
    def _connection(self, mode):
        if self._tx_conn is not None:
            # A read inside a write block sees that block's snapshot; a write
            # inside it is part of the same transaction. Reuse, never nest.
            yield self._tx_conn
            return
        with self._router.get_connection(mode=mode) as conn:
            yield conn

    @contextmanager
    def _cursor(self, mode):
        with self._connection(mode) as conn:
            with conn.cursor() as cur:
                yield cur

    # -- execution primitives --------------------------------------------

    def fetch_one(self, operation, sql, binds=None, *, required=False, mode=DbMode.READ):
        """Run a SELECT expected to return at most one row."""
        started = time.perf_counter()
        try:
            with self._cursor(mode) as cur:
                cur.execute(sql, binds or {})
                row = cur.fetchone()
        except Exception as exc:
            self._record(Execution(operation, _mode_name(mode), _bind_names(binds),
                                   outcome="error", error=type(exc).__name__,
                                   elapsed_ms=(time.perf_counter() - started) * 1000))
            self._log.debug("%s failed", operation, exc_info=True)
            raise RepositoryError(operation, exc, bind_names=_bind_names(binds),
                                  cause=exc) from exc
        self._record(Execution(operation, _mode_name(mode), _bind_names(binds),
                               rowcount=0 if row is None else 1,
                               elapsed_ms=(time.perf_counter() - started) * 1000))
        self._log.debug("%s row=%s", operation, "found" if row is not None else "none")
        if row is None and required:
            raise NoRowsError(operation, bind_names=_bind_names(binds))
        return row

    def fetch_all(self, operation, sql, binds=None, *, mode=DbMode.READ):
        """Run a SELECT and return every row (a plain list of tuples)."""
        started = time.perf_counter()
        try:
            with self._cursor(mode) as cur:
                cur.execute(sql, binds or {})
                rows = cur.fetchall()
        except Exception as exc:
            self._record(Execution(operation, _mode_name(mode), _bind_names(binds),
                                   outcome="error", error=type(exc).__name__,
                                   elapsed_ms=(time.perf_counter() - started) * 1000))
            self._log.debug("%s failed", operation, exc_info=True)
            raise RepositoryError(operation, exc, bind_names=_bind_names(binds),
                                  cause=exc) from exc
        self._record(Execution(operation, _mode_name(mode), _bind_names(binds),
                               rowcount=len(rows),
                               elapsed_ms=(time.perf_counter() - started) * 1000))
        self._log.debug("%s rows=%d", operation, len(rows))
        return rows

    def execute(self, operation, sql, binds=None, *, mode=DbMode.WRITE):
        """Run DML and return the affected row count."""
        started = time.perf_counter()
        try:
            with self._cursor(mode) as cur:
                cur.execute(sql, binds or {})
                count = cur.rowcount
        except Exception as exc:
            self._record(Execution(operation, _mode_name(mode), _bind_names(binds),
                                   outcome="error", error=type(exc).__name__,
                                   elapsed_ms=(time.perf_counter() - started) * 1000))
            self._log.debug("%s failed", operation, exc_info=True)
            raise RepositoryError(operation, exc, bind_names=_bind_names(binds),
                                  cause=exc) from exc
        count = int(count if count is not None else 0)
        self._record(Execution(operation, _mode_name(mode), _bind_names(binds),
                               rowcount=count,
                               elapsed_ms=(time.perf_counter() - started) * 1000))
        self._log.debug("%s rowcount=%d", operation, count)
        return count

    def insert_returning(self, operation, sql, binds, *, out_name="v_row_id",
                         mode=DbMode.WRITE):
        """Run ``INSERT ... RETURNING ... INTO :out_name`` and return the OUT value."""
        started = time.perf_counter()
        payload = dict(binds or {})
        try:
            with self._cursor(mode) as cur:
                out = cur.var(oracledb.STRING)
                payload[out_name] = out
                cur.execute(sql, payload)
                value = out.getvalue()
        except Exception as exc:
            self._record(Execution(operation, _mode_name(mode), _bind_names(payload),
                                   outcome="error", error=type(exc).__name__,
                                   elapsed_ms=(time.perf_counter() - started) * 1000))
            self._log.debug("%s failed", operation, exc_info=True)
            raise RepositoryError(operation, exc, bind_names=_bind_names(binds),
                                  cause=exc) from exc
        if isinstance(value, (list, tuple)):
            value = value[0] if value else None
        self._record(Execution(operation, _mode_name(mode), _bind_names(payload),
                               rowcount=1,
                               elapsed_ms=(time.perf_counter() - started) * 1000))
        self._log.debug("%s returned=%s", operation, "value" if value else "none")
        return value


__all__ = ["BaseRepository", "Execution", "RepositoryError", "NoRowsError"]
