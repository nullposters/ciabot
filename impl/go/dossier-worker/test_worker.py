import json
import multiprocessing
import os
import socket
import stat
import tempfile
import time
import unittest
from pathlib import Path

from worker import VERSION, Scorer, serve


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
        self.assertEqual(self.calls[-2:], [["weather forecast", "snack time", "summer rain"], ["more rain"]])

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
