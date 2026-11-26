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

from .t_account_repository import TAccountRepository


class TAccountService(BaseService):
    service_name = "bat_t_account"

    def __init__(self, repo=None, externals=None):
        super().__init__(repo or TAccountRepository(DatabaseRouter()),
                         externals or Externals())

    def process_daily_batch(self, workers=1, process_date=None, account_key=None):
        self.log_step("account.read", account_key=account_key)
        account = self.repo.fetch_account(account_key=account_key)

        if account is None:
            self.log_skip("account.missing", account_key=account_key)
            return self._result("SKIPPED", skipped=1)

        if account.status != "ACTIVE":
            self.log_skip("account.inactive", account_key=account_key,
                          status=account.status)
            return self._result("SKIPPED", skipped=1)

        with self.repo.transaction():
            updated = self.repo.update_status(acc_id=account.acc_id, status="DONE")
            if updated == 0:
                raise RowError("status update matched no row", key=account.acc_id)
            rowid = self.repo.insert_ledger(acc_id=account.acc_id,
                                            amount=account.balance)

        self.log_step("account.done", account_key=account_key, rowid=rowid)
        # The post-commit hand-off must not fail the batch: the row is already
        # committed. This is the legacy `nohup ... &` shape.
        self.externals.call_batch("bat_t_account_followup", inputs=NO_INPUTS,
                                  mode="detached", required=False)
        return self._result("SUCCESS", processed=1, rowid=rowid)
