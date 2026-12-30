#!/usr/bin/env bash
# Tests for sign-release with stub gh and minisign on PATH (no network, no real keys).
#   bash impl/go/scripts/sign-release_test.sh
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fails=0
host="" timer="" # CIABOT_UPDATER_SSH and CIABOT_UPDATER_TIMER for run_sign
boxes=()
commit="0123456789abcdef0123456789abcdef01234567" # a made-up source commit
trap 'rm -rf "${boxes[@]}"' EXIT

# setup builds a sandbox: a copy of the script, a deploy/minisign.pub, stub tools and a
# fake release. $1 = binary contents served, $2 = checksum line served (default: correct).
setup() {
  box="$(mktemp -d)"
  boxes+=("$box")
  mkdir -p "$box/scripts" "$box/deploy" "$box/bin" "$box/release" "$box/home/.minisign"
  cp "$here/sign-release" "$box/scripts/"
  printf 'untrusted comment: minisign public key TEST\nRWTEST\n' > "$box/deploy/minisign.pub"
  : > "$box/home/.minisign/minisign.key"
  printf '%s' "$1" > "$box/release/ciabot-linux-amd64"
  if [[ -n "${2:-}" ]]; then
    printf '%s\n' "$2" > "$box/release/ciabot-linux-amd64.sha256"
  else
    (cd "$box/release" && sha256sum ciabot-linux-amd64 > ciabot-linux-amd64.sha256)
  fi
  cat > "$box/bin/gh" <<EOF
#!/usr/bin/env bash
set -euo pipefail
echo "gh \$*" >> "$box/log"
case "\$1 \$2" in
  "release view") echo ciabot-linux-amd64; echo ciabot-linux-amd64.sha256; [[ -f "$box/already" ]] && echo ciabot-linux-amd64.minisig; true ;;
  "release download") cp "$box/release/"* . ;;
  "attestation verify") [[ ! -f "$box/bad-attestation" ]]; cat "$box/attested" ;;
  "api repos/nullposters/ciabot/actions/runs/555") cat "$box/run-number" ;;
  "release upload") cp "\$4" "$box/uploaded.minisig" ;;
  "release edit") [[ ! -f "$box/bad-edit" ]]; printf '%s\n' "\$@" > "$box/edited" ;;
  *) exit 99 ;;
esac
EOF
  cat > "$box/bin/minisign" <<EOF
#!/usr/bin/env bash
set -euo pipefail
echo "minisign \$*" >> "$box/log"
if [[ "\$1" == "-S" ]]; then
  while [[ \$# -gt 0 ]]; do
    case "\$1" in -x) out="\$2"; shift ;; -t) comment="\$2"; shift ;; esac
    shift
  done
  printf 'untrusted comment: x\nSIG\ntrusted comment: %s\nGLOBAL\n' "\$comment" > "\$out"
elif [[ "\$1" == "-V" && -f "$box/bad-signature" ]]; then
  exit 1
fi
EOF
  cat > "$box/bin/ssh" <<EOF
#!/usr/bin/env bash
echo "ssh \$*" >> "$box/log"
[[ ! -f "$box/bad-ssh" ]] || exit 255
cat "$box/timers"
EOF
  echo 'Tue 2026-12-22 11:26:45 EST  9min 2s Tue 2026-12-22 11:16:48 EST 1min 4s ago x.timer x.service' > "$box/timers"
  # What the stub "gh attestation verify --jq" prints: the run behind the attestation and
  # its source commit. The stub "gh api" says that run is run number 12.
  printf 'https://github.com/nullposters/ciabot/actions/runs/555/attempts/1\t%s\n' "$commit" > "$box/attested"
  echo 12 > "$box/run-number"
  chmod +x "$box/bin/gh" "$box/bin/minisign" "$box/bin/ssh"
}

# run_sign <answer> <tag>: runs the script in the sandbox; sets status and out.
run_sign() {
  set +e
  out="$(cd "$box" && printf '%s\n' "$1" | HOME="$box/home" PATH="$box/bin:$PATH" MINISIGN_SECRET_KEY='' CIABOT_UPDATER_SSH="$host" CIABOT_UPDATER_TIMER="$timer" bash scripts/sign-release "$2" 2>&1)"
  status=$?
  set -e
}

signed() { [[ $status -eq 0 && -f "$box/uploaded.minisig" && -f "$box/edited" ]]; }
no_ssh() { ! grep -q "^ssh" "$box/log"; }
refused() { [[ $status -ne 0 && ! -f "$box/uploaded.minisig" ]]; }
refused_before_any_call() { [[ $status -ne 0 && ! -f "$box/log" ]]; }

check() { # check <name> <condition...>
  local name="$1"; shift
  if "$@"; then echo "ok   $name"; else echo "FAIL $name"; printf '     %s\n' "${out//$'\n'/$'\n'     }"; fails=$((fails + 1)); fi
}

setup "binary"
sum="$(sha256sum "$box/release/ciabot-linux-amd64" | cut -d' ' -f1)"
run_sign y r12
check "signs and uploads with the release trusted comment" \
  grep -qx "trusted comment: ciabot-release tag=r12 file=ciabot-linux-amd64 sha256=$sum" "$box/uploaded.minisig"
check "verifies against the committed public key" grep -q "minisign -V -p .*deploy/minisign.pub" "$box/log"
check "checks the attestation from the release workflow" \
  grep -q "attestation verify ciabot-linux-amd64 --repo nullposters/ciabot --signer-workflow nullposters/ciabot/.github/workflows/release.yml" "$box/log"
check "pins the attestation to release.yml runs on main" \
  grep -q "attestation verify .* --source-ref refs/heads/main " "$box/log"
check "looks up the attested run" grep -qx "gh api repos/nullposters/ciabot/actions/runs/555 --jq .run_number" "$box/log"
check "shows the source commit before asking" grep -q "commit   $commit" <<<"$out"
check "exit 0" test "$status" -eq 0
check "retitles the release as signed" grep -qx "r12 (signed)" "$box/edited"
check "the new notes name the commit and the key" grep -q "^\*\*Signed\.\*\* Built from $commit (\`r12\`).*minisign key \`TEST\`" "$box/edited"
check "the notes no longer say unsigned" bash -c "! grep -qi 'unsigned' '$box/edited'"

setup "binary"
touch "$box/bad-edit"
run_sign y r12
check "a failed retitle still leaves the release signed" test -f "$box/uploaded.minisig"
check "a failed retitle: exit 0, and says so" bash -c "[[ $status -eq 0 ]] && grep -q 'still says unsigned' <<<\"\$0\"" "$out"

setup "binary"
run_sign y r12
check "no updater host: signed" signed
check "no updater host: asks none" no_ssh

host=bot@example
setup "binary"
run_sign y r12
check "says when the host next checks" \
  grep -qxF "Next updater check on bot@example: Tue 2026-12-22 11:26:45 EST (in 9min 2s)" <<<"$out"
check "asks for the default timer" grep -q "^ssh .* -- bot@example LC_ALL=C systemctl .* ciabot-updater.timer$" "$box/log"

timer=other.timer
setup "binary"
echo '- - Tue 2026-12-22 11:16:48 EST 477ms ago x.timer x.service' > "$box/timers"
run_sign y r12
check "says when the updater is running" grep -q "is checking right now" <<<"$out"
check "asks for the timer that's set" grep -q "^ssh .* other.timer$" "$box/log"

setup "binary"
: > "$box/timers"
run_sign y r12
check "unknown timer: signed" signed
check "unknown timer: says so" grep -q "has no other.timer" <<<"$out"

timer='x; reboot'
setup "binary"
run_sign y r12
check "bad timer name: signed" signed
check "bad timer name: never reaches the host" no_ssh

timer=""
setup "binary"
touch "$box/bad-ssh"
run_sign y r12
check "unreachable host: signed" signed
check "unreachable host: says so" grep -q "couldn't ask bot@example" <<<"$out"
host=""

setup "binary"
echo 11 > "$box/run-number"
run_sign y r12
check "tag not matching the attested run refused" refused
check "tag mismatch: says why" grep -q "was not built by release.yml run r12 (attested runs: r11)" <<<"$out"
check "tag mismatch: minisign not run" bash -c "! grep -q 'minisign -S' '$box/log'"

setup "binary"
printf 'https://github.com/someone/else/actions/runs/555/attempts/1\t%s\n' "$commit" > "$box/attested"
run_sign y r12
check "attestation from another repo's run refused" refused

setup "binary"
touch "$box/bad-signature"
run_sign y r12
check "signature that doesn't verify with the public key refused" refused
check "bad signature: says why" grep -q "doesn't verify with impl/go/deploy/minisign.pub" <<<"$out"

setup "binary"
run_sign n r12
check "answer no: nothing signed" refused
check "answer no: minisign not run" bash -c "! grep -q 'minisign -S' '$box/log'"

setup "binary" "$(printf '%064d' 0)  ciabot-linux-amd64"
run_sign y r12
check "checksum mismatch refused" refused
check "checksum mismatch: says why" grep -q "checksum mismatch" <<<"$out"

setup "binary"
touch "$box/bad-attestation"
run_sign y r12
check "failed attestation refused" refused

setup "binary"
touch "$box/already"
run_sign y r12
check "already signed refused" grep -q "already has" <<<"$out"
check "already signed: nothing uploaded" refused

setup "binary" ""
: > "$box/release/ciabot-linux-amd64.sha256"
run_sign y r12
check "empty checksum file refused" grep -q "malformed" <<<"$out"

setup "binary"
rm "$box/home/.minisign/minisign.key"
run_sign y r12
check "missing secret key refused" grep -q "no secret key" <<<"$out"

setup "binary"
run_sign y v1.0
check "bad tag refused" refused_before_any_call

setup "binary"
printf 'untrusted comment: PLACEHOLDER - not a key
PLACEHOLDER-REPLACE-ME
' > "$box/deploy/minisign.pub"
run_sign y r12
check "placeholder public key refused" grep -q "placeholder" <<<"$out"
check "placeholder: nothing uploaded" refused

[[ $fails -eq 0 ]] || { echo "$fails failed"; exit 1; }
echo "all passed"
