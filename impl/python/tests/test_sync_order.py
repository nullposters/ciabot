"""Sync (spec 13): bots end up the same whatever order changes, sends and reads come in (#255).

Each bot's records are what the sync channel says, as far as it has read, with its own changes that
haven't come back yet on top. These tests run several bots, each with its own database, on one
channel, and a bot that only reads: every bot, the reader included, must end up with the same records,
and each message must count once."""

from __future__ import annotations

import copy
import json
import random

import pytest

from ciabot import data_file
from ciabot.dossiers import Activity, Totals
from ciabot.store import Store
from ciabot.sync import UNREAD_S, Sync

from .conftest import GUILD_ID, run
from .test_sync import NOW, TODAY, Wire, message_id

A, B, C = 123456789012345678, 223456789012345678, 323456789012345678
BOTS = (900, 901, 902)
READER = 903


class Net:
    """Bots sharing one sync channel. Each reads the channel in order, as far as it has got."""

    def __init__(self, tmp_path, n=2):
        self.wire = Wire()
        self.stores: list[Store] = []
        self.bots: list[Sync] = []
        self.read: list[int] = []
        for i, me in enumerate((*BOTS[:n], READER)):
            store = Store(tmp_path / f"{i}.db")
            store.ensure_guild(GUILD_ID)
            peers = tuple(b for b in (*BOTS[:n], READER) if b != me)
            self.stores.append(store)
            self.bots.append(Sync(store, GUILD_ID, me, peers, self.wire.sender(me)))
            self.read.append(0)
        self.now = NOW
        self.counted = 0

    def flush(self, i):
        return run(self.bots[i].flush(self.now))

    def deliver(self, i, upto=None):
        """Bot i reads the channel's next messages, up to message upto (by index) or all of them."""
        bot, end = self.bots[i], len(self.wire.sent) if upto is None else upto
        while self.read[i] < end:
            sent, author, _, body = self.wire.sent[self.read[i]]
            self.read[i] += 1
            if bot.accepts(author):
                bot.apply(sent, bot.read(body), self.now)

    def settle(self):
        """Every bot sends what's waiting and reads everything."""
        for _ in range(3):
            for i in range(len(self.bots)):
                self.flush(i)
            for i in range(len(self.bots)):
                self.deliver(i)
        assert not any(bot.pending for bot in self.bots)

    def count(self, i, tally="js", user=A, again=False):
        """Bot i counts a new message (only one bot acts on each, spec 13.6), or the last one again,
        into another tally."""
        self.counted += not again
        store = self.stores[i]
        return store.count(
            store.tally(GUILD_ID, tally), user, now=self.now, message_id=message_id(NOW - 60, self.counted)
        )

    def record(self, i, user=A):
        """Bot i records a new message for someone's dossier."""
        self.counted += 1
        self.stores[i].record(GUILD_ID, user, TODAY, Activity(5, 500), message_id=message_id(NOW - 60, self.counted))

    def records(self, i):
        store = self.stores[i]
        return {
            "settings": store.guild(GUILD_ID).bypass_prefix,
            "tallies": {t.name: store.tally_counts(GUILD_ID, t.name) for t in store.tallies(GUILD_ID)},
            "people": {
                u: {d: t.as_dict() for d, t in store.dossier_days(GUILD_ID, u).items()}
                for u in (A, B, C)
                if store.enlisted_at(GUILD_ID, u) is not None
            },
            "raads": {u: store.raads(GUILD_ID, u) for u in (A, B, C)},
        }

    def assert_same(self):
        first = self.records(0)
        for i in range(1, len(self.bots)):
            assert self.records(i) == first, f"bot {i} differs from bot 0"
        return first

    def close(self):
        for store in self.stores:
            store.close()


@pytest.fixture
def net(tmp_path):
    n = Net(tmp_path)
    yield n
    n.close()


def js(net, i=0):
    return [(user, count) for user, count, _ in net.stores[i].tally_counts(GUILD_ID, "js")]


# The orderings in #255


def test_a_message_counted_right_after_a_reset_counts_once(net):
    net.count(0)
    net.settle()
    net.stores[0].reset_tally(GUILD_ID, "js")
    net.count(0)  # before the reset goes out
    net.settle()
    net.assert_same()
    assert js(net) == [(A, 1)]


def test_a_reset_read_late_doesnt_wipe_a_newer_count(net):
    net.count(0)
    net.settle()
    net.stores[1].reset_tally(GUILD_ID, "js")
    net.flush(1)
    net.count(0)  # before bot 0 reads the reset
    net.deliver(0)
    assert js(net) == [(A, 1)]  # its own count, on top of the reset
    net.settle()
    net.assert_same()
    assert js(net) == [(A, 1)]


def test_a_data_import_then_a_counted_message(net):
    net.count(0, user=B)
    net.settle()
    imported = data_file.load(
        b'{"ciabot_data": 1, "tallies": [{"name": "js", "counts": [{"user": "%d", "count": 5, "last": 1}]}]}' % A,
        today=TODAY,
    )
    data_file.apply(net.stores[0], GUILD_ID, imported)
    net.count(0)
    net.settle()
    net.assert_same()
    assert js(net) == [(A, 6)]  # the import replaced the tally's counts, B's included


def test_an_import_read_late_doesnt_wipe_a_newer_count(net):
    imported = data_file.load(
        b'{"ciabot_data": 1, "tallies": [{"name": "js", "counts": [{"user": "%d", "count": 5, "last": 1}]}]}' % B,
        today=TODAY,
    )
    data_file.apply(net.stores[1], GUILD_ID, imported)
    net.flush(1)
    net.count(0)
    net.deliver(0)
    net.settle()
    net.assert_same()
    assert sorted(js(net)) == [(A, 1), (B, 5)]


def messages(net, i=0, user=A):
    """How many messages someone's dossier has today."""
    return net.stores[i].dossier_days(GUILD_ID, user)[TODAY].messages


def counts_import(user, count):
    counts = [{"user": str(user), "count": count, "last": 1}]
    return json.dumps({"ciabot_data": 1, "tallies": [{"name": "js", "counts": counts}]}).encode()


def dossier_import(user, count):
    totals = Totals()
    for _ in range(count):
        totals.add(Activity(5, 500))
    file = {"user": str(user), "enlisted": NOW - 86400, "days": [{"day": TODAY, "totals": totals.as_dict()}]}
    return data_file.load(json.dumps({"ciabot_data": 1, "dossiers": [file]}).encode(), today=TODAY)


def test_a_message_recorded_right_after_a_dossier_import_counts_once(net):
    data_file.apply(net.stores[0], GUILD_ID, dossier_import(A, 10))
    net.record(0)  # before the import goes out
    net.settle()
    net.assert_same()
    assert messages(net) == 11


def test_a_dossier_import_read_late_doesnt_wipe_a_newer_record(net):
    net.stores[0].enlist(GUILD_ID, A)
    net.settle()
    data_file.apply(net.stores[1], GUILD_ID, dossier_import(A, 10))
    net.flush(1)
    net.record(0)
    net.deliver(0)
    assert messages(net) == 11
    net.settle()
    net.assert_same()
    assert messages(net) == 11


def test_a_record_right_after_enlisting_reaches_every_bot(net):
    net.stores[0].enlist(GUILD_ID, A)
    net.record(0)
    net.settle()
    net.assert_same()
    assert messages(net) == 1


def test_a_file_deleted_elsewhere_isnt_brought_back(net):
    net.stores[0].enlist(GUILD_ID, A)
    net.settle()
    net.stores[1].forget(GUILD_ID, A)
    net.flush(1)
    net.record(0)
    net.deliver(0)
    net.settle()
    net.assert_same()
    assert net.stores[0].enlisted_at(GUILD_ID, A) is None


def days(net, i=0, user=A):
    return {day: totals.messages for day, totals in net.stores[i].dossier_days(GUILD_ID, user).items()}


# Another bot's counts and records, read while this bot's own value for them is out


def test_a_count_read_after_own_reset_went_out_stays_out(net):
    net.count(1)
    net.flush(1)
    net.stores[0].reset_tally(GUILD_ID, "js")
    net.flush(0)  # without bot 1's count: the others count it, then reset
    net.deliver(0, len(net.wire.sent) - 1)  # bot 1's count, before its own reset comes back
    assert js(net) == [] and net.stores[0].seen(GUILD_ID, "count", "js", message_id(NOW - 60, 1))
    net.settle()
    net.assert_same()
    assert js(net) == []


def test_a_count_read_before_own_reset_goes_out_goes_out_in_it(net):
    net.count(1)
    net.flush(1)
    net.stores[0].reset_tally(GUILD_ID, "js")
    net.deliver(0)  # before the reset is sent: it goes out with this count
    assert js(net) == [(A, 1)]
    net.settle()
    net.assert_same()
    assert js(net) == [(A, 1)]


def test_a_record_read_after_own_dossier_import_went_out_stays_out(net):
    net.stores[0].enlist(GUILD_ID, A)
    net.settle()
    net.record(1)
    net.flush(1)
    data_file.apply(net.stores[0], GUILD_ID, dossier_import(A, 10))
    net.flush(0)
    net.deliver(0, len(net.wire.sent) - 1)
    assert messages(net) == 10 and net.stores[0].seen(GUILD_ID, "record", "", message_id(NOW - 60, 1))
    net.settle()
    net.assert_same()
    assert messages(net) == 10


def test_a_record_read_before_own_dossier_import_goes_out_goes_out_in_it(net):
    net.stores[0].enlist(GUILD_ID, A)
    net.settle()
    net.record(1)
    net.flush(1)
    data_file.apply(net.stores[0], GUILD_ID, dossier_import(A, 10))
    net.deliver(0)
    assert messages(net) == 11
    net.settle()
    net.assert_same()
    assert messages(net) == 11


def test_a_record_read_while_own_enlisting_is_out_counts_where_the_channel_has_a_file(net):
    net.stores[1].enlist(GUILD_ID, A)
    net.flush(1)
    net.record(1)
    net.flush(1)
    net.stores[0].enlist(GUILD_ID, A)  # before it reads bot 1's: its enlisting keeps the days
    net.deliver(0)
    assert days(net) == {TODAY: 1}
    net.settle()
    net.assert_same()
    assert days(net) == {TODAY: 1}


def test_a_record_read_while_own_enlisting_is_out_stays_out_where_the_channel_has_no_file(tmp_path):
    net = Net(tmp_path, 3)
    try:
        net.stores[0].enlist(GUILD_ID, A)
        net.settle()
        net.stores[1].forget(GUILD_ID, A)
        net.flush(1)
        net.record(2)  # before bot 2 reads the deletion: the others have no file for it
        net.flush(2)
        net.deliver(0, len(net.wire.sent) - 1)
        net.stores[0].enlist(GUILD_ID, A)
        net.deliver(0)
        assert days(net) == {}
        net.settle()
        net.assert_same()
        assert days(net) == {}
    finally:
        net.close()


def test_a_record_read_after_own_deletion_came_back_counts_in_a_file_made_since(net):
    net.stores[0].enlist(GUILD_ID, A)
    net.settle()
    net.stores[0].forget(GUILD_ID, A)
    net.flush(0)
    net.stores[0].enlist(GUILD_ID, A)  # in a message of its own, after the deletion
    net.deliver(0)
    net.deliver(1)
    net.stores[1].enlist(GUILD_ID, A)
    net.flush(1)
    net.record(1)
    net.flush(1)
    net.deliver(0)
    assert days(net) == {TODAY: 1}
    net.settle()
    net.assert_same()
    assert days(net) == {TODAY: 1}


def test_a_record_read_while_own_enlisting_is_out_stays_out_after_a_deletion_elsewhere(tmp_path):
    net = Net(tmp_path, 3)
    try:
        net.stores[1].enlist(GUILD_ID, A)
        net.flush(1)
        net.deliver(2)
        net.stores[2].forget(GUILD_ID, A)
        net.flush(2)
        net.record(1)  # before bot 1 reads the deletion: the others have no file for it
        net.flush(1)
        net.stores[0].enlist(GUILD_ID, A)
        net.deliver(0)
        assert days(net) == {}
        net.settle()
        net.assert_same()
        assert days(net) == {}
    finally:
        net.close()


def test_a_record_read_while_own_deletion_is_out_stays_out(net):
    net.stores[0].enlist(GUILD_ID, A)
    net.settle()
    # Bot 1 deletes the file, makes it again and records, all before bot 0's deletion.
    net.stores[1].forget(GUILD_ID, A)
    net.flush(1)
    net.stores[1].enlist(GUILD_ID, A)
    net.flush(1)
    net.record(1)
    net.flush(1)
    net.stores[0].forget(GUILD_ID, A)
    net.flush(0)  # wipes bot 1's record on the others
    net.stores[0].enlist(GUILD_ID, A)
    net.deliver(0, len(net.wire.sent) - 1)  # bot 1's messages, before its own deletion
    assert days(net) == {}
    net.settle()
    net.assert_same()
    assert days(net) == {}


def test_days_read_while_own_deletion_is_out_stay_out(net):
    net.stores[0].enlist(GUILD_ID, A)
    net.settle()
    net.stores[1].forget(GUILD_ID, A)
    net.flush(1)
    data_file.apply(net.stores[1], GUILD_ID, dossier_import(A, 10))
    net.flush(1)
    net.stores[0].forget(GUILD_ID, A)
    net.flush(0)
    net.stores[0].enlist(GUILD_ID, A)
    net.deliver(0, len(net.wire.sent) - 1)
    assert days(net) == {}
    net.settle()
    net.assert_same()
    assert days(net) == {}


def test_own_counts_reset_since_arent_added_back_when_a_tally_comes_back(net):
    make_monoids(net, 0)
    net.settle()
    net.stores[1].delete_tally(GUILD_ID, "monoids")
    net.flush(1)
    set_prefix(net, 0, "##")  # its settings, with monoids, go out first
    net.count(0, "monoids")
    net.stores[0].reset_tally(GUILD_ID, "monoids")  # and its counts, without the message, after
    net.flush(0)
    net.deliver(0, len(net.wire.sent) - 2)  # bot 1's deletion, before its own messages come back
    assert monoids(net) == []
    net.settle()
    net.assert_same()
    assert monoids(net) == []


def test_a_push_read_late_puts_back_a_file_deleted_and_made_again_in_two_messages(net):
    net.stores[0].enlist(GUILD_ID, A)
    net.record(0)
    net.settle()
    net.stores[0].forget(GUILD_ID, A)
    net.count(0)  # its deletion and its enlisting go in separate messages
    net.stores[0].enlist(GUILD_ID, A)
    run(net.bots[1].push(net.now))  # with the record
    net.deliver(0)
    assert days(net) == {}
    net.settle()
    net.assert_same()
    assert days(net) == {}


# Someone's days as the channel has them, under this bot's own enlisting


def test_days_read_while_own_enlisting_is_out_are_kept(net):
    data_file.apply(net.stores[1], GUILD_ID, dossier_import(A, 10))
    net.flush(1)
    net.stores[0].enlist(GUILD_ID, A)
    enlisted = net.stores[0].enlisted_at(GUILD_ID, A)
    net.deliver(0)
    assert days(net) == {TODAY: 10} and net.stores[0].enlisted_at(GUILD_ID, A) == enlisted
    net.settle()
    net.assert_same()
    assert days(net) == {TODAY: 10} and net.stores[1].enlisted_at(GUILD_ID, A) == enlisted


def test_a_deletion_read_while_own_enlisting_is_out_clears_the_days(net):
    data_file.apply(net.stores[1], GUILD_ID, dossier_import(A, 10))
    net.flush(1)
    net.stores[1].forget(GUILD_ID, A)
    net.flush(1)
    net.stores[0].enlist(GUILD_ID, A)
    enlisted = net.stores[0].enlisted_at(GUILD_ID, A)
    net.deliver(0, len(net.wire.sent) - 1)
    assert days(net) == {TODAY: 10}
    net.deliver(0)
    assert days(net) == {} and net.stores[0].enlisted_at(GUILD_ID, A) == enlisted
    net.settle()
    net.assert_same()
    assert days(net) == {} and net.stores[1].enlisted_at(GUILD_ID, A) == enlisted


# A push read while this bot's own changes are out


def test_a_push_read_late_keeps_a_message_counted_into_two_tallies_in_both(net):
    make_monoids(net, 0)
    net.settle()
    net.count(0)
    net.count(0, "monoids", again=True)
    run(net.bots[1].push(net.now))
    net.deliver(0)
    assert js(net) == [(A, 1)] and monoids(net) == [(A, 1)]
    net.settle()
    net.assert_same()
    assert js(net) == [(A, 1)] and monoids(net) == [(A, 1)]


def test_a_push_read_late_puts_back_a_new_file_without_days_another_bot_recorded_before(tmp_path):
    net = Net(tmp_path, 3)
    try:
        net.stores[0].enlist(GUILD_ID, A)
        net.settle()
        net.stores[0].forget(GUILD_ID, A)
        net.flush(0)
        deleted = len(net.wire.sent)
        net.stores[0].enlist(GUILD_ID, A)  # in a message of its own, after the deletion
        net.deliver(0)
        net.deliver(2)
        net.stores[2].enlist(GUILD_ID, A)
        net.flush(2)
        net.record(2)
        net.flush(2)
        net.deliver(1, deleted)  # bot 1 sees the deletion, not bot 2's file
        net.stores[1].enlist(GUILD_ID, A)
        run(net.bots[1].push(net.now))  # without bot 2's record: it's gone everywhere
        net.deliver(0)
        assert days(net) == {}
        net.settle()
        net.assert_same()
        assert days(net) == {}
    finally:
        net.close()


def test_a_push_read_late_keeps_own_counts_and_their_messages_once(net):
    net.count(0)
    net.settle()
    data_file.apply(net.stores[0], GUILD_ID, data_file.load(counts_import(A, 5), today=TODAY))
    net.count(0)  # counted into the imported counts, which go out after it
    run(net.bots[1].push(net.now))
    net.deliver(0)
    assert js(net) == [(A, 6)]
    net.settle()
    net.assert_same()
    assert js(net) == [(A, 6)]


def test_a_push_read_late_keeps_own_days_and_their_messages_once(net):
    net.stores[0].enlist(GUILD_ID, A)
    net.settle()
    data_file.apply(net.stores[0], GUILD_ID, dossier_import(A, 10))
    net.record(0)
    run(net.bots[1].push(net.now))
    net.deliver(0)
    assert messages(net) == 11
    net.settle()
    net.assert_same()
    assert messages(net) == 11


def test_a_push_read_late_keeps_own_changes_after_one_it_cant_put_back(net, caplog):
    make_monoids(net, 0)
    net.settle()
    net.stores[0].reset_tally(GUILD_ID, "monoids")  # put back first, before its settings make monoids again
    set_prefix(net, 0, "##")
    net.stores[0].set_raads(GUILD_ID, A, 9)
    net.stores[1].delete_tally(GUILD_ID, "monoids")
    run(net.bots[1].push(net.now))
    net.deliver(0)  # the push, before its own changes go out
    assert net.stores[0].raads(GUILD_ID, A) == 9 and net.stores[0].tally(GUILD_ID, "monoids") is not None
    assert caplog.messages == [
        "Couldn't put back a change of this bot's after a push: this server has no tally monoids"
    ]
    net.settle()
    net.assert_same()
    assert net.assert_same()["raads"][A] == 9


def test_a_push_read_late_keeps_own_changes_after_a_deleted_tallys_counts(net):
    make_monoids(net, 0)
    net.settle()
    net.stores[0].delete_tally(GUILD_ID, "monoids")
    net.stores[0].set_raads(GUILD_ID, A, 9)
    run(net.bots[1].push(net.now))
    net.deliver(0)
    assert net.stores[0].raads(GUILD_ID, A) == 9
    net.settle()
    assert net.assert_same()["raads"][A] == 9


def test_counts_from_before_a_push_without_their_tally_stay_gone_when_it_is_made_again(tmp_path):
    net = Net(tmp_path, 3)
    try:
        make_monoids(net, 0)
        net.flush(0)
        net.deliver(0)
        net.deliver(1)  # bot 2 never sees monoids
        run(net.bots[2].push(net.now))
        net.stores[1].set_raads(GUILD_ID, A, 9)
        net.flush(1)
        net.count(0, "monoids")  # goes out after the push: the others don't count it
        net.flush(0)
        net.deliver(0, len(net.wire.sent) - 2)  # the push
        make_monoids(net, 0)
        net.deliver(0, len(net.wire.sent) - 1)  # and bot 1's message, before its own count comes back
        assert monoids(net) == []
        net.settle()
        net.assert_same()
        assert monoids(net) == []
    finally:
        net.close()


def test_a_record_read_after_a_push_with_the_file_counts_while_own_enlisting_is_out(net):
    net.stores[1].enlist(GUILD_ID, A)
    run(net.bots[1].push(net.now))
    net.record(1)
    net.flush(1)
    net.stores[0].enlist(GUILD_ID, A)  # before it reads the push
    net.deliver(0)
    assert days(net) == {TODAY: 1}
    net.settle()
    net.assert_same()
    assert days(net) == {TODAY: 1}


# Things set


def set_prefix(net, i, prefix):
    net.stores[i].update_guild(GUILD_ID, lambda s: setattr(s, "bypass_prefix", prefix))


def test_an_older_setting_read_late_doesnt_replace_a_newer_own_one(net):
    set_prefix(net, 1, "##")
    net.flush(1)
    set_prefix(net, 0, "!!")  # after bot 1's change went out
    net.deliver(0)
    assert net.stores[0].guild(GUILD_ID).bypass_prefix == "!!"
    net.settle()
    assert net.assert_same()["settings"] == "!!"


def test_a_value_changed_again_after_it_went_out_isnt_replaced_by_its_echo(net):
    net.stores[0].set_raads(GUILD_ID, A, 10)
    net.flush(0)
    net.stores[0].set_raads(GUILD_ID, A, 20)
    net.deliver(0)  # its own message with 10 comes back
    assert net.stores[0].raads(GUILD_ID, A) == 20
    net.settle()
    assert net.assert_same()["raads"][A] == 20


def test_a_push_read_late_keeps_this_bots_newer_changes(net):
    net.count(0)
    net.settle()
    net.stores[1].set_raads(GUILD_ID, B, 50)
    run(net.bots[1].push(net.now))
    net.count(0)  # before bot 0 reads the push
    net.stores[0].set_raads(GUILD_ID, A, 9)
    net.deliver(0)
    assert js(net) == [(A, 2)] and net.stores[0].raads(GUILD_ID, A) == 9
    net.settle()
    records = net.assert_same()
    assert js(net) == [(A, 2)] and records["raads"] == {A: 9, B: 50, C: None}


def test_a_message_that_never_comes_back_stops_holding_back_others(net, caplog):
    net.stores[0].set_raads(GUILD_ID, A, 10)
    net.flush(0)
    # Sent, but it never shows up in the channel: no bot reads it as a sync message.
    sent, _, text, body = net.wire.sent[-1]
    net.wire.sent[-1] = (sent, 999, text, body)
    net.stores[1].set_raads(GUILD_ID, A, 20)
    net.flush(1)
    net.deliver(0)
    assert net.stores[0].raads(GUILD_ID, A) == 10  # still waiting for its own
    net.now += UNREAD_S
    net.flush(0)
    assert not caplog.records  # not yet
    net.now += 1
    net.flush(0)  # gives up waiting
    assert caplog.messages == [
        f"Sync message {sent} of this bot's hasn't come back through the channel; "
        "if the bots differ, /cia-admin sync push makes them the same"
    ]
    net.stores[1].set_raads(GUILD_ID, A, 30)
    net.flush(1)
    net.deliver(0)
    assert net.stores[0].raads(GUILD_ID, A) == 30


def test_a_send_without_an_id_doesnt_hold_anything_back(tmp_path):
    store = Store(tmp_path / "x.db")
    store.ensure_guild(GUILD_ID)

    async def send(text, body):
        return None

    bot = Sync(store, GUILD_ID, 900, (901,), send)
    store.set_raads(GUILD_ID, A, 10)
    assert run(bot.flush(NOW))
    other = {"ciabot_sync": 1, "server": str(GUILD_ID), "events": [{"type": "raads", "user": str(A), "score": 20}]}
    bot.apply(message_id(NOW, 50), other, NOW)
    assert store.raads(GUILD_ID, A) == 20
    store.close()


# Tallies made and deleted


def make_monoids(net, i):
    tally = copy.deepcopy(net.stores[i].tally(GUILD_ID, "js"))
    tally.name = "monoids"
    net.stores[i].save_tally(tally, new=True)


def monoids(net, i=0):
    return [(user, count) for user, count, _ in net.stores[i].tally_counts(GUILD_ID, "monoids")]


def test_a_tally_deleted_and_made_again_before_it_goes_out_starts_at_none(net):
    make_monoids(net, 0)
    net.settle()
    net.count(1, "monoids")
    net.settle()
    net.stores[0].delete_tally(GUILD_ID, "monoids")
    make_monoids(net, 0)  # the settings that go out have it, as before
    net.settle()
    net.assert_same()
    assert monoids(net) == []


def test_a_deleted_tallys_counts_dont_hold_back_a_new_one_of_the_same_name(net):
    make_monoids(net, 0)
    net.count(0, "monoids")
    net.settle()
    net.stores[0].delete_tally(GUILD_ID, "monoids")  # its counts go out as nothing
    net.settle()
    make_monoids(net, 1)
    net.count(1, "monoids")
    net.settle()
    net.stores[1].reset_tally(GUILD_ID, "monoids")
    net.settle()
    net.assert_same()
    assert monoids(net) == []


def test_a_message_counted_into_a_tally_deleted_and_made_again_elsewhere_counts(net):
    make_monoids(net, 0)
    net.settle()
    net.stores[1].delete_tally(GUILD_ID, "monoids")
    net.flush(1)
    make_monoids(net, 1)
    net.flush(1)
    net.count(0, "monoids")  # goes out after: the others count it
    net.flush(0)
    net.deliver(0, len(net.wire.sent) - 1)
    assert monoids(net) == [(A, 1)]
    net.settle()
    net.assert_same()
    assert monoids(net) == [(A, 1)]


def test_another_bots_count_into_a_tally_counts_once_own_settings_bring_it_back(net):
    make_monoids(net, 0)
    net.settle()
    net.stores[1].delete_tally(GUILD_ID, "monoids")
    net.flush(1)
    set_prefix(net, 0, "##")  # its settings, with monoids, go out after the deletion
    net.flush(0)
    net.deliver(0)
    net.deliver(1)
    net.count(1, "monoids")
    net.flush(1)
    net.deliver(0)
    assert monoids(net) == [(A, 1)]
    net.settle()
    net.assert_same()
    assert monoids(net) == [(A, 1)]


def test_a_message_counted_after_own_settings_that_failed_to_send_survives_a_tally_deleted_elsewhere(net):
    make_monoids(net, 0)
    net.settle()
    net.stores[1].delete_tally(GUILD_ID, "monoids")
    net.flush(1)
    set_prefix(net, 0, "##")
    net.wire.fail = 1
    assert not net.flush(0)  # its settings wait to be sent again
    net.wire.fail = 0
    net.count(0, "monoids")
    net.deliver(0)
    assert monoids(net) == [(A, 1)]
    net.settle()
    net.assert_same()
    assert monoids(net) == [(A, 1)]


def test_a_tally_deleted_elsewhere_loses_its_counts_under_newer_own_settings(net):
    make_monoids(net, 0)
    net.count(0, "monoids")
    net.settle()
    net.stores[1].delete_tally(GUILD_ID, "monoids")
    net.flush(1)
    set_prefix(net, 0, "##")  # its settings, with monoids, go out after bot 1's
    net.deliver(0)
    assert monoids(net) == []
    net.settle()
    net.assert_same()
    assert monoids(net) == []


def test_a_message_counted_before_own_settings_is_lost_with_a_tally_deleted_elsewhere(net):
    make_monoids(net, 0)
    net.settle()
    net.stores[1].delete_tally(GUILD_ID, "monoids")
    net.flush(1)
    net.count(0, "monoids")  # goes out before its settings, when the others have no monoids
    set_prefix(net, 0, "##")
    net.deliver(0)
    net.settle()
    net.assert_same()
    assert monoids(net) == []


def test_a_message_counted_before_own_settings_is_lost_with_a_tally_a_push_left_out(net):
    make_monoids(net, 0)
    net.settle()
    net.stores[1].delete_tally(GUILD_ID, "monoids")
    run(net.bots[1].push(net.now))
    net.count(0, "monoids")  # goes out before its settings, when the others have no monoids
    set_prefix(net, 0, "##")
    net.deliver(0)
    net.settle()
    net.assert_same()
    assert monoids(net) == []


def test_counts_from_before_a_tally_was_deleted_elsewhere_stay_gone_when_made_again(net):
    make_monoids(net, 0)
    net.settle()
    net.stores[1].delete_tally(GUILD_ID, "monoids")
    net.flush(1)
    net.stores[1].set_raads(GUILD_ID, A, 10)
    net.flush(1)
    net.count(0, "monoids")  # goes out after the deletion: the others don't count it
    net.flush(0)
    net.deliver(0, len(net.wire.sent) - 2)  # reads the deletion
    make_monoids(net, 0)
    net.deliver(0, len(net.wire.sent) - 1)  # and another message, before its own count comes back
    assert monoids(net) == []
    net.count(0, "monoids", B)
    net.settle()
    net.assert_same()
    assert monoids(net) == [(B, 1)]


def test_a_message_counted_after_own_settings_survives_a_tally_deleted_elsewhere(net):
    make_monoids(net, 0)
    net.settle()
    net.stores[1].delete_tally(GUILD_ID, "monoids")
    net.flush(1)
    set_prefix(net, 0, "##")
    net.count(0, "monoids")  # goes out after its settings, which make monoids again
    net.deliver(0)
    assert monoids(net) == [(A, 1)]
    net.settle()
    net.assert_same()
    assert monoids(net) == [(A, 1)]


# Random runs


@pytest.mark.parametrize("seed", range(40))
def test_random_runs_end_the_same(tmp_path, seed):
    """Bots change things, send and read in random orders, sends sometimes fail, and a reader only
    reads. Once everything is sent and read, every bot has the same records, and every counted
    message counts once on each."""
    rng = random.Random(seed)
    n = rng.choice((2, 3))
    net = Net(tmp_path, n)
    try:
        for _ in range(rng.randint(20, 60)):
            i = rng.randrange(n)
            action = rng.random()
            if action < 0.3:
                net.count(
                    i,
                    rng.choice(("js", "monoids")) if net.stores[i].tally(GUILD_ID, "monoids") else "js",
                    rng.choice((A, B)),
                )
            elif action < 0.4:
                net.stores[i].reset_tally(GUILD_ID, "js")
            elif action < 0.47:
                user = rng.choice((A, B))
                if net.stores[i].enlisted_at(GUILD_ID, user) is None:
                    net.stores[i].enlist(GUILD_ID, user)
                else:
                    net.record(i, user)
            elif action < 0.5:
                net.stores[i].forget(GUILD_ID, rng.choice((A, B)))
            elif action < 0.55:
                net.stores[i].set_raads(GUILD_ID, rng.choice((A, B)), rng.randint(0, 240))
            elif action < 0.6:
                set_prefix(net, i, rng.choice((">>", "##", "!!")))
            elif action < 0.63:
                raw = counts_import(rng.choice((A, B)), rng.randint(1, 9))
                data_file.apply(net.stores[i], GUILD_ID, data_file.load(raw, today=TODAY))
            elif action < 0.65:
                run(net.bots[i].push(net.now))
            elif action < 0.68:
                # Through one bot: two making and deleting the same tally at once is a known limit.
                store = net.stores[0]
                if store.tally(GUILD_ID, "monoids") is None:
                    tally = copy.deepcopy(store.tally(GUILD_ID, "js"))
                    tally.name = "monoids"
                    store.save_tally(tally, new=True)
                else:
                    store.delete_tally(GUILD_ID, "monoids")
            elif action < 0.8:
                net.wire.fail = int(rng.random() < 0.2)
                net.flush(i)
                net.wire.fail = 0
            else:
                j = rng.randrange(len(net.bots))
                net.deliver(j, rng.randint(net.read[j], len(net.wire.sent)))
        net.settle()
        net.assert_same()
    finally:
        net.close()
