"""One service shape for every converted batch.

The service reads like the source: gates, loops, repository calls and
transaction blocks in the same order. It owns no SQL and no connection.

Two entry points, on purpose:

- ``process_daily_batch(...)`` is the body a test drives. It propagates
  failures so the test can assert the exact branch and call sequence.
- ``run(...)`` is the process boundary the CLI calls. It sets the run id,
  logs start/end with counts, converts an unhandled failure into a
  ``BatchResult(status="FAILED")`` and never leaks a stack trace to the
  operator (it logs one).

A service method should stay small enough to read in one screen. When a block
grows, extract a private ``_step_*`` method that still calls the repository in
source order; do not move SQL into the service.
"""

from __future__ import annotations

import logging
import time
from dataclasses import dataclass, field
from typing import Any, Dict, Optional

from .errors import BatchError
from .logging_setup import new_run_id, run_context

logger = logging.getLogger(__name__)


@dataclass
class BatchResult:
    """The machine-readable outcome of one batch run."""

    status: str = "SUCCESS"  # SUCCESS | PARTIAL | SKIPPED | FAILED
    processed: int = 0
    failed: int = 0
    skipped: int = 0
    run_id: str = "-"
    duration_ms: float = 0.0
    error: Optional[str] = None
    extra: Dict[str, Any] = field(default_factory=dict)

    @property
    def ok(self):
        return self.status in ("SUCCESS", "PARTIAL", "SKIPPED")

    def as_dict(self):
        data = {
            "status": self.status,
            "processed": self.processed,
            "failed": self.failed,
            "skipped": self.skipped,
            "run_id": self.run_id,
            "duration_ms": round(self.duration_ms, 1),
        }
        if self.error:
            data["error"] = self.error
        data.update(self.extra)
        return data


def _fields(**fields):
    return " ".join("%s=%s" % (key, value) for key, value in fields.items() if value is not None)


class BaseService:
    """Shared run lifecycle and logging. Subclasses add ``process_daily_batch``."""

    service_name = "batch"
    entrypoint = "process_daily_batch"

    def __init__(self, repo, externals=None, *, log=None):
        self.repo = repo
        self.externals = externals
        self.log = log or logging.getLogger("app.services.%s" % self.service_name)
        self.run_id = "-"

    # -- logging ----------------------------------------------------------

    def log_step(self, step, **fields):
        tail = _fields(**fields)
        self.log.info("%s.%s%s", self.service_name, step, (" " + tail) if tail else "")

    def log_skip(self, step, **fields):
        tail = _fields(**fields)
        self.log.info("%s.%s skipped%s", self.service_name, step, (" " + tail) if tail else "")

    # -- lifecycle --------------------------------------------------------

    def _result(self, status="SUCCESS", processed=0, failed=0, skipped=0, **extra):
        return BatchResult(status=status, processed=processed, failed=failed,
                           skipped=skipped, run_id=self.run_id, extra=extra)

    def run(self, workers=1, process_date=None, **kwargs):
        """CLI/process boundary: always returns a ``BatchResult``."""
        started = time.perf_counter()
        self.run_id = new_run_id(self.service_name, process_date)
        with run_context(self.run_id):
            self.log_step("start", date=process_date, workers=workers, run_id=self.run_id)
            try:
                result = self.process_daily_batch(
                    workers=workers, process_date=process_date, **kwargs)
            except Exception as exc:
                self.log.exception("%s.failed run_id=%s", self.service_name, self.run_id)
                result = self._result("FAILED", error="%s: %s" % (type(exc).__name__, exc))
            if not isinstance(result, BatchResult):
                raise TypeError(
                    "%s.process_daily_batch must return BatchResult, got %s"
                    % (self.service_name, type(result).__name__))
            result.run_id = self.run_id
            result.duration_ms = (time.perf_counter() - started) * 1000
            self.log_step("end", status=result.status, processed=result.processed,
                          failed=result.failed, skipped=result.skipped,
                          duration_ms=round(result.duration_ms, 1))
            return result

    def process_daily_batch(self, workers=1, process_date=None, **kwargs):
        raise NotImplementedError("%s.process_daily_batch" % type(self).__name__)

    # -- small guard helpers ---------------------------------------------

    @staticmethod
    def require(condition, message, **fields):
        """Raise ``BatchError`` with named context when a gate fails."""
        if not condition:
            tail = _fields(**fields)
            raise BatchError(str(message) + ((" " + tail) if tail else ""))


__all__ = ["BaseService", "BatchResult"]
