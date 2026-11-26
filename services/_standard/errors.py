"""The shared error contract for converted batches.

Every layer raises one of a handful of types, so a caller can branch on the
contract instead of on a string:

- ``NoRowsError``       a *required* single-row read found nothing
- ``RepositoryError``   the database rejected a statement
- ``RowError``          one input row is invalid / a business rule failed
- ``BatchError``        the batch cannot continue
- ``ConfigError``       wiring is wrong (missing dependency, bad date)

The message always carries the *operation* (the SQL constant name, never the
table), so a log line is enough to find the statement. Bind **values** are
not included: they can be personal data.
"""

from __future__ import annotations


class BatchError(Exception):
    """Base class for every failure a converted batch raises."""


class ConfigError(BatchError):
    """The batch was started without a dependency or with a bad argument."""


class RepositoryError(BatchError):
    """A database operation failed.

    ``operation`` is the SQL constant name (for example
    ``UPDATE_ACCOUNT_STATUS_QUERY``) or the repository method name. It is the
    stable identifier a test asserts and a log line shows.
    """

    def __init__(self, operation, message, *, bind_names=(), cause=None):
        self.operation = operation
        self.bind_names = tuple(bind_names)
        self.cause = cause
        detail = "%s failed" % operation
        if message:
            detail += ": " + str(message)
        if bind_names:
            detail += " (binds: %s)" % ", ".join(self.bind_names)
        super().__init__(detail)
        if cause is not None:
            self.__cause__ = cause


class ExternalError(BatchError):
    """An external batch/service/script call failed.

    ``kind`` is ``batch``, ``service`` or ``script``; ``target`` is the
    logical name (never a shell string). ``result`` is the ``CallResult`` that
    was produced, so a handler can inspect ``exit_code``/``status`` without
    re-parsing a message.
    """

    def __init__(self, kind, target, message, *, result=None, cause=None):
        self.kind = kind
        self.target = target
        self.result = result
        self.cause = cause
        detail = "%s:%s failed" % (kind, target)
        if message:
            detail += ": " + str(message)
        super().__init__(detail)
        if cause is not None:
            self.__cause__ = cause


class ExternalTimeoutError(ExternalError):
    """An external sync call exceeded its deadline."""


class ExternalChainError(BatchError):
    """A batch chain exceeded its depth or repeated a target."""


class ExternalNotConfigured(ConfigError):
    """No target/transport is configured for an external call."""


class NoRowsError(RepositoryError):
    """A required single-row read returned no row."""

    def __init__(self, operation, *, bind_names=()):
        super().__init__(operation, "no row found", bind_names=bind_names)


class RowError(BatchError):
    """One record failed a business rule; the batch may record and continue."""

    def __init__(self, message, *, key=None):
        self.key = key
        detail = str(message)
        if key is not None:
            detail += " (key=%s)" % (key,)
        super().__init__(detail)
