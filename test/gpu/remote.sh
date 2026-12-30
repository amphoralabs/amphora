#!/usr/bin/env bash
# Runs on the machine aws.sh or azure.sh launched: installs Go (the version in go.mod,
# checksum-verified), clones the shipped commit and runs the suite, or only the checks
# named as arguments. Writes
# ~/suite.done when it ends, however it ends.
set -euo pipefail
trap 'echo $? >"$HOME/suite.done"' EXIT
cd "$HOME"
rm -f suite.done

if [ ! -x "$HOME/sdk/go/bin/go" ]; then
  v="$(sed -n 's/^go //p' go.mod)"
  curl -fsS -o go-releases.json 'https://go.dev/dl/?mode=json&include=all'
  sum="$(python3 -c "
import json
for r in json.load(open('go-releases.json')):
    for f in r['files']:
        if f['filename'] == 'go$v.linux-amd64.tar.gz': print(f['sha256'])")"
  rm -f go-releases.json
  [ -n "$sum" ] || { echo "no checksum published for go$v"; exit 1; }
  curl -fsSLo go.tgz "https://go.dev/dl/go$v.linux-amd64.tar.gz"
  echo "$sum  go.tgz" | sha256sum -c -
  mkdir -p sdk && tar -C sdk -xzf go.tgz && rm go.tgz
fi
export PATH="$HOME/sdk/go/bin:$PATH"

rm -rf amphora && git -c advice.detachedHead=false clone -q src.bundle amphora
cd amphora
status=0
test/gpu/bootstrap.sh && test/gpu/run.sh "$@" || status=$?
test/gpu/collect.sh
exit "$status"
