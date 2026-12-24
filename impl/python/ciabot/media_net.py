"""How the bot itself asks for anything for a video upload (media.py, media_sites.py): over https
alone, and only at public addresses. The address is checked as each connection is made, after the
name is resolved, so it holds for every redirect and whatever a name resolves to. No proxy is used,
whatever the environment says: one would do the resolving. The same rules as the Go bot's
(impl/go/internal/media/dial.go).
"""

from __future__ import annotations

import contextlib
import ipaddress
import socket
import ssl
from collections.abc import Iterable
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import aiohttp

IPAddress = ipaddress.IPv4Address | ipaddress.IPv6Address
IPNetwork = ipaddress.IPv4Network | ipaddress.IPv6Network


# The IPv4 ranges that aren't public (IANA's special-purpose registry, multicast and the reserved
# top), and the address a cloud gives its own services on every machine.
SPECIAL4: tuple[IPNetwork, ...] = tuple(
    map(
        ipaddress.ip_network,
        (
            "0.0.0.0/8",
            "10.0.0.0/8",
            "100.64.0.0/10",
            "127.0.0.0/8",
            "169.254.0.0/16",
            "172.16.0.0/12",
            "192.0.0.0/24",
            "192.0.2.0/24",
            "192.88.99.0/24",
            "192.168.0.0/16",
            "198.18.0.0/15",
            "198.51.100.0/24",
            "203.0.113.0/24",
            "224.0.0.0/4",
            "240.0.0.0/4",
            "168.63.129.16/32",
        ),
    )
)
# All of IPv6 that's handed out as public; SPECIAL6 are the parts of it that aren't. 2001::/23 and
# 2002::/16 hold the tunnels that wrap an IPv4 address.
GLOBAL6 = ipaddress.IPv6Network("2000::/3")
SPECIAL6: tuple[IPNetwork, ...] = tuple(
    map(ipaddress.ip_network, ("2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"))
)
# IPv4 as a host with IPv6 alone sees it: the last four bytes are the address.
NAT64 = ipaddress.IPv6Network("64:ff9b::/96")


def public(addr: IPAddress) -> bool:
    """addr is an address on the public internet."""
    if isinstance(addr, ipaddress.IPv6Address):
        if addr.scope_id:
            return False
        if addr.ipv4_mapped:
            addr = addr.ipv4_mapped
        elif addr in NAT64:
            addr = ipaddress.IPv4Address(addr.packed[12:])
    if isinstance(addr, ipaddress.IPv6Address):
        return addr in GLOBAL6 and not any(addr in n for n in SPECIAL6)
    return not any(addr in n for n in SPECIAL4)


def _hex4(word: str) -> ipaddress.IPv4Address:
    """An IPv4 address as /proc/net/route writes it: hex, in the machine's byte order."""
    return ipaddress.IPv4Address(int(word, 16).to_bytes(4, "little"))


def read_local_networks(proc: Path = Path("/proc/net")) -> tuple[IPNetwork, ...]:
    """The networks this machine is attached to, its own addresses included: with IPv6 those have
    public addresses too. Linux says so in /proc; empty when it doesn't."""
    nets: list[IPNetwork] = []
    with contextlib.suppress(OSError, ValueError):
        # Interface, destination, gateway, flags, ..., mask: a route without a gateway is a network
        # the machine is on.
        for line in (proc / "route").read_text().splitlines()[1:]:
            words = line.split()
            if len(words) >= 8 and not int(words[3], 16) & 0x2:
                mask = _hex4(words[7])
                if int(mask):
                    nets.append(ipaddress.ip_interface(f"{_hex4(words[1])}/{mask}").network)
    with contextlib.suppress(OSError, ValueError):
        # Address, interface index, prefix length, scope, flags, interface.
        for line in (proc / "if_inet6").read_text().splitlines():
            words = line.split()
            if len(words) >= 3 and (prefix := int(words[2], 16)):
                addr = ipaddress.IPv6Address(int(words[0], 16))
                nets.append(ipaddress.ip_interface(f"{addr}/{prefix}").network)
    return tuple(nets)


def allowed(host: str, local: Iterable[IPNetwork]) -> bool:
    """A connection to the address host may be made: it's public, and not on a network this machine
    is attached to."""
    try:
        addr = ipaddress.ip_address(host)
    except ValueError:
        return False
    if isinstance(addr, ipaddress.IPv6Address) and addr.ipv4_mapped:
        addr = addr.ipv4_mapped
    return public(addr) and not any(addr in n for n in local if n.version == addr.version)


class NotPublic(OSError):
    """The address a connection was going to be made to isn't public."""

    def __init__(self) -> None:
        super().__init__("not a public address")


class NotHTTPS(ValueError):
    """An address the bot was going to ask for isn't https."""

    def __init__(self, scheme: str) -> None:
        super().__init__(f"not an https address: {scheme or 'none'}")


@dataclass(frozen=True)
class Net:
    """Where the bot asks for things: https addresses at public addresses. Tests make one that also
    reaches their own server, which they trust."""

    public_only: bool = True
    tls: ssl.SSLContext | bool = True
    # The networks this machine is on; read once, when a Net is made.
    local: tuple[IPNetwork, ...] = field(default_factory=read_local_networks)

    def check(self, url: str) -> None:
        """NotHTTPS unless url is an https address: the first one asked for, and each redirect."""
        scheme = url.partition(":")[0] if ":" in url else ""
        if scheme.lower() != "https":
            raise NotHTTPS(scheme)

    def _socket(self, info: Any) -> socket.socket:
        """The socket for one of a name's addresses, refused when the address isn't public. aiohttp
        tries the next address, and fails once none is left."""
        family, kind, proto, _name, address = info
        if self.public_only and not allowed(address[0], self.local):
            raise NotPublic()
        return socket.socket(family, kind, proto)

    def session(self, **kwargs: Any) -> aiohttp.ClientSession:
        """A session that connects only where this Net allows, without a proxy or the environment's
        settings."""
        connector = aiohttp.TCPConnector(ssl=self.tls, socket_factory=self._socket)
        # aiohttp's default too: said here so that a new default can't turn a proxy on.
        return aiohttp.ClientSession(connector=connector, trust_env=False, **kwargs)  # pragma: no mutate
