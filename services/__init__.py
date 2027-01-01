"""The converted batch services."""
import os as _os
import sys as _sys

_services_dir = _os.path.dirname(_os.path.abspath(__file__))
if _services_dir not in _sys.path:
    # Append, not prepend: `services/sample_pkg` must not shadow the test
    # package `tests/sample_pkg` when unittest discovery imports it.
    _sys.path.append(_services_dir)
