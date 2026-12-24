"""Where the bot asks for a video's files (media_net.py), how they reach the tools (media.py's
Stream and Inputs), and the limits the tools run under (tool_limits.py), as the Go bot's
dial_test.go, source_test.go and limit_linux_test.go check them."""

from __future__ import annotations

import asyncio
import ipaddress
import os
import socket
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

import aiohttp
import pytest
from aiohttp import web

from ciabot import media, media_net, media_sites, tool_limits
from ciabot.media import Fetcher, Format, MediaError, NotMP4, TooBig, Tool, Tools, command_line, header_first
from ciabot.media_net import Net, allowed, public, read_local_networks
from ciabot.media_sites import LinkError
from tests.conftest import run
from tests.media_fakes import Server, box, local_net, mp4, serving

LINUX_CPYTHON = sys.platform == "linux" and sys.implementation.name == "cpython"


@pytest.mark.parametrize(
    "addr, want",
    [
        *[
            (a, True)
            for a in (
                *("8.8.8.8", "1.1.1.1", "172.15.255.255", "172.32.0.1", "100.63.255.255", "100.128.0.1"),
                *("223.255.255.255", "2606:4700::1111", "2a00:1450::1", "::ffff:8.8.8.8", "64:ff9b::8.8.8.8"),
            )
        ],
        *[
            (a, False)
            for a in (
                *("0.0.0.0", "0.1.2.3", "10.0.0.1", "100.64.0.1", "100.127.255.255", "127.0.0.1", "127.1.2.3"),
                *("169.254.169.254", "172.16.0.1", "172.31.255.255", "192.0.0.1", "192.0.2.1", "192.88.99.1"),
                *("192.168.1.1", "198.18.0.1", "198.19.255.255", "198.51.100.1", "203.0.113.1", "224.0.0.1"),
                *("239.255.255.255", "240.0.0.1", "255.255.255.255", "168.63.129.16"),
                *("::", "::1", "::127.0.0.1", "fe80::1", "fe80::1%eth0", "2606:4700::1111%eth0", "fc00::1"),
                *("fd00:ec2::254", "fec0::1", "ff02::1", "100::1", "2001:db8::1", "2001::1", "2001:10::1"),
                *("2002:7f00:1::", "2002:808:808::", "3fff::1", "5f00::1", "64:ff9b:1::1"),
                *("::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:169.254.169.254"),
                *("64:ff9b::127.0.0.1", "64:ff9b::10.0.0.1", "64:ff9b::a9fe:a9fe"),
            )
        ],
    ],
)
def test_public(addr, want):
    assert public(ipaddress.ip_address(addr)) is want


def test_allowed():
    for host in ("", "example.com", "8.8.8.8:443", "[::1]", "127.0.0.1", "::ffff:127.0.0.1"):
        assert not allowed(host, ())
    assert allowed("8.8.8.8", ()) and allowed("2606:4700::1", ())
    # A network this machine is on isn't the internet, though its addresses may be public ones.
    local = (ipaddress.ip_network("8.8.4.0/24"), ipaddress.ip_network("2606:4700::/64"))
    for host, ok in {
        "8.8.4.4": False,
        "8.8.4.200": False,
        "::ffff:8.8.4.200": False,
        "2606:4700::abcd": False,
        "8.8.8.8": True,
        "2606:4700:0:1::1": True,
    }.items():
        assert allowed(host, local) is ok, host


def route(*lines: str) -> str:
    return "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" + "".join(
        line.replace(" ", "\t") + "\n" for line in lines
    )


def test_read_local_networks(tmp_path):
    (tmp_path / "route").write_text(
        route(
            "eth0 0004A8C0 00000000 0001 0 0 0 00FFFFFF",  # a network, in no more fields than it takes
            "eth0 00000000 0104A8C0 0003 0 0 0 00000000 0 0 0",  # the default route, through a gateway
            "eth1 0000000A 00000000 0010 1 0 0 000000FF 0 0 0",  # flags in hex: no gateway
            "eth1 0001A8C0 0101A8C0 0013 0 0 0 00FFFFFF 0 0 0",  # a route through a gateway
            "eth2 0101A8AC 00000000 0001 0 0 0 0000FFFF 0 0 0",  # the address the machine has on it
            "eth3 0000A8C0 00000000 0001 0 0 0",  # no mask
        )
    )
    (tmp_path / "if_inet6").write_text(
        "26064700000000000000000000000001 02 40 00 80 eth0\n"
        "00000000000000000000000000000001 01 80\n"
        "fe800000000000000000000000000001 02 00 20 80 eth0\n"
    )
    assert [str(n) for n in read_local_networks(tmp_path)] == [
        "192.168.4.0/24",
        "10.0.0.0/8",
        "172.168.0.0/16",
        "2606:4700::/64",
        "::1/128",
    ]
    # A line that can't be read ends that file, and the other is still read.
    (tmp_path / "route").write_text(route("eth0 0004A8C0 00000000 zz 0 0 0 00FFFFFF"))
    (tmp_path / "if_inet6").write_text("00000000000000000000000000000001 01 80\nzz 01 80\n")
    assert [str(n) for n in read_local_networks(tmp_path)] == ["::1/128"]
    (tmp_path / "route").write_text(route("eth0 0004A8C0 00000000 0001 0 0 0 00FFFFFF"))
    (tmp_path / "if_inet6").write_text("zz 01 80\n")
    assert [str(n) for n in read_local_networks(tmp_path)] == ["192.168.4.0/24"]
    assert read_local_networks(tmp_path / "none") == ()


def test_sockets_only_for_allowed_addresses():
    tcp = (socket.AF_INET, socket.SOCK_STREAM, socket.IPPROTO_TCP, "", ("8.8.8.8", 443))
    with Net(local=())._socket(tcp) as sock:
        assert (sock.family, sock.type, sock.proto) == (socket.AF_INET, socket.SOCK_STREAM, socket.IPPROTO_TCP)
    with pytest.raises(media_net.NotPublic) as e:
        Net(local=(ipaddress.ip_network("8.8.8.0/24"),))._socket(tcp)
    assert str(e.value) == "not a public address"
    with pytest.raises(media_net.NotPublic):
        Net(local=())._socket((*tcp[:4], ("127.0.0.1", 443)))
    with Net(public_only=False, local=())._socket((*tcp[:4], ("127.0.0.1", 443))) as sock:
        assert sock.family == socket.AF_INET


def test_check():
    net = Net(local=())
    net.check("https://a.test/x")
    net.check("HTTPS://a.test/x")
    for url, scheme in (("http://a.test/x", "http"), ("ftp://a.test", "ftp"), ("/x", "none"), ("", "none")):
        with pytest.raises(media_net.NotHTTPS) as e:
            net.check(url)
        assert str(e.value) == f"not an https address: {scheme}"


@dataclass(frozen=True)
class Allowing(Net):
    """The bot's own rules, but for one port on this machine: a server that stands in for one on the
    internet."""

    port: int = 0

    def _socket(self, info):
        if info[4][1] == self.port:
            return socket.socket(info[0], info[1], info[2])
        return super()._socket(info)


def test_requests_only_go_to_public_addresses():
    async def go():
        srv = Server({"/v.mp4": mp4()})
        async with serving(srv):
            port = srv.url.rsplit(":", 1)[1]
            refused = [
                srv.url + "/v.mp4",
                f"https://localhost:{port}/v.mp4",  # known once it's resolved
                f"https://[::ffff:127.0.0.1]:{port}/v.mp4",
                f"https://0.0.0.0:{port}/v.mp4",
            ]
            tls = local_net().tls
            errors = {}
            for url in refused:
                f = Fetcher(Tools("yt-dlp"), net=Net(tls=tls, local=()))
                for name, call in (
                    ("download", f.download(Format(url=url), 1 << 20)),
                    ("stream", f._stream(Format(url=url))),
                ):
                    try:
                        await call
                        errors[url, name] = "no error"
                    except MediaError as e:
                        errors[url, name] = str(e)
                try:
                    await media_sites.location(url, Net(tls=tls, local=()))
                    errors[url, "location"] = "no error"
                except LinkError as e:
                    errors[url, "location"] = str(e)
            # The same after a redirect from somewhere allowed.
            other = Server({"/v.mp4": mp4()})
            async with serving(other):
                hop = Allowing(tls=tls, local=(), port=int(other.url.rsplit(":", 1)[1]))
                f = Fetcher(Tools("yt-dlp"), net=hop)
                for url in refused:
                    try:
                        await f.download(Format(url=f"{other.url}/redirect?to={url}"), 1 << 20)
                        errors[url, "redirect"] = "no error"
                    except MediaError as e:
                        errors[url, "redirect"] = str(e)
                # The server that stands in is reached: the rules don't refuse everything.
                assert await f.download(Format(url=other.url + "/v.mp4"), 1 << 20) == mp4()
            return srv, errors

    srv, errors = run(go())
    assert srv.paths == []
    for (url, name), error in errors.items():
        if name == "location":
            assert error == "share link: the request for where it leads failed", url
        else:
            assert error == "download: not a public address", (url, name, error)


def test_net_takes_no_proxy(monkeypatch):
    # A proxy would look the names up itself.
    monkeypatch.setenv("HTTPS_PROXY", "http://127.0.0.1:9")

    async def go():
        async with Net(local=()).session() as session:
            return session.trust_env

    assert run(go()) is False


# What reaches the tools


@pytest.mark.parametrize(
    "head, want",
    [
        (mp4(), True),
        (mp4(last=True), False),
        (box("ftyp", b"isom") + box("free", b"") + box("moov", b""), True),
        (box("ftyp", b"isom") + box("moof", b""), False),
        (box("ftyp", b"isom"), False),  # the head ends before either
        (box("ftyp", b"isom" * 100)[:40], False),  # in the middle of a box
        ((1).to_bytes(4, "big") + b"ftyp" + (16).to_bytes(8, "big") + box("moov", b""), True),
        ((1).to_bytes(4, "big") + b"ftyp" + (7).to_bytes(8, "big"), None),
        ((1).to_bytes(4, "big") + b"ftyp" + (16).to_bytes(8, "big"), False),  # a 64-bit size, and no more
        ((1).to_bytes(4, "big") + b"ftyp" + ((1 << 56) | 16).to_bytes(8, "big") + box("moov", b""), False),
        (box("ftyp", b"isom") + box("free", b""), False),  # the last box ends with the head
        ((4).to_bytes(4, "big") + b"ftyp" + bytes(8), None),
        (box("junk", b"") + box("moov", b""), None),
        (b"<html>not a video</html>", None),
        (b"", None),
        (b"\x00\x00\x00", None),
    ],
)
def test_header_first(head, want):
    assert header_first(head) is want


# A source's header and the start of its picture, more than the bot looks at for the header.
STALLED = mp4(size=media.SOURCE_HEAD + 1000)[: media.SOURCE_HEAD + 100]


class SourceServer(Server):
    """Serves /stall: a header, then nothing until release; /long without a length."""

    def __init__(self, files=None):
        super().__init__(files)
        self.release = asyncio.Event()

    async def handle(self, request: web.Request) -> web.StreamResponse:
        if request.path not in ("/stall", "/long"):
            return await super().handle(request)
        self.paths.append(request.path)
        resp = web.StreamResponse()
        resp.enable_chunked_encoding()
        await resp.prepare(request)
        if request.path == "/stall":
            await resp.write(STALLED)
            await self.release.wait()
        else:
            for _ in range(8):
                await resp.write(mp4() if not resp.output_length else bytes(1 << 10))
        await resp.write_eof()
        return resp


def fetcher_for(tmp_path, stall=media.SOURCE_STALL) -> Fetcher:
    return Fetcher(Tools("yt-dlp"), net=local_net(), temp_dir=str(tmp_path), stall=stall)


def test_a_source_that_stalls_ends(tmp_path):
    async def go():
        srv = SourceServer()
        async with serving(srv):
            stream = await fetcher_for(tmp_path, stall=0.05)._stream(Format(url=srv.url + "/stall"))
            try:
                assert await stream.header_first() is True
                got = b""
                while chunk := await stream.read(1 << 10):
                    got += chunk
                return got, stream.failed()
            finally:
                srv.release.set()
                await stream.close()

    got, failed = run(go())
    assert got == STALLED and str(failed) == "read the source: the source stalled"


def test_a_slow_tool_isnt_a_stalled_source(tmp_path):
    # The stall timer runs while the bot waits on the server, not while the tool takes its time.
    async def go():
        async with serving(Server({"/v.mp4": mp4()})) as srv:
            stream = await fetcher_for(tmp_path, stall=0.05)._stream(Format(url=srv.url + "/v.mp4"))
            try:
                first = await stream.read(10)
                await asyncio.sleep(0.2)
                rest = b""
                while chunk := await stream.read(1 << 10):
                    rest += chunk
                return first + rest, stream.failed()
            finally:
                await stream.close()

    assert run(go()) == (mp4(), None)


def test_a_source_whose_header_comes_last_is_spooled(tmp_path):
    async def go():
        srv = Server({"/v.mp4": mp4(last=True), "/a.mp4": mp4("mp4a")})
        async with serving(srv):
            f = fetcher_for(tmp_path)
            inputs = await f._open_inputs(Format(url=srv.url + "/v.mp4"), Format(url=srv.url + "/a.mp4"))
            try:
                files = {name: Path(name).read_bytes() for name in inputs.files}
                return inputs.video, inputs.audio, inputs.stream, files
            finally:
                await inputs.close()

    video, audio, stream, files = run(go())
    assert stream is None and len(files) == 2
    assert video[-2:] == ["-i", video[-1]] and video[:5] == ["-protocol_whitelist", "file", "-f", "mov", "-i"]
    assert files[video[-1]] == mp4(last=True) and files[audio[-1]] == mp4("mp4a")
    assert all(Path(name).name.startswith("ciabot-source-") for name in files)
    assert list(tmp_path.iterdir()) == []  # closing them removed them


def test_a_source_with_its_header_first_is_streamed(tmp_path):
    async def go():
        async with serving(Server({"/v.mp4": mp4()})) as srv:
            inputs = await fetcher_for(tmp_path)._open_inputs(Format(url=srv.url + "/v.mp4"), None)
            try:
                assert inputs.stream
                return inputs.video, inputs.audio, inputs.files, await inputs.stream.read(1 << 20)
            finally:
                await inputs.close()

    assert run(go()) == (["-protocol_whitelist", "pipe", "-f", "mov", "-i", "pipe:0"], None, [], mp4())


@pytest.mark.parametrize("path", ["/big.mp4", "/big.mp4?chunked=1"])
def test_spooling_stops_at_max_spool(tmp_path, monkeypatch, path):
    monkeypatch.setattr(media, "MAX_SPOOL", 1000)

    async def go():
        async with serving(Server({"/big.mp4": mp4(last=True, size=2000)})) as srv:
            with pytest.raises(TooBig):
                await fetcher_for(tmp_path)._open_inputs(Format(url=srv.url + path), None)

    run(go())
    assert list(tmp_path.iterdir()) == []


@pytest.mark.parametrize("data", [b"<html>a page</html>", b"", bytes(100)])
def test_a_source_that_isnt_an_mp4(tmp_path, data):
    async def go():
        srv = Server({"/v.mp4": data, "/a.mp4": data})
        async with serving(srv):
            f = fetcher_for(tmp_path)
            for audio in (None, Format(url=srv.url + "/a.mp4")):
                with pytest.raises(NotMP4):
                    await f._open_inputs(Format(url=srv.url + "/v.mp4"), audio)

    run(go())
    assert list(tmp_path.iterdir()) == []


# How the tools run


def memory_stream(data: bytes):
    from tests.media_fakes import _Answer, _Session

    return media.Stream(_Session(), _Answer(data), None)  # type: ignore[arg-type]


def test_a_tool_gets_its_stdin():
    data = os.urandom(300_000)  # more than a pipe holds
    assert run(media.run_command(Tool("cat", stdin=memory_stream(data)))) == data


def test_what_a_tool_started_ends_with_it():
    out = run(media.run_command(Tool("sh"), "-c", "sleep 30 >/dev/null 2>&1 & echo $!"))
    pid = int(out)
    for _ in range(50):
        try:
            state = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[0]
        except (FileNotFoundError, ProcessLookupError):
            return
        if state in ("Z", "X"):
            return
        run(asyncio.sleep(0.02))
    pytest.fail(f"the tool's child {pid} is still running")


def test_command_line(monkeypatch):
    plain = Tool("yt-dlp")
    assert command_line(plain, ("-J",)) == ["yt-dlp", "-J"]
    sh = Tool("sh", memory=1 << 20, network=True)
    if not LINUX_CPYTHON:
        assert command_line(sh, ("-c",)) == ["sh", "-c"]
        return
    path = __import__("shutil").which("sh")
    want = [sys.executable, "-I", "-S", str(media.LIMITER), str(1 << 20), "1", path, path, "-c"]
    assert command_line(sh, ("-c",)) == want
    assert command_line(Tool("sh", memory=5), ())[5] == "0"
    with pytest.raises(MediaError, match="^nothing-by-this-name: not found$"):
        command_line(Tool("/x/nothing-by-this-name", memory=5), ())
    # Elide's Python runs the tools as they are.
    monkeypatch.setattr(sys.implementation, "name", "graalpy")
    assert command_line(sh, ("-c",)) == ["sh", "-c"]


def test_the_limiter_ships_with_the_package():
    assert Path(tool_limits.__file__) == media.LIMITER and media.LIMITER.is_file()


limits = pytest.mark.skipif(not LINUX_CPYTHON, reason="the limits are set on Linux, with CPython")


def under_limits(memory: int, network: bool, code: str) -> subprocess.CompletedProcess[str]:
    tool = Tool(sys.executable, memory=memory, network=network)
    return subprocess.run(command_line(tool, ("-I", "-c", code)), capture_output=True, text=True, timeout=60)


@limits
def test_a_tool_gets_its_memory_and_no_core_dumps():
    code = (
        "import resource as r; print(r.getrlimit(r.RLIMIT_DATA)[0], r.getrlimit(r.RLIMIT_CORE)[0]);"
        "print(open('/proc/self/oom_score_adj').read().strip())"
    )
    done = under_limits(256 << 20, False, code)
    assert done.returncode == 0, done.stderr
    sizes, oom = done.stdout.split("\n")[:2]
    assert sizes.split() == [str(256 << 20), "0"] and oom == "1000"
    done = under_limits(64 << 20, False, "bytearray(200 << 20)")
    assert done.returncode != 0 and "MemoryError" in done.stderr
    assert under_limits(256 << 20, False, "bytearray(20 << 20)").returncode == 0


def landlock_network() -> bool:
    import ctypes

    libc = ctypes.CDLL(None, use_errno=True)
    libc.syscall.restype = ctypes.c_long
    return libc.syscall(444, None, ctypes.c_size_t(0), ctypes.c_uint32(1)) >= 4


@limits
@pytest.mark.skipif(LINUX_CPYTHON and not landlock_network(), reason="the kernel has no Landlock network rules")
def test_a_tool_connects_only_where_it_may():
    listener = socket.create_server(("127.0.0.1", 0))
    port = listener.getsockname()[1]
    try:
        code = f"import socket; socket.create_connection(('127.0.0.1', {port}), timeout=5).close(); print('reached')"
        for network in (False, True):
            done = under_limits(256 << 20, network, code)
            assert "PermissionError" in done.stderr and "reached" not in done.stdout, (network, done)
        # Without limits, the same code gets there.
        done = subprocess.run([sys.executable, "-I", "-c", code], capture_output=True, text=True, timeout=60)
        assert done.stdout.strip() == "reached", done.stderr
    finally:
        listener.close()


@limits
def test_the_limiter_says_what_went_wrong():
    limiter = [sys.executable, "-I", "-S", str(media.LIMITER)]
    done = subprocess.run([*limiter, "1"], capture_output=True, text=True, timeout=60)
    assert done.returncode == 2 and done.stderr.startswith("usage: ")
    done = subprocess.run([*limiter, "1000000", "0", "/x/none", "none"], capture_output=True, text=True, timeout=60)
    assert done.returncode == 126 and done.stderr.startswith("limits: ")
    done = subprocess.run([*limiter, "lots", "0", "/bin/true", "true"], capture_output=True, text=True, timeout=60)
    assert done.returncode == 126 and done.stderr.startswith("limits: ")


@pytest.mark.skipif(sys.platform != "linux", reason="Linux keeps a process from others in /proc")
def test_hide_process():
    code = (
        "import ctypes, sys; sys.path.insert(0, sys.argv[1]); from ciabot.tool_limits import hide_process;"
        "libc = ctypes.CDLL(None); before = libc.prctl(3, 0, 0, 0, 0); why = hide_process();"
        "print(before, repr(why), libc.prctl(3, 0, 0, 0, 0))"
    )
    root = str(Path(__file__).resolve().parents[1])
    done = subprocess.run([sys.executable, "-I", "-c", code, root], capture_output=True, text=True, timeout=60)
    assert done.stdout.split() == ["1", "''", "0"], done.stderr


# The stream's edges


class Body:
    """A file's body that gives at most most bytes a read, of data, or raises what errors holds for
    each read in turn; it records what each read asked for. block makes reads past data wait."""

    def __init__(self, data: bytes = b"", most: int = 1 << 20, errors=(), block: asyncio.Event | None = None):
        self.data, self.most, self.errors, self.block = data, most, list(errors), block
        self.asked: list[int] = []
        self.cancelled = False

    async def read(self, n: int) -> bytes:
        self.asked.append(n)
        if self.errors:
            raise self.errors.pop(0)
        if not self.data and self.block:
            try:
                await self.block.wait()
            except asyncio.CancelledError:
                self.cancelled = True
                raise
        out, self.data = self.data[: min(n, self.most)], self.data[min(n, self.most) :]
        return out


class Answer:
    def __init__(self, body: Body):
        self.content, self.content_length = body, None

    def release(self) -> None:
        pass


class Session:
    async def close(self) -> None:
        pass


def stream_of(body: Body, stall: float | None = None) -> media.Stream:
    return media.Stream(Session(), Answer(body), stall)  # type: ignore[arg-type]


def test_peek_asks_for_what_it_still_needs_and_no_more():
    body = Body(bytes(range(10)), most=4)
    stream = stream_of(body)
    assert run(stream.peek(10)) == bytes(range(10)) and body.asked == [10, 6, 2]
    # Then the stream gives it from the start, and asks for the rest.
    assert run(stream.read(3)) == bytes(range(3)) and run(stream.read(100)) == bytes(range(3, 10))
    assert run(stream.read(100)) == b"" and body.asked == [10, 6, 2, 100]


def test_the_first_failure_is_the_one_kept():
    body = Body(b"more", errors=[aiohttp.ClientPayloadError("first"), aiohttp.ClientPayloadError("second")])
    stream = stream_of(body)
    assert run(stream.read(10)) == b""
    assert str(stream.failed()) == "read the source: ClientPayloadError: first"
    # Once it failed, reading ends: nothing more is asked for.
    assert run(stream.read(10)) == b"" and body.asked == [10]
    assert run(stream.peek(10)) == b"" and str(stream.failed()) == "read the source: ClientPayloadError: first"


def test_a_closed_stream_reads_nothing_and_fails_no_more():
    body = Body(b"data", errors=[aiohttp.ClientPayloadError("late")])
    stream = stream_of(body)
    run(stream.close())
    assert run(stream.read(10)) == b"" and body.asked == []
    assert run(stream.peek(10)) == b"" and stream.failed() is None


def test_a_timeout_that_isnt_the_stall_is_said_as_one():
    stream = stream_of(Body(errors=[TimeoutError()]), stall=10)
    assert run(stream.read(10)) == b"" and str(stream.failed()) == "read the source: timed out"


def test_inputs_fail_with_their_stream():
    assert media.Inputs().failed() is None
    stream = stream_of(Body(errors=[ValueError("bad")]))
    inputs = media.Inputs(stream=stream)
    assert inputs.failed() is None
    run(stream.read(1))
    assert str(inputs.failed()) == "read the source: ValueError: bad"


def test_a_download_cut_short_fails(tmp_path):
    class Short(Server):
        async def handle(self, request):
            resp = web.StreamResponse(headers={"Content-Length": "1000"})
            await resp.prepare(request)
            await resp.write(b"x" * 100)
            assert request.transport
            request.transport.close()
            return resp

    async def go():
        async with serving(Short()) as srv:
            with pytest.raises(MediaError) as e:
                await fetcher_for(tmp_path).download(Format(url=srv.url + "/v.mp4"), 1 << 20)
        return str(e.value)

    error = run(go())
    assert error.startswith("download: read the source: ClientPayloadError: ") and "127.0.0.1" not in error


def test_a_stream_has_no_deadline_but_the_caller_s(tmp_path, monkeypatch):
    seen = []

    async def open_(self, fmt, timeout, stall):
        seen.append((timeout, stall))

    monkeypatch.setattr(Fetcher, "_open", open_)
    run(fetcher_for(tmp_path, stall=7)._stream(Format(url="https://a.test/v.mp4")))
    assert seen == [(aiohttp.ClientTimeout(total=None, sock_connect=10.0), 7)]


@pytest.mark.parametrize(
    "size, length, ok",
    [(1000, False, True), (1001, False, False), (1000, True, True), (1001, True, False)],
    ids=["the most, as it comes", "a byte more, as it comes", "the most, by its length", "a byte more, by its length"],
)
def test_spooling_takes_max_spool_and_no_more(tmp_path, monkeypatch, size, length, ok):
    monkeypatch.setattr(media, "MAX_SPOOL", 1000)
    monkeypatch.setattr(media, "READ_SIZE", 100)
    data = mp4(last=True, size=size)

    async def go():
        async with serving(Server({"/v.mp4": data})) as srv:
            url = srv.url + "/v.mp4" + ("" if length else "?chunked=1")
            inputs = media.Inputs()
            try:
                name = await fetcher_for(tmp_path)._spool(inputs, Format(url=url))
                return Path(name).read_bytes()
            except TooBig as e:
                return e
            finally:
                await inputs.close()

    got = run(go())
    if ok:
        assert got == data
    elif length:
        assert str(got) == "the video doesn't fit the upload limit: 1001 bytes"
    else:
        assert str(got) == "the video doesn't fit the upload limit: over 1000 bytes"
    assert list(tmp_path.iterdir()) == []


def test_the_fetcher_follows_short_links_on_its_own_net(tmp_path):
    class Short(Server):
        async def handle(self, request):
            raise web.HTTPFound("/reel/1000000000000001/")

    async def go():
        async with serving(Short()) as srv:
            return await fetcher_for(tmp_path).location(srv.url + "/share/r/x/")

    assert run(go()) == "/reel/1000000000000001/"


def test_feeding_ends_with_the_tool():
    # true reads nothing and exits; the source, still waiting for its server, is let go.
    body = Body(b"", block=asyncio.Event())
    assert run(asyncio.wait_for(media.run_command(Tool("true", stdin=stream_of(body))), 10)) == b""
    assert body.cancelled


def test_a_limit_of_one_byte_is_a_limit():
    assert media.limited(Tool("sh", memory=1)) is LINUX_CPYTHON
    assert not media.limited(Tool("sh"))
