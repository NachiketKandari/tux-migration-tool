"""Flow tests for the reference service.

Each row is a branch: the repository answers it is fed, the calls it must make
(in order), the calls it must not make, and the result or exception. This is
the "is the DB layer called in this flow?" assertion, made explicit.
"""

from services._standard import testing as T
from services._standard.errors import RepositoryError, RowError

from .t_account_repository import AccountRow
from .t_account_service import TAccountService

ACTIVE = AccountRow("A1", "ACTIVE", 10.0)
INACTIVE = AccountRow("A1", "CLOSED", 5.0)

ACTIVE_FLOW = T.ServiceCase(
    "active account: update + insert share one transaction",
    kwargs={"account_key": "A1"},
    results={
        "fetch_account": [ACTIVE],
        "update_status": [1],
        "insert_ledger": ["ROW-1"],
    },
    expect_calls=(
        T.Call("fetch_account", kwargs={"account_key": "A1"}),
        T.Call("update_status", kwargs={"acc_id": "A1", "status": "DONE"}),
        T.Call("insert_ledger", kwargs={"acc_id": "A1", "amount": 10.0}),
    ),
    forbid_calls=("delete_ledger",),
    expect_transactions=1,
    expect_status="SUCCESS",
    expect_processed=1,
    expect_result={"rowid": "ROW-1"},
)

MISSING_FLOW = T.ServiceCase(
    "missing account: skip before any write",
    kwargs={"account_key": "MISSING"},
    results={"fetch_account": [None]},
    expect_calls=(T.Call("fetch_account", kwargs={"account_key": "MISSING"}),),
    forbid_calls=("update_status", "insert_ledger", "delete_ledger"),
    expect_transactions=0,
    expect_status="SKIPPED",
    expect_skipped=1,
)

INACTIVE_FLOW = T.ServiceCase(
    "inactive account: skip before any write",
    kwargs={"account_key": "A1"},
    results={"fetch_account": [INACTIVE]},
    expect_calls=(T.Call("fetch_account", kwargs={"account_key": "A1"}),),
    forbid_calls=("update_status", "insert_ledger", "delete_ledger"),
    expect_transactions=0,
    expect_status="SKIPPED",
    expect_skipped=1,
)

ZERO_UPDATE_FLOW = T.ServiceCase(
    "update affects zero rows: roll back and raise",
    kwargs={"account_key": "A1"},
    results={"fetch_account": [ACTIVE], "update_status": [0]},
    expect_calls=(
        T.Call("fetch_account", kwargs={"account_key": "A1"}),
        T.Call("update_status", kwargs={"acc_id": "A1", "status": "DONE"}),
    ),
    forbid_calls=("insert_ledger",),
    expect_transactions=1,
    expect_raises=RowError,
    expect_message="status update matched no row",
)

FETCH_FAILURE_FLOW = T.ServiceCase(
    "repository failure propagates from the read",
    kwargs={"account_key": "A1"},
    errors={"fetch_account": RepositoryError("FETCH_ACCOUNT_QUERY", "boom")},
    expect_calls=(T.Call("fetch_account", kwargs={"account_key": "A1"}),),
    forbid_calls=("update_status", "insert_ledger"),
    expect_transactions=0,
    expect_raises=RepositoryError,
    expect_message="FETCH_ACCOUNT_QUERY",
)

RUN_BOUNDARY_FAILURE = T.ServiceCase(
    "run(): the process boundary returns FAILED instead of raising",
    entrypoint="run",
    kwargs={"account_key": "A1"},
    errors={"fetch_account": RepositoryError("FETCH_ACCOUNT_QUERY", "boom")},
    expect_status="FAILED",
    expect_processed=0,
)


class TestTAccountService(T.ServiceContractTest):
    service = TAccountService
    CASES = (
        ACTIVE_FLOW,
        MISSING_FLOW,
        INACTIVE_FLOW,
        ZERO_UPDATE_FLOW,
        FETCH_FAILURE_FLOW,
        RUN_BOUNDARY_FAILURE,
    )

    def setUp(self):
        # The run-boundary case logs one exception on purpose; keep the test
        # output readable. Assertions do not depend on log output.
        import logging
        logging.disable(logging.ERROR)

    def tearDown(self):
        import logging
        logging.disable(logging.NOTSET)
