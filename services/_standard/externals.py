"""The one way a converted batch calls another batch, an SVC or a script.

The source expresses three different things:

- a **batch** call: another ``bat_*`` process, with named inputs or none,
  either waited for or detached (legacy ``nohup ... &``);
- a **service** call: a Tuxedo ``SVC_*`` with an FML/payload, usually
  ``tpacall`` (enqueue, no reply) and sometimes ``TPNOTRAN``;
- a **script**: mail/status shell helpers (legacy ``system()``).

They share validation, chain guards, audit and logging, so they share one
object. They do **not** share a signature: ``call_batch``, ``call_service``
and ``run_script`` are deliberately separate, because the arguments and the
failure policy differ. A generic ``invoke("svc", ...)`` would hide that in a
bag of options and make grep/review harder.

No shell is ever built. Inputs are named values; the process transport turns
them into argv with ``shell=False``. Values are never logged (only their keys
and a short hash).

Usage::

    externals = Externals(targets=[
        Target.inprocess("bat_t_followup", run_followup),
        Target.process("bat_t_archive", ["/opt/batch/run.sh"]),
    ])
    externals.call_batch("bat_t_followup", inputs=NO_INPUTS)
    externals.call_batch("bat_t_archive", inputs={"process_date": day},
                         mode="detached")
    externals.call_service("SVC_TARGET", payload={"account_key": key},
                           async_=True, no_tran=True, required=False)
    externals.run_script("mail", args=["job_failure"])
"""

from __future__ import annotations

import contextlib
import contextvars
import hashlib
import json
import logging
import os
import subprocess
import time
from collections.abc import Mapping
from dataclasses import dataclass
from datetime import date, datetime
from types import MappingProxyType
from typing import Any, Optional, Tuple

from .errors import (
    ConfigError,
    ExternalChainError,
    ExternalError,
    ExternalNotConfigured,
    ExternalTimeoutError,
)

#: The only value that means "this call has no inputs". ``None`` is a
#: configuration error, so a missing argument cannot silently become empty.
NO_INPUTS = MappingProxyType({})

BATCH = "batch"
SERVICE = "service"
SCRIPT = "script"
REGISTRATION = "registration"
STATUS = "status"
HOOK = "hook"

SYNC = "sync"
DETACHED = "detached"
ASYNC = "async"

_OK_STATUSES = ("SUCCESS", "ACCEPTED", "SKIPPED")

logger = logging.getLogger("app.services.externals")


@dataclass(frozen=True)
class CallContext:
    run_id: str = "-"
    call_id: str = "-"
    depth: int = 0
    chain: Tuple[str, ...] = ()


_CTX = contextvars.ContextVar("batch_call_context", default=None)


@dataclass(frozen=True)
class Target:
    """One logical target and its local adapter."""

    kind: str
    name: str
    handler: Any = None
    argv: Tuple[str, ...] = ()
    cwd: Optional[str] = None

    @classmethod
    def inprocess(cls, name, handler, *, kind=BATCH):
        return cls(kind=kind, name=name, handler=handler)

    @classmethod
    def process(cls, name, argv, *, cwd=None, kind=BATCH):
        return cls(kind=kind, name=name, argv=tuple(argv), cwd=cwd)


@dataclass(frozen=True)
class Request:
    kind: str
    target: str
    inputs: Mapping
    mode: str
    options: Mapping
    context: CallContext


@dataclass(frozen=True)
class Response:
    ok: bool = True
    exit_code: Optional[int] = 0
    payload: Any = None
    error: Optional[str] = None
    pid: Optional[int] = None
    log_path: Optional[str] = None


@dataclass(frozen=True)
class CallResult:
    kind: str
    target: str
    mode: str
    status: str
    run_id: str = "-"
    call_id: str = "-"
    exit_code: Optional[int] = None
    duration_ms: float = 0.0
    error: Optional[str] = None
    payload: Any = None
    pid: Optional[int] = None
    log_path: Optional[str] = None
    input_keys: Tuple[str, ...] = ()
    inputs_hash: str = "-"

    @property
    def ok(self):
        return self.status in _OK_STATUSES

    def as_dict(self):
        data = {
            "kind": self.kind,
            "target": self.target,
            "mode": self.mode,
            "status": self.status,
            "run_id": self.run_id,
            "call_id": self.call_id,
            "input_keys": list(self.input_keys),
            "inputs_hash": self.inputs_hash,
        }
        for key in ("exit_code", "duration_ms", "error", "pid", "log_path"):
            value = getattr(self, key)
            if value is not None:
                data[key] = round(value, 1) if key == "duration_ms" else value
        return data


class Transport:
    """Move one Request and return a Response. Tests replace this."""

    def send(self, request: Request) -> Response:  # pragma: no cover - interface
        raise NotImplementedError


class InProcessTransport(Transport):
    """Call a Python callable. No process, no shell."""

    def send(self, request):
        if request.mode in (DETACHED, ASYNC):
            raise ConfigError(
                "%s:%s is in-process; detached/async needs a process or queue transport"
                % (request.kind, request.target))
        target = request.options.get("target")
        if target is None or target.handler is None:
            raise ConfigError("%s:%s has no in-process handler" %
                              (request.kind, request.target))
        kwargs = dict(request.inputs)
        value = target.handler(**kwargs)
        if value is None:
            return Response(ok=True)
        if hasattr(value, "status") and hasattr(value, "as_dict"):
            return Response(ok=value.ok, payload=value.as_dict(),
                            error=getattr(value, "error", None))
        if isinstance(value, Mapping) and "status" in value:
            ok = value["status"] not in ("FAILED",)
            return Response(ok=ok, payload=dict(value))
        return Response(ok=True, payload=value)


class SubprocessTransport(Transport):
    """Run an argv target. Never builds a shell string."""

    def send(self, request):
        target = request.options.get("target")
        if target is None:
            raise ConfigError("%s:%s has no process target" %
                              (request.kind, request.target))
        argv = list(target.argv)
        argv.extend(_argv_inputs(request.inputs))
        argv.extend(str(a) for a in request.options.get("args", ()))
        env = dict(os.environ)
        env.update({str(k): str(v) for k, v in request.options.get("env", {}).items()})
        env.update({
            "BATCH_RUN_ID": request.context.run_id,
            "BATCH_CALL_ID": request.context.call_id,
            "BATCH_DEPTH": str(request.context.depth),
            "BATCH_CHAIN": ",".join(request.context.chain),
        })
        timeout = request.options.get("timeout_s")
        if request.mode in (DETACHED, ASYNC):
            path = request.options.get("log_path")
            if not path:
                log_dir = request.options.get("log_dir") or "log"
                os.makedirs(log_dir, exist_ok=True)
                path = os.path.join(log_dir, _safe_name(request.context.call_id) + ".log")
            handle = open(path, "ab")
            try:
                proc = subprocess.Popen(
                    argv, cwd=target.cwd, env=env, stdin=subprocess.DEVNULL,
                    stdout=handle, stderr=subprocess.STDOUT,
                    start_new_session=True)
            finally:
                handle.close()
            return Response(ok=True, pid=proc.pid, log_path=path)
        try:
            done = subprocess.run(argv, cwd=target.cwd, env=env,
                                  capture_output=True, text=True, timeout=timeout)
        except subprocess.TimeoutExpired:
            return Response(ok=False, exit_code=None, error="timeout")
        return Response(ok=done.returncode == 0, exit_code=done.returncode,
                        payload=done.stdout, error=done.stderr.strip() or None)


class Externals:
    """Validated, audited external calls for one service instance."""

    def __init__(self, targets=None, *, transport=None, max_depth=8,
                 max_calls=500, log=None):
        if isinstance(targets, Mapping):
            self._targets = dict(targets)
        else:
            self._targets = {(t.kind, t.name): t for t in (targets or ())}
        self._transport = transport
        self.max_depth = max_depth
        self.max_calls = max_calls
        self._log = log or logger
        self._audit = []
        self._n = 0
        self._seed = CallContext(
            run_id=os.environ.get("BATCH_RUN_ID", str(os.getpid())),
            call_id=os.environ.get("BATCH_CALL_ID", "-"),
            depth=int(os.environ.get("BATCH_DEPTH", "0") or "0"),
            chain=tuple(c for c in os.environ.get("BATCH_CHAIN", "").split(",") if c),
        )

    @classmethod
    def from_env(cls, targets=None, **kwargs):
        """Resume the parent's run id/depth/chain in a child process."""
        return cls(targets, **kwargs)

    # -- read-out ---------------------------------------------------------

    @property
    def audit(self):
        return tuple(self._audit)

    def trace_text(self, limit=5):
        rows = self._audit[-limit:]
        if not rows:
            return "no external calls"
        return "\n".join(
            "  #%d %s:%s %s %s" % (i + 1, r.kind, r.target, r.mode, r.status)
            for i, r in enumerate(rows))

    # -- public call API --------------------------------------------------

    def call_batch(self, name, *, inputs=NO_INPUTS, mode=SYNC,
                   required=True, timeout_s=None):
        if mode not in (SYNC, DETACHED):
            raise ConfigError("batch mode must be sync|detached, got %r" % (mode,))
        if mode == DETACHED and timeout_s is not None:
            raise ConfigError("a detached batch has no wait; timeout_s is not valid")
        return self._call(BATCH, name, inputs, mode, {"timeout_s": timeout_s}, required)

    def call_service(self, name, *, payload=NO_INPUTS, async_=False,
                     no_tran=False, required=True, timeout_s=30):
        mode = ASYNC if async_ else SYNC
        return self._call(SERVICE, name, payload, mode,
                          {"no_tran": bool(no_tran), "timeout_s": timeout_s}, required)

    def run_script(self, name, *, args=(), inputs=NO_INPUTS, env=NO_INPUTS,
                   mode=SYNC, required=False, timeout_s=60):
        if not isinstance(env, Mapping):
            raise ConfigError("script env must be a mapping")
        return self._call(SCRIPT, name, inputs, mode,
                          {"args": tuple(args), "env": dict(env),
                           "timeout_s": timeout_s}, required)

    def send_mail(self, template, *, inputs=NO_INPUTS):
        return self.run_script("mail:" + template, args=(template,), inputs=inputs)

    # -- common/utility seams --------------------------------------------

    def claim(self, service_name, *, channel="NA", pipe_id="NA"):
        return self._note(REGISTRATION, service_name, "ACCEPTED",
                          channel=channel, pipe_id=pipe_id)

    def release(self, service_name):
        return self._note(REGISTRATION, service_name, "ACCEPTED")

    @contextlib.contextmanager
    def registration(self, service_name, *, channel="NA", pipe_id="NA"):
        self.claim(service_name, channel=channel, pipe_id=pipe_id)
        try:
            yield
        finally:
            self.release(service_name)

    def publish_status(self, message, *, tag=None):
        return self._note(STATUS, str(tag or self._ctx().run_id), "SUCCESS",
                          message=message)

    def pre_post_hook(self, stage, *, target=None):
        return self._note(HOOK, str(target or "-"), "SUCCESS", stage=stage)

    # -- internals --------------------------------------------------------

    def _ctx(self):
        return _CTX.get() or self._seed

    def _note(self, kind, target, status, **fields):
        result = CallResult(kind=kind, target=target, mode=SYNC, status=status,
                            run_id=self._ctx().run_id,
                            call_id=self._ctx().call_id)
        self._audit.append(result)
        tail = " ".join("%s=%s" % (k, v) for k, v in fields.items())
        self._log.info("%s.note target=%s %s", kind, target, tail)
        return result

    def _target(self, kind, name):
        target = self._targets.get((kind, name))
        if target is None:
            if self._transport is not None:
                # A test transport may answer logical targets without a
                # declared local adapter (it is the adapter).
                return Target(kind=kind, name=name)
            raise ExternalNotConfigured(
                "no target configured for %s:%s" % (kind, name))
        return target

    def _transport_for(self, target):
        if self._transport is not None:
            return self._transport
        if target.handler is not None:
            return InProcessTransport()
        if target.argv:
            return SubprocessTransport()
        raise ExternalNotConfigured(
            "%s:%s has neither a handler nor an argv" % (target.kind, target.name))

    def _call(self, kind, name, inputs, mode, options, required):
        target = self._target(kind, name)
        inputs = _validate_inputs(kind, name, inputs)
        parent = self._ctx()
        if len(self._audit) >= self.max_calls:
            raise ExternalChainError(
                "external call budget exhausted (%d) at %s:%s"
                % (self.max_calls, kind, name))
        hop = "%s:%s" % (kind, name)
        if hop in parent.chain:
            raise ExternalChainError(
                "batch chain repeats %s (chain=%s)" % (hop, " -> ".join(parent.chain)))
        depth = parent.depth + 1
        if depth > self.max_depth:
            raise ExternalChainError(
                "batch chain depth %d exceeds %d (chain=%s)"
                % (depth, self.max_depth, " -> ".join(parent.chain + (hop,))))
        self._n += 1
        run_id = parent.run_id if parent.run_id not in ("", "-") else str(os.getpid())
        call_id = "%s/%d" % (run_id, self._n)
        context = CallContext(run_id=run_id, call_id=call_id, depth=depth,
                              chain=parent.chain + (hop,))
        timeout = options.get("timeout_s")
        request = Request(kind=kind, target=name, inputs=inputs, mode=mode,
                          options={**options, "target": target,
                                   "timeout_s": timeout}, context=context)
        started = time.perf_counter()
        keys = tuple(sorted(inputs.keys()))
        digest = _inputs_hash(inputs)
        self._log.info(
            "%s.call target=%s mode=%s required=%s call_id=%s run_id=%s "
            "depth=%d input_keys=%s inputs_hash=%s",
            kind, name, mode, required, call_id, run_id, depth, list(keys), digest)
        response = None
        error = None
        try:
            with _context(context):
                response = self._transport_for(target).send(request)
        except (ExternalError, ExternalChainError):
            raise
        except Exception as exc:  # transport/process/handler failure
            error = exc
            response = Response(ok=False, error="%s: %s" % (type(exc).__name__, exc))
        duration = (time.perf_counter() - started) * 1000
        if response is None:
            response = Response(ok=False, error="transport returned no response")
        if error is not None:
            status = "FAILED"
        elif response.ok:
            status = "ACCEPTED" if mode in (DETACHED, ASYNC) else "SUCCESS"
        else:
            status = "TIMEOUT" if response.error == "timeout" else "FAILED"
        result = CallResult(
            kind=kind, target=name, mode=mode, status=status,
            run_id=run_id, call_id=call_id, exit_code=response.exit_code,
            duration_ms=duration, error=response.error,
            payload=response.payload, pid=response.pid,
            log_path=response.log_path, input_keys=keys, inputs_hash=digest)
        self._audit.append(result)
        self._log.info(
            "%s.end target=%s status=%s exit_code=%s duration_ms=%.1f "
            "call_id=%s pid=%s log_path=%s error=%s",
            kind, name, status, response.exit_code, duration, call_id,
            response.pid, response.log_path, response.error)
        if not result.ok and required:
            if status == "TIMEOUT":
                raise ExternalTimeoutError(kind, name, "timeout after %ss" % (timeout,),
                                           result=result, cause=error)
            raise ExternalError(kind, name, response.error or status,
                                result=result, cause=error)
        if not result.ok:
            # No warning level in this standard: a failed optional call is an
            # ERROR event that the service chose to continue past.
            self._log.error("%s.optional_failed target=%s status=%s error=%s",
                            kind, name, status, response.error)
        return result


# -- helpers ---------------------------------------------------------------

@contextlib.contextmanager
def _context(context):
    token = _CTX.set(context)
    try:
        yield
    finally:
        _CTX.reset(token)


def _validate_inputs(kind, name, inputs):
    if inputs is None:
        raise ConfigError("%s:%s inputs must be NO_INPUTS or a mapping, not None"
                          % (kind, name))
    if not isinstance(inputs, Mapping):
        raise ConfigError("%s:%s inputs must be a mapping" % (kind, name))
    for key, value in inputs.items():
        if not isinstance(key, str) or not key.isidentifier():
            raise ConfigError("%s:%s input key %r is not an identifier" % (kind, name, key))
        if isinstance(value, (list, tuple, set)):
            if not all(_scalar(v) for v in value):
                raise ConfigError("%s:%s input %r has a non-scalar item" % (kind, name, key))
        elif not _scalar(value):
            raise ConfigError("%s:%s input %r is not a scalar" % (kind, name, key))
    return MappingProxyType(dict(inputs))


def _scalar(value):
    return value is None or isinstance(value, (str, int, float, bool, date, datetime))


def _format(value):
    if isinstance(value, (date, datetime)):
        return value.isoformat()
    if isinstance(value, bool):
        return "true" if value else "false"
    return "" if value is None else str(value)


def _argv_inputs(inputs):
    return ["--%s=%s" % (key, _format(value)) for key, value in sorted(inputs.items())]


def _inputs_hash(inputs):
    try:
        raw = json.dumps(dict(inputs), sort_keys=True, default=str)
    except TypeError:
        raw = repr(sorted(inputs.items()))
    return hashlib.sha1(raw.encode("utf-8")).hexdigest()[:8]


def _safe_name(value):
    return "".join(c if c.isalnum() or c in "-_." else "_" for c in str(value))


__all__ = [
    "ASYNC", "BATCH", "CallContext", "CallResult", "DETACHED", "Externals",
    "HOOK", "InProcessTransport", "NO_INPUTS", "REGISTRATION", "Request",
    "Response", "SCRIPT", "SERVICE", "STATUS", "SYNC", "SubprocessTransport",
    "Target", "Transport",
]
