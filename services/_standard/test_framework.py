"""Self-tests for the test kit: the fakes record what the assertions read."""

import unittest

from services._standard import testing as T


class TestFakeRouter(unittest.TestCase):
    def test_serves_per_statement_answers_and_commits_once(self):
        router = T.FakeRouter()
        router.on("SELECT A", rows=[(1,), (2,)], rowcount=2)
        router.on("UPDATE B", rowcount=0)
        with router.get_connection(mode=T.DbMode.WRITE) as conn:
            with conn.cursor() as cur:
                cur.execute("SELECT A FROM T_ACCOUNT")
                self.assertEqual(cur.fetchall(), [(1,), (2,)])
                cur.execute("UPDATE B SET X = 1")
                self.assertEqual(cur.rowcount, 0)
        self.assertEqual(router.commits, [1])
        self.assertEqual(router.rollbacks, [])
        self.assertEqual(router.txn_ends, [(1, False)])
        self.assertEqual(len(router.sqls()), 2)

    def test_failure_rolls_back_and_raises(self):
        router = T.FakeRouter()
        router.fail("UPDATE B", T.DatabaseError("nope"))
        with self.assertRaises(T.DatabaseError):
            with router.get_connection(mode=T.DbMode.WRITE) as conn:
                with conn.cursor() as cur:
                    cur.execute("UPDATE B SET X = 1")
        self.assertEqual(router.commits, [])
        self.assertEqual(router.rollbacks, [1])


class TestRecordingRepository(unittest.TestCase):
    def test_records_order_binds_and_queued_answers(self):
        repo = T.RecordingRepository(
            results={"fetch_account": [[("A1", "ACTIVE")]]},
            errors={"update_status": T.DatabaseError("boom")})
        with self.assertRaises(T.DatabaseError):
            with repo.transaction():
                self.assertEqual(repo.fetch_account(account_key="A1"),
                                 [("A1", "ACTIVE")])
                repo.update_status(acc_id="A1", status="DONE")
        self.assertEqual([c.method for c in repo.calls],
                         ["fetch_account", "update_status"])
        self.assertTrue(T.Call("fetch_account", kwargs={"account_key": "A1"})
                        .matches(repo.calls[0]))
        self.assertEqual(repo.events,
                         ["transaction.begin", "transaction.rollback"])


class TestCaseRunnerReportsMismatch(unittest.TestCase):
    def test_a_wrong_return_is_a_problem_with_a_trace(self):
        class Module:
            SELECT_A = "SELECT A FROM T_ACCOUNT"

        class Repo:
            def __init__(self, router):
                self.router = router

            def fetch(self):
                with self.router.get_connection(mode=T.DbMode.READ) as conn:
                    with conn.cursor() as cur:
                        cur.execute(Module.SELECT_A)
                        return cur.fetchone()

            def trace_text(self, limit=5):
                return "trace"

        case = T.RepoCase("wrong row", "fetch", "select_one",
                          const="SELECT_A", mode="read",
                          rows=(("A1",),), returns=("WRONG",))
        problems = T.run_repo_case(Module, lambda r: Repo(r), case)
        self.assertTrue(any("returned" in p for p in problems), problems)


class TestOnlyThreeLogLevels(unittest.TestCase):
    """The standard allows DEBUG, INFO and ERROR only."""

    def test_production_modules_do_not_emit_warning_or_fatal(self):
        from pathlib import Path

        root = Path(__file__).parent
        production = [
            root / "errors.py",
            root / "externals.py",
            root / "logging_setup.py",
            root / "repository.py",
            root / "service.py",
            root / "testing" / "fakes.py",
            root / "testing" / "cases.py",
            root / "testing" / "_base.py",
            root / "example" / "t_account_repository.py",
            root / "example" / "t_account_service.py",
        ]
        forbidden = (".warning(", ".warn(", ".critical(", ".fatal(")
        offenders = []
        for path in production:
            text = path.read_text()
            for token in forbidden:
                if token in text:
                    offenders.append("%s contains %s" % (path.name, token))
        self.assertEqual([], offenders)


if __name__ == "__main__":
    unittest.main()
