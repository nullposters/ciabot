#!/bin/sh
# Usage: env-merge.sh <template> <env file>
#
# Adds to the env file the settings the template has and it doesn't, so a .env made from an older
# .env.template learns about new ones. Each comes with its comment from the template, appended at the
# end; nothing already in the env file changes. A setting counts as present when the env file sets
# it or has it commented out (# NAME=), so one you turned off stays off. Prints the names it added,
# one a line. setup-server.sh runs this on every run.
set -eu
[ $# -eq 2 ] || { echo "usage: $0 <template> <env file>" >&2; exit 2; }
template=$1
env=$2

# The template is read in blocks separated by blank lines: comment lines, then setting lines. A block
# with a setting missing from the env file is copied with its comments and only the missing settings.
missing=$(awk -v envfile="$env" '
function setting(line) {
    if (match(line, /^[#[:space:]]*[A-Za-z_][A-Za-z0-9_]*=/)) {
        line = substr(line, RSTART, RLENGTH - 1)
        sub(/^[#[:space:]]*/, "", line)
        return line
    }
    return ""
}
function flush() {
    if (lines != "") {
        printf "%s%s%s", (printed ? "\n" : ""), comments, lines
        printed = 1
    }
    comments = ""
    lines = ""
}
BEGIN {
    while ((getline line < envfile) > 0) {
        name = setting(line)
        if (name != "") have[name] = 1
    }
}
/^[[:space:]]*$/ { flush(); next }
{
    name = setting($0)
    if (name == "") comments = comments $0 "\n"
    else if (!(name in have)) { lines = lines $0 "\n"; have[name] = 1 }
}
END { flush() }
' "$template")

[ -n "$missing" ] || exit 0
# Finish a last line that has no line break.
if [ -s "$env" ] && [ -n "$(tail -c 1 "$env")" ]; then
    echo >> "$env"
fi
printf '\n# Added by deploy/setup-server.sh on %s: settings that are new since this file was made.\n%s\n' \
    "$(date +%Y-%m-%d)" "$missing" >> "$env"
printf '%s\n' "$missing" | awk '
match($0, /^[#[:space:]]*[A-Za-z_][A-Za-z0-9_]*=/) {
    name = substr($0, RSTART, RLENGTH - 1)
    sub(/^[#[:space:]]*/, "", name)
    print name
}'
