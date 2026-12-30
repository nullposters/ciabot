"""Importing a message's custom emojis and stickers into the server (spec 6.3): what a message
offers, the names they get, reading a message link, and adding them."""

from __future__ import annotations

import contextlib
import io
import logging
import re
from collections.abc import Awaitable, Callable, Iterable
from dataclasses import dataclass

import discord

logger = logging.getLogger(__name__)

# A custom emoji as a message's text has it: <:name:id>, or <a:name:id> when it's animated.
EMOJI = re.compile(r"<(a?):([A-Za-z0-9_]{2,32}):([0-9]{15,21})>")
EMOJI_NAME = re.compile(r"[A-Za-z0-9_]{2,32}")
LINK = re.compile(
    r"https?://(?:(?:ptb|canary)\.)?discord(?:app)?\.com/channels/([0-9]+)/([0-9]+)/([0-9]+)", re.IGNORECASE
)
MAX_OFFERED = 25  # what a select menu holds
MAX_EMOJI_NAME = 32
MAX_STICKER_NAME = 30
MAX_EMOJI_BYTES = 256 * 1024
MAX_STICKER_BYTES = 512 * 1024
# The sizes an emoji too big to upload is asked for again at, in pixels.
SMALLER = (128, 96, 64, 48)
PICK_TIMEOUT = 600
# Discord's error codes: no room for more emojis, or stickers; a file too big, or one it couldn't
# shrink enough.
NO_ROOM_EMOJIS = 30008
NO_ROOM_STICKERS = 30039
TOO_BIG = (50045, 50138)


class Refused(Exception):
    """An import that can't go ahead; the message says why, for the mod."""


@dataclass(frozen=True)
class Item:
    """A custom emoji or a sticker a message offers."""

    kind: str  # "emoji" or "sticker"
    id: int
    name: str
    animated: bool = False

    def label(self) -> str:
        """How the mod is shown it: an emoji by its name between colons, a sticker by its name."""
        if self.kind == "emoji":
            return f"`:{self.name}:`" + (" (animated)" if self.animated else "")
        return f"the sticker **{self.name}**"


@dataclass(frozen=True)
class Offer:
    items: list[Item]
    already: int  # left out: the server has them
    more: int  # left out: past the first MAX_OFFERED


def emojis_in(text: str) -> list[Item]:
    """The custom emojis written in text, in order."""
    return [Item("emoji", int(m[3]), m[2], m[1] == "a") for m in EMOJI.finditer(text)]


def offer(
    text: str, reactions: Iterable[Item], stickers: Iterable[Item], own_emojis: set[int], own_stickers: set[int]
) -> Offer:
    """What a message offers: its text's custom emojis, then its reactions', then its stickers, each
    once by ID where it's first found, without the server's own and at most MAX_OFFERED of them."""
    seen: set[tuple[str, int]] = set()
    items: list[Item] = []
    already = 0
    for item in (*emojis_in(text), *reactions, *stickers):
        key = (item.kind, item.id)
        if key in seen:
            continue
        seen.add(key)
        if item.id in (own_emojis if item.kind == "emoji" else own_stickers):
            already += 1
        else:
            items.append(item)
    return Offer(items[:MAX_OFFERED], already, max(0, len(items) - MAX_OFFERED))


def free_names(wanted: Iterable[str], taken: Iterable[str], longest: int) -> list[str]:
    """The names wanted ones get: as they are when free, else with the first _2, _3, … that is,
    cut to fit longest. Names are compared without case, and each one given is taken from then on."""
    used = {name.lower() for name in taken}
    out = []
    for name in wanted:
        chosen, n = name, 2
        while chosen.lower() in used:
            suffix = f"_{n}"
            chosen = name[: longest - len(suffix)] + suffix
            n += 1
        used.add(chosen.lower())
        out.append(chosen)
    return out


def typed_name(kind: str, typed: str) -> str | None:
    """A name a mod typed for an emoji or a sticker, trimmed, or None when it can't be one."""
    name = typed.strip()
    if kind == "emoji":
        return name if EMOJI_NAME.fullmatch(name) else None
    return name if 2 <= len(name) <= MAX_STICKER_NAME else None


def read_link(link: str) -> tuple[int, int, int] | None:
    """The server, channel and message IDs of a message link, or None when it isn't one."""
    link = link.strip()
    if link.startswith("<") and link.endswith(">"):
        link = link[1:-1]
    m = LINK.fullmatch(link)
    return (int(m[1]), int(m[2]), int(m[3])) if m else None


def message_offer(message: discord.Message, guild: discord.Guild) -> Offer:
    """What message offers to guild."""
    reactions = [
        Item("emoji", r.emoji.id, r.emoji.name or "emoji", r.emoji.animated)
        for r in message.reactions
        if not isinstance(r.emoji, str) and r.emoji.id
    ]
    stickers = [Item("sticker", s.id, s.name) for s in message.stickers]
    return offer(
        message.content,
        reactions,
        stickers,
        {e.id for e in guild.emojis},
        {s.id for s in guild.stickers},
    )


def can_import(guild: discord.Guild) -> bool:
    """The bot may add emojis and stickers to guild."""
    perms = guild.me.guild_permissions
    return perms.create_expressions or perms.manage_expressions


def names_for(items: list[Item], guild: discord.Guild, name: str | None = None) -> list[str]:
    """The name each item is added under (spec 6.3); name replaces the first's."""
    wanted = [i.name for i in items]
    if name is not None:
        wanted[0] = name
    given: dict[int, str] = {}
    kinds = (("emoji", guild.emojis, MAX_EMOJI_NAME), ("sticker", guild.stickers, MAX_STICKER_NAME))
    for kind, taken, longest in kinds:
        mine = [n for n, i in enumerate(items) if i.kind == kind]
        names = free_names([wanted[n] for n in mine], [t.name for t in taken], longest)
        given.update({n: names[k] for k, n in enumerate(mine)})
    return [given[n] for n in range(len(items))]


async def emoji_image(get: Callable[[str], Awaitable[bytes]], item: Item) -> bytes | None:
    """An emoji's image from Discord's CDN, asked for smaller while it's too big to upload; None
    when no size fits."""
    url = f"https://cdn.discordapp.com/emojis/{item.id}.{'gif' if item.animated else 'png'}"
    for address in (url, *(f"{url}?size={size}" for size in SMALLER)):
        data = await get(address)
        if len(data) <= MAX_EMOJI_BYTES:
            return data
    return None


def refusal(e: discord.HTTPException, item: Item) -> str:
    """Why Discord didn't add item, for the reply."""
    if isinstance(e, discord.Forbidden):
        return "I'm missing the Create Expressions permission"
    if e.code == NO_ROOM_EMOJIS:
        return f"the server has no room left for {'animated ' if item.animated else ''}emojis"
    if e.code == NO_ROOM_STICKERS:
        return "the server has no room left for stickers"
    if e.code in TOO_BIG:
        return "it's too big"
    logger.warning("Discord refused to add %s %s: %s", item.kind, item.id, e)
    return "Discord refused it"


async def add(client: discord.Client, guild: discord.Guild, item: Item, name: str, reason: str) -> str:
    """Adds item to guild under name, and returns the reply's line for it."""
    try:
        if item.kind == "emoji":
            image = await emoji_image(client.http.get_from_cdn, item)
            if image is None:
                return f"Couldn't add {item.label()}: it's too big, even made smaller."
            emoji = await guild.create_custom_emoji(name=name, image=image, reason=reason)
            return f"Added {emoji} as `:{name}:`."
        sticker = await client.fetch_sticker(item.id)
        if sticker.format is discord.StickerFormatType.lottie:
            return f"Couldn't add {item.label()}: it's a Lottie sticker, which only Discord makes."
        data = await sticker.read()
        if len(data) > MAX_STICKER_BYTES:
            return f"Couldn't add {item.label()}: it's too big."
        # Discord takes at most 200 characters of tags.
        tags = (sticker.emoji if isinstance(sticker, discord.GuildSticker) else ",".join(sticker.tags))[:200]
        description = sticker.description if 2 <= len(sticker.description or "") <= 100 else ""
        suffix = "gif" if sticker.format is discord.StickerFormatType.gif else "png"
        await guild.create_sticker(
            name=name,
            description=description,
            emoji=tags or name,
            file=discord.File(io.BytesIO(data), filename=f"sticker.{suffix}"),
            reason=reason,
        )
        return f"Added the sticker **{name}**."
    except discord.NotFound:
        return f"Couldn't add {item.label()}: Discord doesn't have it any more."
    except discord.HTTPException as e:
        return f"Couldn't add {item.label()}: {refusal(e, item)}."


async def add_all(
    client: discord.Client, guild: discord.Guild, items: list[Item], names: list[str], reason: str
) -> list[str]:
    return [await add(client, guild, item, names[n], reason) for n, item in enumerate(items)]


def notes(o: Offer) -> list[str]:
    """What the reply says of what wasn't offered."""
    out = []
    if o.already:
        out.append(f"{o.already} {'was' if o.already == 1 else 'were'} already in this server.")
    if o.more:
        out.append(f"There {'was' if o.more == 1 else 'were'} {o.more} more: import again for those.")
    return out


class PickView(discord.ui.View):
    """The list of what a message offers, with Import and Cancel."""

    def __init__(self, o: Offer, run: Callable[[list[Item]], Awaitable[str]], asked: discord.Interaction):
        super().__init__(timeout=PICK_TIMEOUT)
        self.offer, self.run, self.asked = o, run, asked
        # Names are at most 32 characters, so labels fit Discord's 100.
        self.select: discord.ui.Select = discord.ui.Select(
            placeholder="Pick what to import",
            max_values=len(o.items),
            options=[
                discord.SelectOption(label=f"{i.name} ({'animated emoji' if i.animated else i.kind})", value=str(n))
                for n, i in enumerate(o.items)
            ],
        )
        self.select.callback = self.choose
        self.add_item(self.select)

    async def choose(self, interaction: discord.Interaction) -> None:
        # What's picked is read when Import is pressed; Discord only needs an answer now.
        await interaction.response.defer()

    @discord.ui.button(label="Import", style=discord.ButtonStyle.primary, row=1)
    async def confirm(self, interaction: discord.Interaction, button: discord.ui.Button) -> None:
        picked = [self.offer.items[int(v)] for v in self.select.values]
        if not picked:
            await interaction.response.send_message("Pick something to import first.", ephemeral=True)
            return
        self.stop()
        await interaction.response.edit_message(content="Importing…", view=None)
        await interaction.edit_original_response(content=await self.run(picked))

    @discord.ui.button(label="Cancel", style=discord.ButtonStyle.secondary, row=1)
    async def cancel(self, interaction: discord.Interaction, button: discord.ui.Button) -> None:
        self.stop()
        await interaction.response.edit_message(content="Nothing imported.", view=None)

    async def on_timeout(self) -> None:
        with contextlib.suppress(discord.HTTPException):
            await self.asked.edit_original_response(
                content=f"Nothing imported: nobody pressed Import within {PICK_TIMEOUT // 60} minutes.", view=None
            )
