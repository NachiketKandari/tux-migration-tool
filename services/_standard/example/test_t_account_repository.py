"""Table-driven repository contracts for the reference batch.

Every row answers one question: given these binds and this fake DB answer,
what does the method return or raise? SELECT rows are the table; DML uses the
rowcount/error matrix. No database is involved.
"""

from services._standard import testing as T
from services._standard.errors import NoRowsError, RepositoryError

from . import t_account_repository as R

FETCH_FOUND = T.RepoCase(
    "fetch: one row",
    method="fetch_account",
    kind="select_one",
    const="FETCH_ACCOUNT_QUERY",
    binds={"sql_account_key": "A1"},
    kwargs={"account_key": "A1"},
    rows=(("A1", "ACTIVE", 10.0),),
    mode="read",
    returns_kind="row",
)

FETCH_MISSING = T.RepoCase(
    "fetch: no row is None",
    method="fetch_account",
    kind="select_one",
    const="FETCH_ACCOUNT_QUERY",
    binds={"sql_account_key": "MISSING"},
    kwargs={"account_key": "MISSING"},
    rows=(),
    mode="read",
    returns=None,
)

FETCH_REQUIRED_MISSING = T.RepoCase(
    "required fetch: no row raises NoRowsError",
    method="get_account",
    kind="select_one",
    const="FETCH_ACCOUNT_QUERY",
    binds={"sql_account_key": "MISSING"},
    kwargs={"account_key": "MISSING"},
    rows=(),
    mode="read",
    expect_error=NoRowsError,
    expect_message="FETCH_ACCOUNT_QUERY",
)

UPDATE_ONE = T.RepoCase(
    "update: one row affected",
    method="update_status",
    kind="update",
    const="UPDATE_ACCOUNT_STATUS_QUERY",
    binds={"sql_acc_id": "A1", "sql_status": "DONE"},
    kwargs={"acc_id": "A1", "status": "DONE"},
    rowcount=1,
)

UPDATE_ZERO = T.RepoCase(
    "update: zero rows is a value, not an error",
    method="update_status",
    kind="update",
    const="UPDATE_ACCOUNT_STATUS_QUERY",
    binds={"sql_acc_id": "A1", "sql_status": "DONE"},
    kwargs={"acc_id": "A1", "status": "DONE"},
    rowcount=0,
)

UPDATE_FAILS = T.RepoCase(
    "update: driver error becomes RepositoryError",
    method="update_status",
    kind="update",
    const="UPDATE_ACCOUNT_STATUS_QUERY",
    binds={"sql_acc_id": "A1", "sql_status": "DONE"},
    kwargs={"acc_id": "A1", "status": "DONE"},
    error=T.DatabaseError("constraint violated"),
    expect_error=RepositoryError,
    expect_message="constraint violated",
)

INSERT_ONE = T.RepoCase(
    "insert: RETURNING rowid is returned",
    method="insert_ledger",
    kind="insert",
    const="INSERT_LEDGER_QUERY",
    binds={"sql_acc_id": "A1", "sql_amount": 12.5},
    kwargs={"acc_id": "A1", "amount": 12.5},
    out_bind="v_row_id",
    rowid="ROW-1",
    returns="ROW-1",
)

INSERT_FAILS = T.RepoCase(
    "insert: driver error names the operation",
    method="insert_ledger",
    kind="insert",
    const="INSERT_LEDGER_QUERY",
    binds={"sql_acc_id": "A1", "sql_amount": 12.5},
    kwargs={"acc_id": "A1", "amount": 12.5},
    out_bind="v_row_id",
    error=T.DatabaseError("duplicate key"),
    expect_error=RepositoryError,
    expect_message="INSERT_LEDGER_QUERY",
)

DELETE_TWO = T.RepoCase(
    "delete: affected count is returned",
    method="delete_ledger",
    kind="delete",
    const="DELETE_LEDGER_QUERY",
    binds={"sql_acc_id": "A1"},
    kwargs={"acc_id": "A1"},
    rowcount=2,
)

DELETE_ZERO = T.RepoCase(
    "delete: zero rows is a value",
    method="delete_ledger",
    kind="delete",
    const="DELETE_LEDGER_QUERY",
    binds={"sql_acc_id": "A1"},
    kwargs={"acc_id": "A1"},
    rowcount=0,
)


class TestTAccountRepository(T.RepositoryContractTest):
    module = R
    repository = R.TAccountRepository
    CASES = (
        FETCH_FOUND,
        FETCH_MISSING,
        FETCH_REQUIRED_MISSING,
        UPDATE_ONE,
        UPDATE_ZERO,
        UPDATE_FAILS,
        INSERT_ONE,
        INSERT_FAILS,
        DELETE_TWO,
        DELETE_ZERO,
    )
