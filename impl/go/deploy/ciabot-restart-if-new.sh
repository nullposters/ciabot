#!/bin/sh
# Brings the bot onto the release ciabot-updater installed (a new one or a rollback):
#   - restarts it if it runs another release;
#   - starts it if it failed and the release was installed after its last start, so a fixed release
#     brings back a bot that a bad one took down.
# A bot stopped or disabled by hand stays down, and one that failed on the installed release stays
# failed. To keep a bot that already failed down, disable it or run "systemctl reset-failed" on it.
# Run by ciabot-restart.service, which ciabot-updater.service starts after every run. Install as
# /usr/local/libexec/ciabot-restart-if-new (see PULL-DEPLOY.md).
# Usage: ciabot-restart-if-new [unit...]      default: ciabot.service
#
# Why not a .path unit on /var/lib/ciabot-updater/current: inotify follows that symlink to the old
# release's directory, and the updater swaps the link by renaming a new one over it, so the change
# is never seen.
set -u
state=${CIABOT_UPDATER_STATE:-/var/lib/ciabot-updater}

prop() { systemctl show -p "$1" --value --timestamp=us+utc "$unit"; }

check() {
    if [ "$(prop LoadState)" = not-found ]; then
        echo "$unit: no such unit" >&2
        return 1
    fi
    if [ "$(prop ActiveState)" = failed ]; then
        # Only for a bot that runs updater releases (pull-deploy.conf), never one installed by hand.
        case $(prop ExecStart) in *"path=$state/current/ciabot ;"*) ;; *) return 0 ;; esac
        case $(prop UnitFileState) in disabled | masked*) return 0 ;; esac
        # A stop by hand that ran out of time counts as failed too, but nobody wants that bot back.
        [ "$(prop Result)" != timeout ] || return 0
        # The updater makes the link anew for each switch, so its age says when the release came in.
        # One that is older than the bot's last start is the release that failed.
        started=$(prop ExecMainStartTimestamp)
        [ -n "$started" ] || return 0
        [ -n "$(find "$state/current" -prune -newermt "$started")" ] || return 0
        echo "$unit failed before ${want#"$releases"} was installed: starting it"
        systemctl reset-failed "$unit" # it may have used up its start limit
        systemctl start "$unit"
        return
    fi

    pid=$(prop MainPID)
    # Not running (stopped on purpose, or between restarts, which start the installed release anyway).
    [ "${pid:-0}" -gt 0 ] || return 0
    have=$(readlink "/proc/$pid/exe")
    case $have in "$releases"*) ;; *) return 0 ;; esac
    # A pruned release reads as ".../ciabot (deleted)", which also differs from want.
    [ "$have" != "$want" ] || return 0
    echo "$unit runs ${have#"$releases"}, installed is ${want#"$releases"}: restarting"
    systemctl try-restart "$unit"
}

# Canonical, as /proc/<pid>/exe is, in case /var/lib or the state directory is a symlink.
releases=$(readlink -f "$state/releases")/
want=$(readlink -f "$state/current/ciabot")
[ -n "$want" ] && [ -x "$want" ] || exit 0

[ $# -gt 0 ] || set -- ciabot.service
failed=0
for unit in "$@"; do
    check || failed=1 # and go on with the next bot
done
exit $failed
