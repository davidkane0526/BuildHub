#!/usr/bin/env bash
set -euo pipefail
umask 077
job=$1
target=$2
shift 2
root=/data/buildhub
dir=$root/jobs/$job
[[ $job =~ ^[0-9a-f]{32}$ ]]
case "$target" in hello|long|android|linux|dkplugin) ;; *) exit 2 ;; esac
if [[ ! -d $root ]]; then
    sudo -n install -d -m 0700 -o "$(id -u)" -g "$(id -g)" "$root"
fi
[[ -O $root && ! -L $root ]]
mkdir -p -- "$root/jobs"
[[ ! -L $root/jobs ]]
mkdir -p -- "$dir"
[[ -O $dir && ! -L $dir ]]
if [[ -e "$dir/meta.json" || -e "$dir/result.json" || -e "$dir/cancel.requested" ]]; then
    exit 0
fi
if (( $(df -B1 --output=avail /data | tail -1) < 3221225472 )); then
    exit 6
fi
tmp=$(mktemp "$dir/wrapper.XXXXXXXX")
trap 'rm -f -- "$tmp"' EXIT
cat > "$tmp"
mv -f -- "$tmp" "$dir/worker-wrap.sh"
setsid nohup env -i PATH=/usr/local/bin:/usr/bin:/bin bash "$dir/worker-wrap.sh" "$dir" "$job" "$target" "$@" \
    </dev/null >>"$dir/build.log" 2>&1 &
