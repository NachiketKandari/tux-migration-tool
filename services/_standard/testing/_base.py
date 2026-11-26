"""``unittest`` base classes for the two case tables.

    class TestAccountRepository(RepositoryContractTest):
        module = account_repository
        repository = account_repository.AccountRepository
        CASES = (...)
        make_repository = lambda self, router: self.repository(router)

    class TestAccountService(ServiceContractTest):
        service = account_service.AccountService
        CASES = (...)

Each row runs in its own ``subTest``, so one broken contract does not hide
the rest, and the failure carries the row name plus the executed trace.
"""

from __future__ import annotations

import unittest

from .cases import run_repo_case, run_service_case
from .fakes import fake_externals


class RepositoryContractTest(unittest.TestCase):
    module = None
    repository = None
    CASES = ()

    def make_repository(self, router):
        return self.repository(router)

    def test_repository_contract(self):
        if not self.CASES:
            self.skipTest("no repository cases declared")
        for case in self.CASES:
            with self.subTest(case=case.name):
                problems = run_repo_case(self.module, self.make_repository, case)
                if problems:
                    self.fail("\n".join([case.name] + problems))


class ServiceContractTest(unittest.TestCase):
    service = None
    CASES = ()
    entrypoint = "process_daily_batch"

    def make_service(self, repo):
        externals, _ = fake_externals()
        return self.service(repo=repo, externals=externals)

    def test_service_flows(self):
        if not self.CASES:
            self.skipTest("no service cases declared")
        for case in self.CASES:
            with self.subTest(case=case.name):
                problems = run_service_case(self.make_service, case)
                if problems:
                    self.fail("\n".join([case.name] + problems))


def load_tests(loader, tests, pattern):
    """The base classes are imported by every suite; they are not suites."""
    return unittest.TestSuite()


__all__ = ["RepositoryContractTest", "ServiceContractTest"]
