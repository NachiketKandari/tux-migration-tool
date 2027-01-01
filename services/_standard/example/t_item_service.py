"""Reference service: source order, one transaction block, no SQL.

The branch structure is the whole test surface: a service test feeds repository
answers and asserts which calls happened, in which order, and whether a
transaction wrapped them.
"""

from __future__ import annotations

from core.db_router import DatabaseRouter

from services._standard.errors import RowError
from services._standard.externals import Externals, NO_INPUTS
from services._standard.service import BaseService

from .t_item_repository import TItemRepository


class TItemService(BaseService):
    service_name = "bat_t_item"

    def __init__(self, repo=None, externals=None):
        super().__init__(repo or TItemRepository(DatabaseRouter()),
                         externals or Externals())

    def process_daily_batch(self, workers=1, process_date=None, item_key=None):
        self.log_step("item.read", item_key=item_key)
        item = self.repo.fetch_item(item_key=item_key)

        if item is None:
            self.log_skip("item.missing", item_key=item_key)
            return self._result("SKIPPED", skipped=1)

        if item.status != "ACTIVE":
            self.log_skip("item.inactive", item_key=item_key,
                          status=item.status)
            return self._result("SKIPPED", skipped=1)

        with self.repo.transaction():
            updated = self.repo.update_status(item_id=item.item_id, status="DONE")
            if updated == 0:
                raise RowError("status update matched no row", key=item.item_id)
            rowid = self.repo.insert_detail(item_id=item.item_id,
                                            value=item.value)

        self.log_step("item.done", item_key=item_key, rowid=rowid)
        # The post-commit hand-off must not fail the batch: the row is already
        # committed. This is the legacy `nohup ... &` shape.
        self.externals.call_batch("bat_t_item_followup", inputs=NO_INPUTS,
                                  mode="detached", required=False)
        return self._result("SUCCESS", processed=1, rowid=rowid)
