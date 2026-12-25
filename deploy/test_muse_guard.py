"""python -m unittest deploy/test_muse_guard.py (needs nothing but Python 3.11+)"""
import asyncio, os, sys, tempfile, threading, time, unittest

os.environ["MUSE_GUARD_TEST"] = "1"
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import muse_guard as g


class FakeEngine:
    """The parts of MuseEngine the guard wraps, recording how much runs at once."""
    def __init__(self): self.browser, self.pages, self.peak, self.starts, self.lock = None, 0, 0, 0, threading.Lock()
    def start(self):
        with self.lock:
            if not self.browser: self.browser = object(); self.starts += 1
    def _open_page(self):
        if not self.browser: raise RuntimeError("Browser disconnected")
        with self.lock: self.pages += 1; self.peak = max(self.peak, self.pages)
        return "page"
    def close_current_page(self):
        with self.lock: self.pages = max(0, self.pages - 1)
    def stop_if_idle(self):
        if not self.pages: self.browser = None


class GuardTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp(); self.free = 4000
        self.guard = g.Guard(os.path.join(self.dir, "guard.json"), memory=lambda: self.free)
        self.cls = type("Engine", (FakeEngine,), dict(FakeEngine.__dict__)); g.limit_browser(self.guard, self.cls, RuntimeError); self.engine = self.cls()

    def job(self, hold=0.02):
        e = self.engine
        try:
            if not e.browser: e.start()
            e._open_page(); time.sleep(hold)
        finally: e.close_current_page(); e.stop_if_idle()

    def run_jobs(self, n, **kw):
        errors = []
        def run():
            try: self.job(**kw)
            except Exception as exc: errors.append(str(exc))
        ts = [threading.Thread(target=run) for _ in range(n)]; [t.start() for t in ts]; [t.join(20) for t in ts]
        return errors

    def test_twenty_failing_requests_never_open_more_than_the_limit(self):
        for pages in (1, 3):
            self.guard.update({"browser_pages": pages}); self.engine.peak = 0
            self.assertEqual(self.run_jobs(20), []); self.assertLessEqual(self.engine.peak, pages)
            self.assertEqual(self.guard.snapshot()["pages_in_use"], 0); self.assertIsNone(self.engine.browser)

    def test_low_memory_off_and_timeout_refuse(self):
        self.free = 300; self.assertIn("300 MB", self.run_jobs(1)[0]); self.assertEqual(self.engine.starts, 0)
        self.free = 4000; self.guard.update({"browser_pages": 0}); self.assertIn("turned off", self.run_jobs(1)[0]); self.assertEqual(self.engine.starts, 0)
        self.guard.update({"browser_pages": 1}); self.guard.settings["browser_wait"] = 0.1
        self.assertTrue(any("busy" in e for e in self.run_jobs(2, hold=0.6)))

    def test_failed_open_gives_the_slot_back(self):
        broken = lambda self: (_ for _ in ()).throw(RuntimeError("crash"))
        cls = type("E", (FakeEngine,), {**FakeEngine.__dict__, "_open_page": broken}); g.limit_browser(self.guard, cls, RuntimeError)
        with self.assertRaises(RuntimeError): cls()._open_page()
        self.assertEqual(self.guard.snapshot()["pages_in_use"], 0)

    def test_sign_in_counts_as_a_page(self):
        class Manager:
            _sessions = {}
            async def start_session(self, **kw): self._sessions["s"] = {"status": "waiting_login"}; return "started"
        m = Manager(); g.limit_sign_in(self.guard, m)
        self.assertEqual(asyncio.run(m.start_session()), "started")
        self.assertEqual(asyncio.run(m.start_session()), "started")  # replaces the unfinished sign-in
        with self.assertRaises(ValueError): asyncio.run(m.start_session(mode="browse"))
        self.guard.settings["browser_wait"] = 0.1; self.assertIn("busy", self.run_jobs(1)[0])
        m._sessions["s"]["status"] = "done"; self.assertEqual(self.run_jobs(1), [])

    def test_account_slots(self):
        s = g.AccountSlots(self.guard); self.guard.update({"account_slots": 2})
        s.add("a"); self.assertNotIn("a", s); s.add("a"); self.assertIn("a", s); self.assertEqual(s | {"x"}, {"a", "x"})
        s.discard("a"); self.assertNotIn("a", s); s.discard("a"); s.discard("a"); self.assertEqual(s.jobs, {})
        s.add("a"); self.guard.update({"account_slots": 1}); s.resync(); self.assertIn("a", s)

    def test_settings_are_kept_and_clamped(self):
        self.guard.update({"browser_pages": 99, "account_slots": 0}); again = g.Guard(self.guard.path)
        self.assertEqual((again.settings["browser_pages"], again.settings["account_slots"]), (8, 1))


if __name__ == "__main__": unittest.main()
