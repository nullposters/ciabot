"""Run the local, CPU-only CIABot dossier embedding worker."""

import argparse
import json
import math
import os
import signal
import socketserver
import stat
import time
from array import array
from collections import OrderedDict
from pathlib import Path
from types import FrameType
from typing import Callable, Iterable, Sequence

VERSION = 1
MODEL = "sentence-transformers/all-MiniLM-L6-v2"
REPOSITORY = "Qdrant/all-MiniLM-L6-v2-onnx"
REVISION = "fc83219af08a8f2a16e89412860d980a6b6ed7d4"
MODEL_FILES = (
    "model.onnx",
    "config.json",
    "tokenizer.json",
    "tokenizer_config.json",
    "special_tokens_map.json",
    "vocab.txt",
)
MAX_REQUEST = 512 * 1024
MAX_TEXT = 16 * 1024
MAX_TOPICS = 64
MAX_EXAMPLES = 20
MAX_NAME = 160
MAX_EXAMPLE = 512
# How many examples to keep the vectors of, over all servers. Each takes 3 to 4 KB, so this is about
# 60 MB: room for hundreds of servers with a few topics each. One request has at most 1,280 examples.
CACHE_EXAMPLES = 16 * 1024
# For a whole request to arrive, and again for its reply to be taken: one client is served at a time.
SOCKET_TIMEOUT = 2.0

Embedding = Sequence[float]
Embed = Callable[[Sequence[str]], Iterable[Embedding]]
Examples = tuple[str, ...]


def unit(vector: Embedding) -> array:
    values = tuple(float(component) for component in vector)
    norm = math.sqrt(sum(component * component for component in values))
    if not values or not norm or not math.isfinite(norm):
        raise ValueError("invalid embedding")
    return array("d", (component / norm for component in values))


def reply(state: str, **fields: object) -> dict:
    return {"version": VERSION, "state": state, **fields}


def bounded_string(value: object, limit: int) -> bool:
    return isinstance(value, str) and bool(value.strip()) and len(value.encode("utf-8")) <= limit


class Scorer:
    def __init__(self, embed: Embed):
        self.embed = embed
        # Message vectors never enter this cache. Only configured example phrases are retained.
        self.example_vectors: OrderedDict[str, array] = OrderedDict()

    def examples(self, groups: Sequence[Examples]) -> dict[str, array]:
        phrases = dict.fromkeys(phrase for group in groups for phrase in group)
        missing = [phrase for phrase in phrases if phrase not in self.example_vectors]
        if missing:
            # All of them before any is kept: a bad vector would skip the limit below.
            new = {phrase: unit(vector) for phrase, vector in zip(missing, self.embed(missing), strict=True)}
            self.example_vectors.update(new)
        for phrase in phrases:
            self.example_vectors.move_to_end(phrase)
        vectors = {phrase: self.example_vectors[phrase] for phrase in phrases}
        while len(self.example_vectors) > CACHE_EXAMPLES:
            self.example_vectors.popitem(last=False)
        return vectors

    def score(self, request: object) -> dict:
        if not isinstance(request, dict) or type(request.get("version")) is not int or request["version"] != VERSION:
            return reply("unavailable")
        if request.get("operation") == "status":
            return reply("ready")
        if request.get("operation") == "analyze":
            return self.analyze(request)
        text = request.get("text")
        topics = request.get("topics")
        threshold = request.get("threshold")
        if not isinstance(text, str) or len(text.encode("utf-8")) > MAX_TEXT:
            return reply("unavailable")
        if not isinstance(topics, list) or len(topics) > MAX_TOPICS:
            return reply("unavailable")
        if type(threshold) not in (int, float) or not 0 <= threshold <= 1:
            return reply("unavailable")
        names = []
        groups = []
        for topic in topics:
            if not isinstance(topic, dict):
                return reply("unavailable")
            name = topic.get("name")
            phrases = topic.get("examples")
            if not bounded_string(name, MAX_NAME) or name in names:
                return reply("unavailable")
            if not isinstance(phrases, list) or not 1 <= len(phrases) <= MAX_EXAMPLES:
                return reply("unavailable")
            if not all(bounded_string(phrase, MAX_EXAMPLE) for phrase in phrases):
                return reply("unavailable")
            names.append(name)
            groups.append(tuple(phrases))
        if len(text.split()) < 2 or not groups:
            return reply("unscorable")

        vectors = self.examples(groups)
        (message,) = self.embed([text])
        message = unit(message)
        similarities = {
            phrase: sum(a * b for a, b in zip(message, vector, strict=True)) for phrase, vector in vectors.items()
        }
        scores = [max(similarities[phrase] for phrase in group) for group in groups]
        best = max(range(len(scores)), key=scores.__getitem__)
        score = max(-1.0, min(1.0, scores[best]))
        if score < threshold:
            return reply("no_match")
        return reply("match", topic=names[best], similarity=score)


    def analyze(self, request: dict) -> dict:
        text = request.get("text")
        topics = request.get("topics")
        keys = request.get("keys")
        if not bounded_string(text, MAX_TEXT):
            return reply("unavailable")
        if not isinstance(topics, list) or len(topics) > MAX_TOPICS:
            return reply("unavailable")
        if not isinstance(keys, list) or len(keys) > 1000:
            return reply("unavailable")
        if not all(bounded_string(key, MAX_TEXT) for key in keys):
            return reply("unavailable")
        groups = []
        for topic in topics:
            if not isinstance(topic, dict):
                return reply("unavailable")
            phrases = topic.get("examples")
            if not isinstance(phrases, list) or not 1 <= len(phrases) <= MAX_EXAMPLES:
                return reply("unavailable")
            if not all(bounded_string(phrase, MAX_EXAMPLE) for phrase in phrases):
                return reply("unavailable")
            groups.append(tuple(phrases))
        if len(text.split()) < 2:
            groups = []

        (message,) = self.embed([text])
        message = unit(message)

        def cosine(vector: Embedding) -> float:
            return max(-1.0, min(1.0, sum(a * b for a, b in zip(message, vector, strict=True))))

        rank = sorted(enumerate(self.embed(keys)), key=lambda item: -cosine(unit(item[1]))) if keys else []
        vectors = self.examples(groups) if groups else {}
        scores = [max(cosine(vectors[phrase]) for phrase in group) for group in groups]
        return reply("ready", scores=scores, rank=[index for index, _ in rank])


class Handler(socketserver.StreamRequestHandler):
    timeout = SOCKET_TIMEOUT

    def handle(self) -> None:
        try:
            line = self.read_line()
        except OSError:
            return
        result = reply("unavailable")
        if len(line) <= MAX_REQUEST and line.endswith(b"\n"):
            try:
                result = self.server.scorer.score(json.loads(line))
            except Exception:
                # Parsing and model errors can contain user text. Reply with a state only.
                pass
        try:
            self.wfile.write(json.dumps(result, allow_nan=False).encode("utf-8") + b"\n")
        except OSError:
            # Clients may time out while the model is processing a request.
            pass

    def read_line(self) -> bytes:
        """Read up to a newline, MAX_REQUEST + 1 bytes or the end, all within SOCKET_TIMEOUT."""
        deadline = time.monotonic() + SOCKET_TIMEOUT
        data = bytearray()
        while b"\n" not in data[-65536:] and len(data) <= MAX_REQUEST:
            # The socket's own timeout starts over with every read.
            left = deadline - time.monotonic()
            if left <= 0:
                raise TimeoutError
            self.connection.settimeout(left)
            chunk = self.connection.recv(min(65536, MAX_REQUEST + 1 - len(data)))
            if not chunk:
                break
            data += chunk
        self.connection.settimeout(SOCKET_TIMEOUT)
        line, newline, _ = data.partition(b"\n")
        return bytes(line + newline)


def serve(path: Path, scorer: Scorer) -> None:
    import fcntl

    class Server(socketserver.UnixStreamServer):
        request_queue_size = 4

    # The service manager provides a protected parent directory writable by the worker.
    # Hold a lock so a second worker cannot remove a live socket.
    with path.with_suffix(path.suffix + ".lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        try:
            old = path.lstat()
        except FileNotFoundError:
            pass
        else:
            if old.st_uid != os.geteuid() or not stat.S_ISSOCK(old.st_mode):
                raise ValueError("existing path is not a worker-owned socket")
            path.unlink()
        previous_umask = os.umask(0o177)
        try:
            server = Server(str(path), Handler)
            server.scorer = scorer
        finally:
            os.umask(previous_umask)
        try:
            with server:
                path.chmod(0o660)
                server.serve_forever()
        finally:
            path.unlink(missing_ok=True)


def load_model(directory: Path, threads: int) -> Embed:
    if not all((directory / name).is_file() for name in MODEL_FILES):
        raise ValueError("model files are missing; provision the model before starting")
    os.environ["HF_HUB_OFFLINE"] = "1"
    os.environ["OPENBLAS_NUM_THREADS"] = str(threads)
    os.environ["OMP_NUM_THREADS"] = str(threads)

    from fastembed import TextEmbedding

    model = TextEmbedding(
        model_name=MODEL,
        specific_model_path=str(directory.resolve()),
        local_files_only=True,
        providers=["CPUExecutionProvider"],
        threads=threads,
    )

    def embed(texts: Sequence[str]) -> Iterable[Embedding]:
        return model.embed(list(texts), batch_size=16)

    return embed


def provision(directory: Path) -> None:
    from huggingface_hub import snapshot_download

    snapshot_download(
        repo_id=REPOSITORY,
        revision=REVISION,
        allow_patterns=list(MODEL_FILES),
        local_dir=directory,
    )


def terminate(_signum: int, _frame: FrameType | None) -> None:
    raise KeyboardInterrupt


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    install = commands.add_parser("provision", help="download the pinned model")
    install.add_argument("--model-dir", type=Path, required=True)
    run = commands.add_parser("serve", help="start the offline Unix socket server")
    run.add_argument("--socket", type=Path, required=True)
    run.add_argument("--model-dir", type=Path, required=True)
    run.add_argument("--threads", type=int, default=1)
    args = parser.parse_args()
    if args.command == "provision":
        provision(args.model_dir)
        return
    if args.threads < 1:
        run.error("--threads must be positive")
    signal.signal(signal.SIGTERM, terminate)
    try:
        serve(args.socket, Scorer(load_model(args.model_dir, args.threads)))
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
