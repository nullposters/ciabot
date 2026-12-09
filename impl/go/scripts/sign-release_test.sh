#!/usr/bin/env bash
# Tests for sign-release with stub gh and minisign on PATH (no network, no real keys).
#   bash impl/go/scripts/sign-release_test.sh
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fails=0
boxes=()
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
  "attestation verify") [[ ! -f "$box/bad-attestation" ]] ;;
  "release upload") cp "\$4" "$box/uploaded.minisig" ;;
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
fi
EOF
  chmod +x "$box/bin/gh" "$box/bin/minisign"
}

# run_sign <answer> <tag>: runs the script in the sandbox; sets status and out.
run_sign() {
  set +e
  out="$(cd "$box" && printf '%s\n' "$1" | HOME="$box/home" PATH="$box/bin:$PATH" MINISIGN_SECRET_KEY= bash scripts/sign-release "$2" 2>&1)"
  status=$?
  set -e
}

refused() { [[ $status -ne 0 && ! -f "$box/uploaded.minisig" ]]; }
refused_before_any_call() { [[ $status -ne 0 && ! -f "$box/log" ]]; }

check() { # check <name> <condition...>
  local name="$1"; shift
  if "$@"; then echo "ok   $name"; else echo "FAIL $name"; echo "$out" | sed 's/^/     /'; fails=$((fails + 1)); fi
}

setup "binary"
sum="$(sha256sum "$box/release/ciabot-linux-amd64" | cut -d' ' -f1)"
run_sign y r12
check "signs and uploads with the release trusted comment" \
  grep -qx "trusted comment: ciabot-release tag=r12 file=ciabot-linux-amd64 sha256=$sum" "$box/uploaded.minisig"
check "verifies against the committed public key" grep -q "minisign -V -p .*deploy/minisign.pub" "$box/log"
check "checks the attestation from the release workflow" \
  grep -q "attestation verify ciabot-linux-amd64 --repo nullposters/ciabot --signer-workflow nullposters/ciabot/.github/workflows/release.yml" "$box/log"
check "exit 0" test "$status" -eq 0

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
