"""Reference repository: anonymized names, one method per statement.

Nothing here is specific to a real schema. ``T_ACCOUNT`` and ``T_LEDGER`` are
generic stand-ins, which is the point: the *shape* is the standard, the table
names come from the generated SQL and never leak into the service or tests.
"""

from __future__ import annotations

from typing import NamedTuple, Optional

from services._standard.repository import BaseRepository

FETCH_ACCOUNT_QUERY = """
SELECT ACC_ID, ACC_STATUS, NVL(ACC_BALANCE, 0)
FROM   T_ACCOUNT
WHERE  ACC_ACCOUNT_KEY = :sql_account_key
"""

UPDATE_ACCOUNT_STATUS_QUERY = """
UPDATE T_ACCOUNT
SET    ACC_STATUS = :sql_status,
       ACC_UPD_DT = SYSDATE
WHERE  ACC_ID = :sql_acc_id
"""

INSERT_LEDGER_QUERY = """
INSERT INTO T_LEDGER (LED_ACC_ID, LED_AMOUNT, LED_INS_DT)
VALUES (:sql_acc_id, :sql_amount, SYSDATE)
RETURNING ROWID INTO :v_row_id
"""

DELETE_LEDGER_QUERY = """
DELETE FROM T_LEDGER
WHERE  LED_ACC_ID = :sql_acc_id
"""


class AccountRow(NamedTuple):
    acc_id: str
    status: str
    balance: float

    @classmethod
    def from_row(cls, row):
        return cls(acc_id=row[0], status=row[1], balance=float(row[2]))


class TAccountRepository(BaseRepository):
    """The only object that knows the SQL above."""

    def fetch_account(self, account_key) -> Optional[AccountRow]:
        row = self.fetch_one(
            "FETCH_ACCOUNT_QUERY", FETCH_ACCOUNT_QUERY,
            {"sql_account_key": account_key})
        return AccountRow.from_row(row) if row is not None else None

    def get_account(self, account_key) -> AccountRow:
        """Same statement, but a missing account is a failure."""
        row = self.fetch_one(
            "FETCH_ACCOUNT_QUERY", FETCH_ACCOUNT_QUERY,
            {"sql_account_key": account_key}, required=True)
        return AccountRow.from_row(row)

    def update_status(self, acc_id, status) -> int:
        return self.execute(
            "UPDATE_ACCOUNT_STATUS_QUERY", UPDATE_ACCOUNT_STATUS_QUERY,
            {"sql_acc_id": acc_id, "sql_status": status})

    def insert_ledger(self, acc_id, amount) -> str:
        return self.insert_returning(
            "INSERT_LEDGER_QUERY", INSERT_LEDGER_QUERY,
            {"sql_acc_id": acc_id, "sql_amount": amount},
            out_name="v_row_id")

    def delete_ledger(self, acc_id) -> int:
        return self.execute(
            "DELETE_LEDGER_QUERY", DELETE_LEDGER_QUERY,
            {"sql_acc_id": acc_id})
