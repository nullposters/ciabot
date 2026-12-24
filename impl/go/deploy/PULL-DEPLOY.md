# Signed pull deploy

How a merged change reaches a running bot without GitHub holding any deploy secret or reaching
into the host. The reasoning is in "Contributing and deploys" in
[docs/REWRITE-PLAN.md](../../../docs/REWRITE-PLAN.md).

1. **CI** builds every push to `main` and publishes an *unsigned* pre-release `r<N>` with
   `ciabot-linux-amd64`, its `.sha256` and a build provenance attestation
   ([release.yml](../../../.github/workflows/release.yml)).
2. **The maintainer** approves a release by running [`scripts/sign-release`](../scripts/sign-release)
   `r<N>` on their own machine. It checks the checksum and the attestation, signs the binary with a
   minisign key that never leaves that machine, and uploads `ciabot-linux-amd64.minisig`.
3. **The host** runs `ciabot-updater` on a timer. It lists the releases over HTTPS, takes the newest
   signed one newer than what it runs, and installs it only if the signature verifies against the
   pinned public key, the signature's trusted comment names that exact release and checksum, and the
   `.sha256` matches. It then switches a `current` link and keeps the signature next to the binary;
   after each run a small check restarts the bot if it isn't running the installed release, and starts
   it if it failed on an earlier one.

Nothing connects in to the host, and changing GitHub settings, workflows or releases can't produce
a signature: only the secret key can.

## Files

| File | What |
|---|---|
| [`minisign.pub`](minisign.pub) | The pinned public key: the maintainer's. The updater and `sign-release` refuse to run on a placeholder. |
| [`ciabot-updater.service`](ciabot-updater.service) | Runs `ciabot-updater` once: no root, read-only system except `/var/lib/ciabot-updater`, outbound to the public internet only. |
| [`ciabot-updater.timer`](ciabot-updater.timer) | Every 10 minutes, and shortly after boot. |
| [`ciabot-updater.sysusers.conf`](ciabot-updater.sysusers.conf) | The `ciabot-updater` system user (no home, no shell). |
| [`ciabot-restart.service`](ciabot-restart.service) + [`ciabot-restart-if-new.sh`](ciabot-restart-if-new.sh) | Started after each updater run: restarts `ciabot.service` if the binary it runs isn't `current/ciabot`, and starts it if it failed before `current` was switched. Leaves a bot you stopped or disabled alone (one that had already failed: see "Day to day"). |
| [`ciabot.service.d/pull-deploy.conf`](ciabot.service.d/pull-deploy.conf) | Drop-in: run `/var/lib/ciabot-updater/current/ciabot` instead of `/usr/local/bin/ciabot`. |
| [`ciabot.service.example`](ciabot.service.example) | The bot's own unit, with or without pull deploy. |
| [`ciabot.service.d/egress.conf`](ciabot.service.d/egress.conf) | Drop-in for a bot unit of your own: block loopback, link-local and private ranges (DNS via the local resolver only). The example unit has this already. |

The bot's own unit is set up as in "Run under systemd" in [impl/go/README.md](../README.md). Pull
deploy doesn't replace it; `pull-deploy.conf` adjusts it.

On the host:

```
/usr/local/bin/ciabot-updater               installed once by hand (below)
/etc/ciabot-updater/minisign.pub            the pinned key, root-owned, world-readable
/var/lib/ciabot-updater/releases/<tag>/ciabot
/var/lib/ciabot-updater/current  -> releases/<tag>    what the bot runs
/var/lib/ciabot-updater/previous -> releases/<tag>    kept for rollback
/var/lib/ciabot-updater/highest             the newest release ever installed here
```

Only `current` and `previous` are kept; older releases are deleted, with anything else in their
folders. So install yt-dlp and ffmpeg outside them, for example as `/usr/local/bin/yt-dlp`, where the
bot finds them on its `PATH`, or set `CIABOT_YTDLP` to yt-dlp's path.

## One-time: the maintainer's key

Install [minisign](https://jedisct1.github.io/minisign/) from your OS's package manager, then:

```sh
minisign -G -E         # writes ~/.minisign/minisign.key (secret) and ./minisign.pub
```

`-E` asks minisign 2 for an Ed25519 key: its default is SLH-DSA, which the updater does not accept.
minisign 1 has no `-E` and makes Ed25519 keys anyway.

- Keep `minisign.key` on your machine only, with a strong password and an offline backup. Never
  commit it, upload it or put it in GitHub secrets. If it's lost, generate a new pair and repin.
- Replace `impl/go/deploy/minisign.pub` with the new `minisign.pub` (the whole file) and merge that.
- To sign from a key stored elsewhere, set `MINISIGN_SECRET_KEY` to its path.

Rotating the key: commit the new public key, put it on each host (below), then sign releases with
the new key. Releases signed with the old key stop being accepted as soon as a host has the new one.

## Signing a release

Needs `gh` (signed in, with write access to the repo) and `minisign`.

```sh
impl/go/scripts/sign-release r123                  # Linux, macOS, WSL, Git Bash
```

```powershell
impl/go/scripts/sign-release.ps1 r123              # PowerShell
```

Set `CIABOT_UPDATER_SSH` to a host's SSH alias or `user@host`, and the script also prints when that
host next checks for a release. If its timer isn't called `ciabot-updater.timer`, set
`CIABOT_UPDATER_TIMER` too. It needs a key that logs in without asking and a known host key; if the
host can't be asked, the release is signed all the same.

Once the signature is up, it retitles the release from `r<N> (unsigned)` to `r<N> (signed)` and rewrites its
notes. Hosts go by the signature alone, so a release whose page still says unsigned is deployed all the same.

It refuses if the checksum is wrong, the attestation doesn't verify as built by this repo's release
workflow from `main`, the workflow run behind the attestation isn't run number `<N>` of tag `r<N>`
(so an old binary can't be re-released under a newer tag), the release is already signed, or the
signature doesn't verify against the committed `minisign.pub`. It shows the source commit and asks
before signing. The signature's trusted comment is
`ciabot-release tag=<tag> file=ciabot-linux-amd64 sha256=<hex>`; the updater accepts nothing else,
so a signed binary can't be replayed under another release.

## Host setup

Linux with systemd. The paths are examples; if you change them, change them in the units too.

```sh
# From a checkout of main that has the real minisign.pub, on any machine:
cd impl/go && make updater                          # bin/ciabot-updater (linux/amd64)

# On the host:
sudo install -m 0755 bin/ciabot-updater /usr/local/bin/ciabot-updater
sudo install -D -m 0644 deploy/minisign.pub /etc/ciabot-updater/minisign.pub
sudo install -D -m 0644 deploy/ciabot-updater.sysusers.conf /etc/sysusers.d/ciabot-updater.conf
sudo systemd-sysusers
sudo install -m 0644 deploy/ciabot-updater.service deploy/ciabot-updater.timer \
    deploy/ciabot-restart.service /etc/systemd/system/
sudo install -D -m 0755 deploy/ciabot-restart-if-new.sh /usr/local/libexec/ciabot-restart-if-new
sudo install -D -m 0644 deploy/ciabot.service.d/pull-deploy.conf \
    /etc/systemd/system/ciabot.service.d/pull-deploy.conf
sudo systemctl daemon-reload

# First install (needs at least one signed release), then turn everything on:
sudo systemctl start ciabot-updater.service
journalctl -u ciabot-updater -n 20 --no-pager
sudo systemctl enable --now ciabot-updater.timer ciabot.service
```

Before that last command, set up `ciabot.service` and its env file as in "Run under systemd" in the
README, without installing `/usr/local/bin/ciabot` or starting the unit yet. If you use a bot unit of
your own instead of the example, install the `egress.conf` drop-in next to `pull-deploy.conf` and set
`OOMPolicy=continue`, or a video tool that runs out of memory stops the bot.

Needs systemd 249 or newer (`OnSuccess=`/`OnFailure=` start the restart check after each run;
older systemd ignores them with only a warning, and the bot would never be restarted).

**Upgrading from the `.path` trigger.** Hosts set up before `ciabot-restart-if-new` have
`ciabot-restart.path`, which never fires. Reinstall `ciabot-updater.service` and
`ciabot-restart.service` and install the script as above, then:
`sudo systemctl disable --now ciabot-restart.path && sudo rm /etc/systemd/system/ciabot-restart.path && sudo systemctl daemon-reload`.
Rebuild and reinstall `ciabot-updater` too, so releases keep their signature for the bot's
signed-build check.

`make updater` needs `make`; elsewhere run the same build by hand:
`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/ciabot-updater ./cmd/ciabot-updater`.
The updater doesn't update itself: rebuild and reinstall it by hand when it changes.

### More than one bot

One updater serves every bot on the host. Give each further unit, say `ciabot-test.service` (made as in
the README), the drop-in that points it at the installed release, and name all the units in the
restart check, or a new release restarts only `ciabot.service`:

```sh
sudo install -D -m 0644 deploy/ciabot.service.d/pull-deploy.conf \
    /etc/systemd/system/ciabot-test.service.d/pull-deploy.conf
sudo systemctl edit ciabot-restart.service
```

```ini
[Service]
ExecStart=
ExecStart=/usr/local/libexec/ciabot-restart-if-new ciabot.service ciabot-test.service
```

### Upgrading and DNS

**Upgrading the restart check.** A `ciabot-restart-if-new` that doesn't know about failed bots only
needs the script reinstalled as above. For a bot unit of your own, see
the note on `egress.conf` and `OOMPolicy=` above too.

**DNS.** The bot's and the updater's units block loopback except `127.0.0.53`, the systemd-resolved stub. If the host
resolves names some other way (e.g. a resolver on the local network), add that address to
`IPAddressAllow=` with a drop-in for each unit, e.g. `systemctl edit ciabot-updater.service`.

## Day to day

```sh
systemctl list-timers ciabot-updater.timer          # when it runs next
journalctl -u ciabot-updater -n 50 --no-pager       # what it did
readlink /var/lib/ciabot-updater/current            # what the bot runs
```

`skipping unsigned release` is normal: CI publishes releases that nobody has signed yet.
`refusing release` means a release carried a signature that didn't check out (wrong key, edited
binary, checksum or trusted comment mismatch). That release is never installed. The updater still
installs an older, valid signed release if there is one newer than what runs, but the run exits with
an error, so the unit shows as failed and keeps failing while that release exists. Find out who
uploaded that signature and delete it or the release.

The example unit retries for good, so its bot moves to a new release at its next try. A bot whose unit
gave up (`systemctl status ciabot` says `failed`) is started again by the next release that is
installed. To keep it down instead, disable it, or run `sudo systemctl reset-failed ciabot`, after
which it counts as stopped. `systemctl stop` alone doesn't change that it failed.
A unit that was started but never enabled counts as disabled, so enable every bot you want back.

The updater never installs a release older than the current one or than the one in `highest`, even if
`current` is lost, and needs no root. It reads GitHub's release list until past the installed release,
however many other implementations' releases are in between; past 5,000 it gives up with an error.

## Is it a signed build?

The updater keeps each release's signature next to its binary (`releases/<tag>/ciabot.minisig`). At
startup the bot checks it against the key built in from `minisign.pub`, the binary's checksum and its
own version, and logs `signed release` or `unsigned build` with the reason. With
`CIABOT_ANNOUNCE_CHANNEL_ID` set (see the README) it also says so in the new-build announcement.
Releases installed by an updater older than this feature have no signature file and count as unsigned
until the next release.

## Rollback

An older release refuses a database that a newer one has migrated, and doesn't start. So back up the
database before an update that has a migration (a new file in `internal/store/migrations`). To roll
back past one, stop the bot, put that backup in place and then roll back; what the bot stored since is
lost.

```sh
sudo -u ciabot-updater /usr/local/bin/ciabot-updater -rollback -state-dir /var/lib/ciabot-updater
```

This points `current` back at `previous` (and `previous` at the release you left). It doesn't run
through the unit, so restart the bot yourself: `sudo systemctl start ciabot-restart.service`. It also writes the release you left to `/var/lib/ciabot-updater/hold`: later runs
won't reinstall it or anything older. The next signed release newer than that is installed as usual
and clears the hold. If the bot had failed, the check starts it on the release you went back to. To reinstall the held release after all, delete `hold`.
