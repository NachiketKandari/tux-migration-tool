"""Logging setup for converted batches.

The rules are deliberately small:

1. One logger per module: ``logging.getLogger(f"app.{__name__}")``.
2. Use lazy ``%s`` formatting, never an f-string at the call site.
3. Log *named* fields: ``logger.info("row.failed key=%s reason=%s", key, why)``.
4. Every run carries a ``run_id`` so interleaved batch output is attributable.
5. ``logger.debug`` is for SQL/step detail; ``logger.info`` is for progress;
   ``logger.exception`` is used exactly once at the outer boundary.

``configure()`` installs a formatter that already includes the module, line
and run id, so a message never needs to repeat them. ``run_context()`` sets
and clears the per-run id without a global.
"""

from __future__ import annotations

import contextlib
import contextvars
import logging
import sys
import time

_RUN_ID = contextvars.ContextVar("batch_run_id", default="-")

_FORMAT = (
    "%(asctime)s %(levelname)-7s [%(run_id)s] %(name)s:%(lineno)d %(message)s"
)


class _RunIdFilter(logging.Filter):
    def filter(self, record):
        record.run_id = _RUN_ID.get()
        return True


def configure(level="INFO", *, stream=None, logfile=None):
    """Install the batch log format once. Safe to call repeatedly."""
    root = logging.getLogger()
    root.setLevel(getattr(logging, str(level).upper(), logging.INFO))
    for handler in list(root.handlers):
        root.removeHandler(handler)
    formatter = logging.Formatter(_FORMAT)
    handlers = [logging.StreamHandler(stream or sys.stderr)]
    if logfile:
        handlers.append(logging.FileHandler(logfile, encoding="utf-8"))
    for handler in handlers:
        handler.setFormatter(formatter)
        handler.addFilter(_RunIdFilter())
        root.addHandler(handler)
    return root


def get_logger(name):
    return logging.getLogger(name)


def new_run_id(service_name, process_date=None):
    stamp = process_date or time.strftime("%Y%m%d")
    return "%s-%s-%d" % (service_name, stamp, int(time.time() * 1000) % 100000)


@contextlib.contextmanager
def run_context(run_id):
    """Attach a run id to every log record emitted inside the block."""
    token = _RUN_ID.set(run_id or "-")
    try:
        yield run_id
    finally:
        _RUN_ID.reset(token)
