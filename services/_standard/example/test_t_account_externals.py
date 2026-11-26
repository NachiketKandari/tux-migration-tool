"""External hand-off contracts for the reference service."""

import logging
import unittest

from services._standard import testing as T
from services._standard.externals import BATCH, DETACHED

from .t_account_repository import AccountRow
from .t_account_service import TAccountService


class TestTAccountExternals(unittest.TestCase):
    def setUp(self):
        logging.disable(logging.ERROR)

    def tearDown(self):
        logging.disable(logging.NOTSET)

    def test_success_hands_off_post_commit(self):
        externals, transport = T.fake_externals()
        repo = T.RecordingRepository(results={
            "fetch_account": [AccountRow("A1", "ACTIVE", 10.0)],
            "update_status": [1],
            "insert_ledger": ["ROW-1"],
        })
        service = TAccountService(repo=repo, externals=externals)
        result = service.process_daily_batch(account_key="A1")

        self.assertEqual("SUCCESS", result.status)
        requests = transport.requests_of(BATCH, "bat_t_account_followup")
        self.assertEqual(1, len(requests))
        self.assertEqual(DETACHED, requests[0].mode)
        self.assertEqual({}, dict(requests[0].inputs))

    def test_skipped_account_does_not_hand_off(self):
        externals, transport = T.fake_externals()
        repo = T.RecordingRepository(results={"fetch_account": [None]})
        service = TAccountService(repo=repo, externals=externals)
        result = service.process_daily_batch(account_key="MISSING")

        self.assertEqual("SKIPPED", result.status)
        self.assertEqual([], transport.requests)

    def test_detached_failure_does_not_fail_the_batch(self):
        externals, transport = T.fake_externals()
        transport.on(BATCH, "bat_t_account_followup", status="FAILED",
                     error="launch failed")
        repo = T.RecordingRepository(results={
            "fetch_account": [AccountRow("A1", "ACTIVE", 10.0)],
            "update_status": [1],
            "insert_ledger": ["ROW-1"],
        })
        service = TAccountService(repo=repo, externals=externals)
        result = service.process_daily_batch(account_key="A1")

        # Legacy `nohup ... &`: the parent has already committed and cannot be
        # failed by a detached child's later failure.
        self.assertEqual("SUCCESS", result.status)
        self.assertEqual("FAILED", externals.audit[-1].status)


if __name__ == "__main__":
    unittest.main()
