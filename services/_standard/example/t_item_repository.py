"""Reference repository: anonymized names, one method per statement.

Nothing here is specific to a real schema. ``T_ITEM`` and ``T_ITEM_DETAIL`` are
generic stand-ins, which is the point: the *shape* is the standard, the table
names come from the generated SQL and never leak into the service or tests.
"""

from __future__ import annotations

from typing import NamedTuple, Optional

from services._standard.repository import BaseRepository

FETCH_ITEM_QUERY = """
SELECT ITEM_ID, ITEM_STATUS, NVL(ITEM_VALUE, 0)
FROM   T_ITEM
WHERE  ITEM_KEY = :sql_item_key
"""

UPDATE_ITEM_STATUS_QUERY = """
UPDATE T_ITEM
SET    ITEM_STATUS = :sql_status,
       ITEM_UPD_DT = SYSDATE
WHERE  ITEM_ID = :sql_item_id
"""

INSERT_ITEM_DETAIL_QUERY = """
INSERT INTO T_ITEM_DETAIL (DET_ITEM_ID, DET_VALUE, DET_INS_DT)
VALUES (:sql_item_id, :sql_value, SYSDATE)
RETURNING ROWID INTO :v_row_id
"""

DELETE_ITEM_DETAIL_QUERY = """
DELETE FROM T_ITEM_DETAIL
WHERE  DET_ITEM_ID = :sql_item_id
"""


class ItemRow(NamedTuple):
    item_id: str
    status: str
    value: float

    @classmethod
    def from_row(cls, row):
        return cls(item_id=row[0], status=row[1], value=float(row[2]))


class TItemRepository(BaseRepository):
    """The only object that knows the SQL above."""

    def fetch_item(self, item_key) -> Optional[ItemRow]:
        row = self.fetch_one(
            "FETCH_ITEM_QUERY", FETCH_ITEM_QUERY,
            {"sql_item_key": item_key})
        return ItemRow.from_row(row) if row is not None else None

    def get_item(self, item_key) -> ItemRow:
        """Same statement, but a missing item is a failure."""
        row = self.fetch_one(
            "FETCH_ITEM_QUERY", FETCH_ITEM_QUERY,
            {"sql_item_key": item_key}, required=True)
        return ItemRow.from_row(row)

    def update_status(self, item_id, status) -> int:
        return self.execute(
            "UPDATE_ITEM_STATUS_QUERY", UPDATE_ITEM_STATUS_QUERY,
            {"sql_item_id": item_id, "sql_status": status})

    def insert_detail(self, item_id, value) -> str:
        return self.insert_returning(
            "INSERT_ITEM_DETAIL_QUERY", INSERT_ITEM_DETAIL_QUERY,
            {"sql_item_id": item_id, "sql_value": value},
            out_name="v_row_id")

    def delete_detail(self, item_id) -> int:
        return self.execute(
            "DELETE_ITEM_DETAIL_QUERY", DELETE_ITEM_DETAIL_QUERY,
            {"sql_item_id": item_id})
