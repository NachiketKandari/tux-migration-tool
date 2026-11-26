"""The standard repository/service/test kit for converted Pro*C batches.

Read ``README.md`` first. Nothing here imports a concrete batch; the example
package next door is the reference implementation and its tests prove the kit
runs with no database.
"""

from .errors import (  # noqa: F401
    BatchError,
    ConfigError,
    ExternalChainError,
    ExternalError,
    ExternalNotConfigured,
    ExternalTimeoutError,
    NoRowsError,
    RepositoryError,
    RowError,
)
from .externals import Externals, NO_INPUTS, Target  # noqa: F401
from .service import BaseService, BatchResult  # noqa: F401

__all__ = [
    "BaseService", "BatchError", "BatchResult", "ConfigError", "Externals",
    "ExternalChainError", "ExternalError", "ExternalNotConfigured",
    "ExternalTimeoutError", "NO_INPUTS", "NoRowsError", "RepositoryError",
    "RowError", "Target",
]
