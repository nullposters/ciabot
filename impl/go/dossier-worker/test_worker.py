import contextlib
import json
import multiprocessing
import os
import socket
import stat
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest import mock

import worker
from worker import MAX_REQUEST, VERSION, Scorer, serve


class ScorerTests(unittest.TestCase):
    def setUp(self):
        self.calls = []
        vectors = {
            "weather forecast": [2, 0],
            "summer rain": [0, 3],
            "snack time": [1, 0],
            "more rain": [0, 1],
            "low confidence": [-1, -1],
        }

        def embed(texts):
            self.calls.append(list(texts))
            return [vectors[text] for text in texts]

        self.scorer = Scorer(embed)
        self.request = {
            "version": VERSION,
            "text": "more rain",
            "threshold": 0.35,
            "topics": [
                {"name": "first", "examples": ["weather forecast", "summer rain"]},
                {"name": "second", "examples": ["snack time", "summer rain"]},
            ],
        }

    def test_closest_example_and_stable_tie(self):
        match = self.scorer.score(self.request)
        self.assertEqual(match, {"version": VERSION, "state": "match", "topic": "first", "similarity": 1.0})

    def test_topic_analysis_preserves_dossier_requests(self):
        topic = self.request["topics"][0]
        query = {
            "version": VERSION,
            "operation": "analyze",
            "text": "more rain",
            "keys": ["weather forecast", "summer rain", "snack time"],
            "topics": [topic],
        }
        self.assertEqual(self.scorer.score(query), {
            "version": VERSION, "state": "ready", "scores": [1.0], "rank": [1, 0, 2],
        })
        self.assertEqual(self.scorer.score(self.request), {
            "version": VERSION, "state": "match", "topic": "first", "similarity": 1.0,
        })

    def test_low_confidence(self):
        self.request["text"] = "low confidence"
        self.assertEqual(self.scorer.score(self.request)["state"], "no_match")

    def test_short_text_does_not_call_model(self):
        self.request["text"] = "one"
        self.assertEqual(self.scorer.score(self.request)["state"], "unscorable")
        self.assertEqual(self.calls, [])

    def test_wrong_protocol_version(self):
        self.request["version"] = 9
        self.assertEqual(self.scorer.score(self.request)["state"], "unavailable")
        self.assertEqual(self.calls, [])

    def test_examples_cached_but_message_embedded_each_time(self):
        self.scorer.score(self.request)
        self.scorer.score(self.request)
        self.assertEqual(self.calls, [["weather forecast", "summer rain", "snack time"], ["more rain"], ["more rain"]])

    def test_updated_examples_change_classification(self):
        self.scorer.score(self.request)
        self.request["topics"][0]["examples"] = ["weather forecast"]
        self.assertEqual(self.scorer.score(self.request)["topic"], "second")
        self.assertEqual(self.calls[-2:], [["more rain"], ["more rain"]])

    @unittest.skipUnless(os.name == "posix", "the worker's Unix socket server is POSIX-only")
    def test_socket_recovers_after_unclean_shutdown(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "worker.sock"
            for _ in range(2):
                worker = multiprocessing.get_context("fork").Process(target=serve, args=(path, self.scorer))
                worker.start()
                try:
                    self.assertEqual(self.socket_score(path)["state"], "match")
                    self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o660)
                finally:
                    worker.kill()
                    worker.join(5)
                    self.assertFalse(worker.is_alive())

    def profile(self, name, examples=1):
        return (tuple(f"{name} {i}" for i in range(examples)),)

    def cached(self, embedded, profiles):
        """Return which profiles had to be embedded again, asking for each in turn."""
        embedded.clear()
        for profile in profiles:
            self.scorer.examples(profile)
        return embedded

    def test_cache_fits_many_servers(self):
        embedded = []
        self.scorer.embed = lambda texts: embedded.append(texts) or [[1.0, 0.0] for _ in texts]
        profiles = [self.profile(f"server {i}", 30) for i in range(200)]
        self.cached(embedded, profiles)
        self.assertEqual(self.cached(embedded, profiles), [])

    def test_cache_drops_the_least_recently_used_over_its_limit(self):
        embedded = []
        self.scorer.embed = lambda texts: embedded.append(texts) or [[1.0, 0.0] for _ in texts]
        first, second, third = (self.profile(name, 2) for name in ("a", "b", "c"))
        with mock.patch.object(worker, "CACHE_EXAMPLES", 4):
            self.cached(embedded, [first, second, first, third])
            self.assertEqual(self.cached(embedded, [first, third]), [])
            self.assertEqual(self.cached(embedded, [second]), [["b 0", "b 1"]])

    def test_failed_request_leaves_nothing_in_the_cache(self):
        for bad in ([[1.0, 0.0], [0.0, 0.0]], [[1.0, 0.0]]):
            self.scorer.embed = lambda _, bad=bad: bad
            with self.assertRaises(ValueError):
                self.scorer.examples(self.profile("a", 2))
            self.assertEqual(len(self.scorer.example_vectors), 0)

    def test_only_new_examples_are_embedded(self):
        embedded = []
        self.scorer.embed = lambda texts: embedded.append(texts) or [[1.0, 0.0] for _ in texts]
        self.cached(embedded, [self.profile("a", 2)])
        self.assertEqual(self.cached(embedded, [self.profile("a", 3)]), [["a 2"]])

    @contextlib.contextmanager
    def running(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "worker.sock"
            process = multiprocessing.get_context("fork").Process(target=serve, args=(path, self.scorer))
            process.start()
            try:
                self.socket_score(path)
                yield path
            finally:
                process.kill()
                process.join(5)

    @unittest.skipUnless(os.name == "posix", "the worker's Unix socket server is POSIX-only")
    def test_slow_client_does_not_hold_up_the_next(self):
        with mock.patch.object(worker, "SOCKET_TIMEOUT", 0.5), self.running() as path:
            with socket.socket(socket.AF_UNIX) as slow:
                slow.connect(str(path))
                stop = threading.Event()

                def trickle():
                    # Each byte comes well within the timeout, but the request never ends.
                    with contextlib.suppress(OSError):
                        while not stop.wait(0.1):
                            slow.sendall(b" ")

                sender = threading.Thread(target=trickle)
                sender.start()
                try:
                    start = time.monotonic()
                    self.assertEqual(self.socket_score(path)["state"], "match")
                    self.assertLess(time.monotonic() - start, 2)
                finally:
                    stop.set()
                    sender.join()

    @unittest.skipUnless(os.name == "posix", "the worker's Unix socket server is POSIX-only")
    def test_request_in_pieces_and_oversized_request(self):
        with self.running() as path:
            line = json.dumps(self.request).encode() + b"\n"
            with socket.socket(socket.AF_UNIX) as conn:
                conn.connect(str(path))
                for piece in (line[:10], line[10:-1], line[-1:]):
                    conn.sendall(piece)
                    time.sleep(0.05)
                with conn.makefile("rb") as response:
                    self.assertEqual(json.loads(response.readline())["state"], "match")
            with socket.socket(socket.AF_UNIX) as conn:
                conn.connect(str(path))
                conn.sendall(b" " * (MAX_REQUEST + 1))
                with conn.makefile("rb") as response:
                    self.assertEqual(json.loads(response.readline())["state"], "unavailable")

    def socket_score(self, path):
        deadline = time.monotonic() + 3
        with socket.socket(socket.AF_UNIX) as conn:
            conn.settimeout(3)
            while True:
                try:
                    conn.connect(str(path))
                    break
                except (FileNotFoundError, ConnectionRefusedError):
                    if time.monotonic() >= deadline:
                        self.fail("the Unix socket did not become ready")
                    time.sleep(0.02)
            conn.sendall(json.dumps(self.request).encode() + b"\n")
            with conn.makefile("rb") as response:
                return json.loads(response.readline())


if __name__ == "__main__":
    unittest.main()
