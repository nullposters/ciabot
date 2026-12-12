#!/bin/sh
# Restarts ciabot.service when the release it runs isn't the one ciabot-updater installed (a new
# release or a rollback). Run by ciabot-restart.service, which ciabot-updater.service starts after
# every run. Install as /usr/local/libexec/ciabot-restart-if-new (see PULL-DEPLOY.md).
#
# Why not a .path unit on /var/lib/ciabot-updater/current: inotify follows that symlink to the old
# release's directory, and the updater swaps the link by renaming a new one over it, so the change
# is never seen.
set -eu
# Canonical, as /proc/<pid>/exe is, in case /var/lib or the state directory is a symlink.
releases=$(readlink -f /var/lib/ciabot-updater/releases)/ || exit 0
pid=$(systemctl show -p MainPID --value ciabot.service)
# Not running (stopped on purpose, or between restarts): leave it alone.
[ "${pid:-0}" -gt 0 ] || exit 0
have=$(readlink /proc/"$pid"/exe || true)
want=$(readlink -f /var/lib/ciabot-updater/current/ciabot || true)
# Only for a bot that runs updater releases (pull-deploy.conf), never one installed by hand.
case $have in "$releases"*) ;; *) exit 0 ;; esac
[ -n "$want" ] || exit 0
# A pruned release reads as ".../ciabot (deleted)", which also differs from want.
[ "$have" = "$want" ] && exit 0
echo "bot runs ${have#"$releases"}, installed is ${want#"$releases"}: restarting"
exec systemctl try-restart ciabot.service
