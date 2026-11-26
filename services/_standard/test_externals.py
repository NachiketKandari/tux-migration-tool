"""Contracts for batch -> batch / SVC / script calls.

No real network; the process transport is exercised with the interpreter's
own ``-c`` so there is no shell and no external tool.
"""

import logging
import os
import sys
import tempfile
import unittest
import warnings

from services._standard import testing as T
from services._standard.errors import (
    ConfigError,
    ExternalChainError,
    ExternalError,
    ExternalNotConfigured,
)
from services._standard.externals import (
    ASYNC,
    BATCH,
    DETACHED,
    NO_INPUTS,
    SERVICE,
    Externals,
    Target,
)


class TestInProcessCalls(unittest.TestCase):
    def test_batch_with_no_inputs(self):
        seen = []

        def followup(**kwargs):
            seen.append(kwargs)

        ext = Externals([Target.inprocess("bat_followup", followup)])
        result = ext.call_batch("bat_followup", inputs=NO_INPUTS)
        self.assertEqual("SUCCESS", result.status)
        self.assertEqual([{}], seen)
        self.assertEqual((), result.input_keys)

    def test_batch_with_named_inputs(self):
        seen = []

        def followup(**kwargs):
            seen.append(kwargs)

        ext = Externals([Target.inprocess("bat_followup", followup)])
        result = ext.call_batch("bat_followup",
                                inputs={"process_date": "2026-11-19"})
        self.assertEqual("SUCCESS", result.status)
        self.assertEqual([{"process_date": "2026-11-19"}], seen)
        self.assertEqual(("process_date",), result.input_keys)
        self.assertNotEqual("-", result.inputs_hash)

    def test_none_inputs_is_a_configuration_error(self):
        ext = Externals([Target.inprocess("bat_followup", lambda **k: None)])
        with self.assertRaises(ConfigError):
            ext.call_batch("bat_followup", inputs=None)

    def test_unknown_target_fails_closed(self):
        ext = Externals([Target.inprocess("bat_followup", lambda **k: None)])
        with self.assertRaises(ExternalNotConfigured):
            ext.call_batch("bat_missing", inputs=NO_INPUTS, required=False)


class TestServiceCalls(unittest.TestCase):
    def setUp(self):
        logging.disable(logging.ERROR)

    def tearDown(self):
        logging.disable(logging.NOTSET)

    def test_async_notran_payload(self):
        ext, transport = T.fake_externals()
        transport.on(SERVICE, "SVC_X", status="ACCEPTED")
        result = ext.call_service("SVC_X", payload={"account_key": "A1"},
                                  async_=True, no_tran=True, required=False)
        self.assertEqual("ACCEPTED", result.status)
        request = transport.requests_of(SERVICE, "SVC_X")[0]
        self.assertEqual(ASYNC, request.mode)
        self.assertEqual({"account_key": "A1"}, dict(request.inputs))
        self.assertTrue(request.options["no_tran"])

    def test_failure_raises_only_when_required(self):
        ext, transport = T.fake_externals()
        transport.on(SERVICE, "SVC_X", status="FAILED", error="TPESVCFAIL")
        with self.assertRaises(ExternalError) as caught:
            ext.call_service("SVC_X", payload=NO_INPUTS)
        self.assertIn("TPESVCFAIL", str(caught.exception))
        transport.on(SERVICE, "SVC_X", status="FAILED", error="TPESVCFAIL")
        result = ext.call_service("SVC_X", payload=NO_INPUTS, required=False)
        self.assertEqual("FAILED", result.status)
        self.assertFalse(result.ok)
        self.assertEqual(2, len(ext.audit))


class TestProcessCalls(unittest.TestCase):
    def setUp(self):
        logging.disable(logging.ERROR)
        warnings.filterwarnings("ignore", category=ResourceWarning)
        self.log_dir = tempfile.mkdtemp()
        self.old = os.environ.get("BATCH_LOG_DIR")
        os.environ["BATCH_LOG_DIR"] = self.log_dir

    def tearDown(self):
        logging.disable(logging.NOTSET)
        warnings.resetwarnings()
        if self.old is None:
            os.environ.pop("BATCH_LOG_DIR", None)
        else:
            os.environ["BATCH_LOG_DIR"] = self.old

    def test_sync_process_success_and_failure(self):
        ext = Externals([
            Target.process("ok", [sys.executable, "-c", "print('ok')"]),
            Target.process("bad", [sys.executable, "-c", "raise SystemExit(3)"]),
        ])
        good = ext.call_batch("ok", inputs=NO_INPUTS)
        self.assertEqual("SUCCESS", good.status)
        self.assertIn("ok", good.payload)
        with self.assertRaises(ExternalError) as caught:
            ext.call_batch("bad", inputs=NO_INPUTS)
        self.assertEqual(3, caught.exception.result.exit_code)

    def test_detached_returns_pid_and_does_not_wait(self):
        ext = Externals([Target.process("det", [sys.executable, "-c", "pass"])])
        result = ext.call_batch("det", inputs=NO_INPUTS, mode=DETACHED)
        self.assertEqual("ACCEPTED", result.status)
        self.assertIsNotNone(result.pid)
        self.assertTrue(result.log_path)


class TestChainGuard(unittest.TestCase):
    def test_depth_limit(self):
        holder = {}

        def first(**kwargs):
            return holder["ext"].call_batch("second", inputs=NO_INPUTS)

        ext = Externals([Target.inprocess("first", first),
                         Target.inprocess("second", lambda **k: None)],
                        max_depth=1)
        holder["ext"] = ext
        with self.assertRaises(ExternalChainError):
            ext.call_batch("first", inputs=NO_INPUTS)

    def test_repeated_target_is_rejected(self):
        holder = {}

        def again(**kwargs):
            return holder["ext"].call_batch("again", inputs=NO_INPUTS)

        ext = Externals([Target.inprocess("again", again)], max_depth=8)
        holder["ext"] = ext
        with self.assertRaises(ExternalChainError):
            ext.call_batch("again", inputs=NO_INPUTS)


class TestCommonSeams(unittest.TestCase):
    def test_registration_status_and_hook_are_audited(self):
        ext, _ = T.fake_externals()
        with ext.registration("bat_t_account"):
            ext.publish_status("batch started")
            ext.pre_post_hook(0, target="SVC_X")
        kinds = [r.kind for r in ext.audit]
        self.assertEqual(["registration", "status", "hook", "registration"], kinds)
        self.assertIn("registration", ext.trace_text())


if __name__ == "__main__":
    unittest.main()
