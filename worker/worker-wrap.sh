#!/usr/bin/env bash
set -euo pipefail
umask 077
dir=$1
job=$2
target=$3
cd -- "$dir"
exec 9>worker.lock
flock -n 9 || exit 0
[[ ! -e meta.json && ! -e result.json ]] || exit 0
exec 8>../../worker.lock
flock -n 8 || exit 0
pid=$BASHPID
ticks=$(awk '{ print $22 }' "/proc/$pid/stat")
started=$(date +%s)
scratch=

finish() {
    local code=$1
    trap - EXIT TERM INT
    if [[ -n $scratch && $scratch == /var/tmp/buildhub-"$job".* && ! -L $scratch ]]; then
        sudo -n rm -rf -- "$scratch" || true
    fi
    rm -f -- source.tar.gz build-project.sh export.py
    python3 - "$job" "$pid" "$started" "$code" <<'PY' > result.json.tmp
import json
from pathlib import Path
import sys
import time
job, pid, started, code = sys.argv[1:]
result = {"job_id": job, "pid": int(pid), "started_at": int(started),
          "ended_at": int(time.time()), "exit_code": int(code), "artifacts": []}
if code == "0" and Path("artifacts.json").is_file():
    result.update(json.loads(Path("artifacts.json").read_text()))
print(json.dumps(result))
PY
    mv -- result.json.tmp result.json
    exit "$code"
}
trap 'finish "$?"' EXIT
trap 'exit 143' TERM
trap 'exit 130' INT
printf '{"job_id":"%s","pid":%s,"start_ticks":%s,"started_at":%s}\n' "$job" "$pid" "$ticks" "$started" > meta.json.tmp
mv -- meta.json.tmp meta.json
[[ ! -e cancel.requested ]] || exit 143

printf 'worker started job=%s pid=%s target=%s at=%s\n' "$job" "$pid" "$target" "$(date -u +%FT%TZ)"
case "$target" in
    hello)
        printf 'hello from InstaBox (%s)\n' "$(uname -m)"
        ;;
    long)
        sleep 380
        printf 'long worker midpoint at=%s\n' "$(date -u +%FT%TZ)"
        sleep 380
        ;;
    android|linux|dkplugin)
        project=$4 source=$5 sha=$6 repo=$7 dep=$8 pin=$9 timeout_seconds=${10} minimum=${11}
        [[ $project == dkts || $project == dkds ]]
        [[ $source == ref || $source == dirty ]]
        [[ $sha =~ ^[0-9a-f]{40}$ && $timeout_seconds =~ ^[0-9]+$ && $minimum =~ ^[0-9]+$ ]]
        if (( $(df -B1 --output=avail /data | tail -1) < minimum * 1024 * 1024 * 1024 )); then exit 75; fi
        if [[ $target == android ]] && (( $(df -B1 --output=avail /var/tmp | tail -1) < 9000000000 )); then
            shopt -s nullglob
            for abandoned in /var/tmp/buildhub-*; do
                [[ $abandoned =~ ^/var/tmp/buildhub-[a-f0-9]{32}\.[A-Za-z0-9]{8}$ && -d $abandoned && -O $abandoned && ! -L $abandoned ]] || continue
                if [[ -n $(find "$abandoned" -maxdepth 0 -mmin +1440 -print) ]]; then sudo -n rm -rf -- "$abandoned"; fi
            done
            (( $(df -B1 --output=avail /var/tmp | tail -1) >= 9000000000 )) || exit 75
        fi
        scratch=$(mktemp -d "/var/tmp/buildhub-$job.XXXXXXXX")
        chmod 0711 "$scratch"
        sudo -n install -d -o buildhub-run -g buildhub-run -m 0700 "$scratch/work"
        if [[ $source == dirty ]]; then
            [[ "$(sha256sum source.tar.gz | cut -d' ' -f1)" == "${12}" ]]
            sudo -n install -o buildhub-run -g buildhub-run -m 0600 source.tar.gz "$scratch/work/source.tar.gz"
        fi
        (
            cd "$scratch"
            sudo -n -u buildhub-run timeout --kill-after=15s "${timeout_seconds}s" \
                env -i HOME="$scratch/work" PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 \
                bash -s -- "$scratch/work" "$project" "$target" "$source" "$sha" "$repo" "$dep" "$pin"
        ) < "$dir/build-project.sh"
        artifact=
        if [[ $target == android ]]; then artifact="$project-android.apk"; fi
        if [[ $target == dkplugin ]]; then artifact=dkts.dkplugin; fi
        mkdir -m 0700 "$dir/artifacts"
        # Read builder-owned files as root through dirfds that refuse symlinks.
        set +e
        sudo -n python3 "$dir/export.py" "$scratch/work" "$dir/artifacts" "$artifact" "$minimum" > artifacts.json
        rc=$?
        set -e
        if [[ $rc == 6 ]]; then exit 75; fi
        if [[ $rc != 0 ]]; then exit "$rc"; fi
        sudo -n chown -R "$(id -u):$(id -g)" "$dir/artifacts"
        ;;
    *)
        exit 2
        ;;
esac
printf 'worker completed at=%s\n' "$(date -u +%FT%TZ)"
