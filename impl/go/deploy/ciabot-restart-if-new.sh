#!/bin/sh
# Brings ciabot.service onto the release ciabot-updater installed (a new one or a rollback):
#   - restarts it if it runs another release;
#   - starts it if it failed and the release was installed after its last start, so a fixed release
#     brings back a bot that a bad one took down.
# A bot stopped by hand stays stopped, and one that failed on the installed release stays failed. To
# keep a bot that already failed down, run "systemctl reset-failed ciabot": it then counts as stopped.
# Run by ciabot-restart.service, which ciabot-updater.service starts after every run. Install as
# /usr/local/libexec/ciabot-restart-if-new (see PULL-DEPLOY.md).
# Usage: ciabot-restart-if-new [updater state directory]
#
# Why not a .path unit on /var/lib/ciabot-updater/current: inotify follows that symlink to the old
# release's directory, and the updater swaps the link by renaming a new one over it, so the change
# is never seen.
set -eu
state=${1:-/var/lib/ciabot-updater}
prop() { systemctl show -p "$1" --value --timestamp=us+utc ciabot.service; }

# Canonical, as /proc/<pid>/exe is, in case /var/lib or the state directory is a symlink.
releases=$(readlink -f "$state/releases")/ || exit 0
want=$(readlink -f "$state/current/ciabot" || true)
[ -n "$want" ] && [ -x "$want" ] || exit 0

if [ "$(prop ActiveState)" = failed ]; then
    # Only for a bot that runs updater releases (pull-deploy.conf), never one installed by hand.
    case $(prop ExecStart) in *"path=$state/current/ciabot ;"*) ;; *) exit 0 ;; esac
    # A stop by hand that ran out of time counts as failed too, but nobody wants that bot back.
    [ "$(prop Result)" != timeout ] || exit 0
    # The updater makes the link anew for each switch, so its age says when the release came in. One
    # that is older than the bot's last start is the release that failed.
    started=$(prop ExecMainStartTimestamp)
    [ -n "$started" ] || exit 0
    [ -n "$(find "$state/current" -prune -newermt "$started")" ] || exit 0
    echo "bot failed before ${want#"$releases"} was installed: starting it"
    systemctl reset-failed ciabot.service # it may have used up its start limit
    exec systemctl start ciabot.service
fi

pid=$(prop MainPID)
# Not running (stopped on purpose, or between restarts, which start the installed release anyway).
[ "${pid:-0}" -gt 0 ] || exit 0
have=$(readlink /proc/"$pid"/exe || true)
case $have in "$releases"*) ;; *) exit 0 ;; esac
# A pruned release reads as ".../ciabot (deleted)", which also differs from want.
[ "$have" = "$want" ] && exit 0
echo "bot runs ${have#"$releases"}, installed is ${want#"$releases"}: restarting"
exec systemctl try-restart ciabot.service
