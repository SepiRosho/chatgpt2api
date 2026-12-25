"""Runs HadesDev99/muse2api with two additions, without modifying it (uvicorn muse_guard:app):

1. A hard limit on browser pages. muse2api talks to Muse directly and only opens Chrome when that
   fails (or for browser sign-in). If Muse ever breaks the direct connection, every request would
   want its own page; here at most `browser_pages` exist at once, the rest wait their turn, and no
   page is opened while the server is short of memory.
2. Several jobs per account (`account_slots`). muse2api allows one; Muse itself accepts more.

GET/PUT /admin/guard reads and changes the settings (kept in data/guard.json).
If an update changes the internals this relies on, the browser is switched off instead of running
unlimited; see `error` in GET /admin/guard.
"""
from __future__ import annotations

import json
import logging
import os
import threading
import time

log = logging.getLogger("muse2api.guard")

DEFAULTS = {"browser_pages": 1, "browser_wait": 150, "min_free_mb": 700, "account_slots": 3}
LIMITS = {"browser_pages": (0, 8), "browser_wait": (5, 600), "min_free_mb": (0, 65536), "account_slots": (1, 8)}
GUIDED_ACTIVE = {"starting", "waiting_login", "browsing", "saving"}
STALE_AFTER = 1800  # a page held longer than this is considered lost


def free_memory_mb() -> int | None:
    """Memory a new browser could use: what the system has left, or less if the service is capped."""
    try:
        with open("/proc/meminfo", encoding="ascii") as f:
            free = next(int(line.split()[1]) // 1024 for line in f if line.startswith("MemAvailable:"))
    except (OSError, StopIteration, ValueError):
        return None
    try:
        with open("/proc/self/cgroup", encoding="ascii") as f:
            group = "/sys/fs/cgroup" + f.readline().strip().split("::", 1)[1]
        with open(group + "/memory.max", encoding="ascii") as f:
            cap = f.read().strip()
        if cap != "max":
            with open(group + "/memory.current", encoding="ascii") as f:
                free = min(free, (int(cap) - int(f.read())) // 2**20)
    except (OSError, IndexError, ValueError):
        pass
    return free


class Guard:
    def __init__(self, path: str, memory=free_memory_mb):
        self.path, self.memory = path, memory
        self.cond = threading.Condition()
        self.settings = dict(DEFAULTS)
        self.holders: dict[int, float] = {}  # thread id -> since
        self.waiting = self.opened = self.refused = 0
        self.last_refusal = self.error = ""
        self.guided = lambda: 0  # running browser sign-ins
        try:
            with open(path, encoding="utf-8") as f:
                self._apply(json.load(f))
        except (OSError, ValueError, TypeError):
            pass

    def _apply(self, values: dict) -> None:
        for key, (low, high) in LIMITS.items():
            if values.get(key) is not None:
                self.settings[key] = min(high, max(low, int(values[key])))

    def update(self, values: dict) -> None:
        with self.cond:
            self._apply(values)
            tmp = self.path + ".tmp"
            with open(tmp, "w", encoding="utf-8") as f:
                json.dump(self.settings, f)
            os.replace(tmp, self.path)
            self.cond.notify_all()

    def in_use(self) -> int:
        now = time.monotonic()
        for tid in [t for t, since in self.holders.items() if now - since > STALE_AFTER]:
            del self.holders[tid]
        return len(self.holders) + self.guided()

    def _refuse(self, why: str) -> str:
        self.refused += 1
        self.last_refusal = why
        log.warning("Browser page refused: %s", why)
        return why

    def problem(self) -> str:
        """Why no page may be opened at all right now ('' if one may)."""
        if self.settings["browser_pages"] == 0:
            return "the browser is turned off"
        free = self.memory()
        if free is not None and free < self.settings["min_free_mb"]:
            return f"the server only has {free} MB of memory left"
        return ""

    def enter(self) -> str:
        """Wait for a page slot for this thread. Returns '' or the reason there is none."""
        tid = threading.get_ident()
        with self.cond:
            if tid in self.holders:
                return ""
            deadline = time.monotonic() + self.settings["browser_wait"]
            self.waiting += 1
            try:
                while True:
                    if self.settings["browser_pages"] == 0:
                        return self._refuse(self.problem())
                    if self.in_use() < self.settings["browser_pages"]:
                        why = self.problem()
                        if why:
                            return self._refuse(why)
                        self.holders[tid] = time.monotonic()
                        self.opened += 1
                        return ""
                    left = deadline - time.monotonic()
                    if left <= 0:
                        return self._refuse("all browser pages are busy")
                    self.cond.wait(min(left, 1.0))
            finally:
                self.waiting -= 1

    def leave(self) -> None:
        with self.cond:
            if self.holders.pop(threading.get_ident(), None) is not None:
                self.cond.notify_all()

    def snapshot(self) -> dict:
        with self.cond:
            return {"settings": dict(self.settings), "pages_in_use": self.in_use(), "pages_waiting": self.waiting,
                    "pages_opened": self.opened, "pages_refused": self.refused, "last_refusal": self.last_refusal,
                    "free_memory_mb": self.memory(), "error": self.error}


class AccountSlots(set):
    """Stands in for muse2api's set of busy accounts: an account is busy once `account_slots` jobs hold it."""

    def __init__(self, guard: Guard):
        super().__init__()
        self.guard, self.jobs = guard, {}

    def _sync(self, account: str) -> None:
        if self.jobs.get(account, 0) >= self.guard.settings["account_slots"]:
            super().add(account)
        else:
            super().discard(account)

    def add(self, account: str) -> None:
        self.jobs[account] = self.jobs.get(account, 0) + 1
        self._sync(account)

    def discard(self, account: str) -> None:
        left = self.jobs.get(account, 0) - 1
        if left > 0:
            self.jobs[account] = left
        else:
            self.jobs.pop(account, None)
        self._sync(account)

    def resync(self) -> None:
        for account in list(self.jobs):
            self._sync(account)


def limit_browser(guard: Guard, engine_class, error_class) -> None:
    """Wrap every way the engine starts Chrome or opens and closes a page."""
    start, open_page, close, stop_idle = (getattr(engine_class, n) for n in ("start", "_open_page", "close_current_page", "stop_if_idle"))

    def enter():
        why = guard.enter()
        if why:
            raise error_class(f"Muse's direct connection failed and the browser fallback isn't available: {why}")

    def guarded_start(self):
        enter()
        try:
            return start(self)
        except BaseException:
            guard.leave()
            raise

    def guarded_open_page(self, *args, **kwargs):
        enter()
        try:
            if not self.browser:  # Chrome was shut down while this thread waited for its turn
                start(self)
            return open_page(self, *args, **kwargs)
        except BaseException:
            guard.leave()
            raise

    def guarded_close(self):
        try:
            return close(self)
        finally:
            guard.leave()

    def guarded_stop_if_idle(self):
        with guard.cond:
            if guard.holders:
                return None  # another job is about to use, or using, this Chrome
            return stop_idle(self)

    engine_class.start, engine_class._open_page = guarded_start, guarded_open_page
    engine_class.close_current_page, engine_class.stop_if_idle = guarded_close, guarded_stop_if_idle


def limit_sign_in(guard: Guard, manager) -> None:
    """Browser sign-in counts as a page too, but is refused at once instead of waiting."""
    start_session = manager.start_session
    guard.guided = lambda: sum(1 for s in list(manager._sessions.values()) if s.get("status") in GUIDED_ACTIVE)

    async def guarded_start_session(*args, **kwargs):
        # muse2api ends an unfinished sign-in when a new one starts, so that one doesn't count.
        replaced = 0 if kwargs.get("mode") == "browse" else sum(
            1 for s in list(manager._sessions.values()) if s.get("status") in GUIDED_ACTIVE and s.get("mode", "login") != "browse")
        with guard.cond:
            full = guard.in_use() - replaced >= guard.settings["browser_pages"]
            why = guard.problem() or ("all browser pages are busy" if full else "")
        if why:
            raise ValueError(f"Can't open a browser right now: {why}")
        return await start_session(*args, **kwargs)

    manager.start_session = guarded_start_session


def install():
    import muse2api.app as m
    from fastapi import Body, Depends, HTTPException

    guard = Guard(os.path.join(m.CFG.data_dir, "guard.json"))
    slots = None
    try:
        limit_browser(guard, type(m.engine), m.MuseGenerationError)
        limit_sign_in(guard, m.guided_login_manager)
    except Exception as exc:  # noqa: BLE001 - unknown internals: better no browser than an unlimited one
        guard.error = f"This muse2api version isn't supported by muse_guard ({exc}); the browser fallback is off"
        log.error(guard.error)
        m.CFG.transport = "noise"
    try:
        if type(m.ACCOUNT_POOL.busy_accounts) is not set:
            raise TypeError("busy_accounts is not a set")
        slots = m.ACCOUNT_POOL.busy_accounts = AccountSlots(guard)
    except Exception as exc:  # noqa: BLE001
        guard.error = (guard.error + " " if guard.error else "") + f"One job per account only ({exc})"
        log.error(guard.error)

    def state() -> dict:
        return {**guard.snapshot(), "account_jobs": dict(slots.jobs) if slots is not None else {},
                "slots_supported": slots is not None}

    @m.app.get("/admin/guard")
    def get_guard(_=Depends(m.auth)):
        return state()

    @m.app.put("/admin/guard")
    def put_guard(values: dict = Body(...), _=Depends(m.auth)):
        try:
            guard.update({k: v for k, v in values.items() if k in LIMITS})
        except (TypeError, ValueError):
            raise HTTPException(400, "Settings must be whole numbers") from None
        if slots is not None:
            with m.ACCOUNT_POOL.cond:
                slots.resync()
                m.ACCOUNT_POOL.cond.notify_all()
        return state()

    return m.app


if os.environ.get("MUSE_GUARD_TEST") != "1":
    app = install()
