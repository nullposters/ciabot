# CIABot dossier topic worker

The Go bot can send cleaned messages and configured topic examples to this separate CPU-only
process through a Unix domain socket. The worker runs `all-MiniLM-L6-v2` offline and returns at most
one topic per message. Only configured examples are cached. Message vectors and message text are
used for the request and are neither logged nor written to disk.

## Install on Linux

Use Python 3.10 or later on Linux amd64. From this directory, install the pinned FastEmbed version
and provision the model while the machine has network access. Provision always selects a pinned
[ONNX model revision](https://huggingface.co/Qdrant/all-MiniLM-L6-v2-onnx/tree/fc83219af08a8f2a16e89412860d980a6b6ed7d4).

```sh
python3 -m venv .venv
.venv/bin/python -m pip install -r requirements.txt
.venv/bin/python worker.py provision --model-dir "$PWD/model"
```

Give the worker read-only access to the provisioned model. For a local smoke test, create a private
runtime directory and start the worker:

```sh
runtime_dir=$(mktemp -d)
.venv/bin/python worker.py serve \
  --model-dir "$PWD/model" \
  --socket "$runtime_dir/dossier.sock"
```

The server uses one inference thread by default. The socket is mode `0660`, owned by the worker,
with a sibling lock file that prevents multiple worker processes from opening the same pathname.
In a managed service, give the bot group access to the socket and permission to traverse the runtime
directory. Keep the worker account as the only writer to the containing directory. Provision the
assets before starting the worker and restrict the worker to local Unix sockets at runtime.

## Wire format

One UTF-8, newline-delimited JSON request and response per connection. The Go client has a two-second
round-trip deadline. The worker handles a single request at a time with a short socket backlog. A request has two seconds
to arrive in full, however it is split up, so a slow client can't hold up the others for longer.

```json
{"version":1,"text":"we made dinner","topics":[{"name":"cooking","examples":["cooking dinner","baking bread"]}],"threshold":0.35}
```

The versioned reply always has a state. `match` includes `topic` and `similarity`. `no_match` means
the best example stayed below the cutoff. `unscorable` means the message is too short or no topics
are configured. `unavailable` also covers invalid requests and inference failures.

Topics are compared to their highest-scoring example. Tied topics use input order. A profile's
example vectors are prepared on the first request for that configuration and reused while cached.
The cache holds 16,384 example vectors (about 50 MB when full), enough for hundreds of servers with a
few topics each; past that, the profiles used longest ago are dropped. Allow for it in the worker's
memory limit.
The initial request after a worker restart or an example change can take longer than warm requests.

## Measure a synthetic workload

Save the socket path from above and run this from another shell with the worker running. The first
request is reported separately from the warm requests. Adjust the example count and repetition to
match the pilot. Inspect the worker process for peak RSS and the worker's service cgroup for peak
memory when validating a production unit.

```sh
python3 - /path/to/dossier.sock <<'PY'
import json
import socket
import statistics
import sys
import time

topics = [
    {"name": "cooking", "examples": ["baking bread", "we made dinner", "made pasta"]},
    {"name": "weather", "examples": ["thunderstorms", "rain forecast", "weather alert"]},
]
messages = ["we made dinner", "storm should pass soon", "fresh bread is out of the oven"]
elapsed = []
for message in messages * 20:
    request = {"version": 1, "text": message, "topics": topics, "threshold": 0.35}
    start = time.perf_counter()
    with socket.socket(socket.AF_UNIX) as connection:
        connection.settimeout(15)
        connection.connect(sys.argv[1])
        connection.sendall(json.dumps(request).encode() + b"\n")
        with connection.makefile("rb") as response:
            result = json.loads(response.readline())
        if result["state"] not in ("match", "no_match"):
            raise RuntimeError(result["state"])
    elapsed.append((time.perf_counter() - start) * 1000)
warm = sorted(elapsed[1:])
print(f"cold: {elapsed[0]:.1f} ms; warm p50: {statistics.median(warm):.1f} ms; "
      f"warm p95: {warm[int(.95 * (len(warm) - 1))]:.1f} ms")
PY
```

Run the isolated scoring tests with `python3 -B -m unittest -v` from this directory.

## Topic tallies and keyword redaction

Use a second worker process with a separate socket for `CIABOT_TOPIC_SOCKET`. It can read the
same provisioned model directory. The dossier process continues serving `CIABOT_DOSSIER_SOCKET`.
Each process loads its own model.

The same version-1 envelope accepts `"operation":"status"` to check readiness, and
`"operation":"analyze"` to return one best similarity per supplied topic and the indices of
candidate keywords in descending similarity order. Requests without an operation retain the
original dossier scoring behavior. Candidate keyword and message vectors are discarded after
every request.
