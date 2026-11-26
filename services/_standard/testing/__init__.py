"""Testing support for converted batches (stdlib ``unittest`` only).

Importing this package installs the fake ``oracledb`` / ``core.db_router``
modules, so do it before importing a repository module. Repository modules
themselves are unchanged production code.
"""

from .fakes import (  # noqa: F401
    Answer,
    DatabaseError,
    DbMode,
    Executed,
    ExternalAnswer,
    FakeRouter,
    FakeTransport,
    NO_INPUTS,
    Request,
    Response,
    fake_externals,
    install_driver,
    normalise,
)
from .cases import (  # noqa: F401
    Call,
    RecordingRepository,
    RepoCase,
    ServiceCase,
    call,
    run_repo_case,
    run_service_case,
)

install_driver()


def __getattr__(name):
    """Expose the unittest base classes lazily.

    Importing them eagerly would put two ``unittest.TestCase`` subclasses in
    this package namespace; unittest discovery collects those and reports them
    as empty suites. Lazy export keeps ``from ...testing import X`` working
    without polluting discovery.
    """
    if name in ("RepositoryContractTest", "ServiceContractTest"):
        from . import _base

        return getattr(_base, name)
    raise AttributeError(name)


__all__ = [
    "Answer", "Call", "DatabaseError", "DbMode", "Executed", "ExternalAnswer",
    "FakeRouter", "FakeTransport", "NO_INPUTS", "RecordingRepository",
    "RepoCase", "RepositoryContractTest", "Request", "Response", "ServiceCase",
    "ServiceContractTest", "call", "fake_externals", "install_driver",
    "normalise", "run_repo_case", "run_service_case",
]
