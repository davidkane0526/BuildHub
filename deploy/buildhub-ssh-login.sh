#!/bin/sh
# OpenSSH runs its forced command via the target user's login shell.
if [ "$#" -ne 2 ] || [ "$1" != -c ] || [ "$2" != /usr/local/bin/buildhub-gate ]; then
    printf '%s\n' 'Use the dedicated BuildHub SSH port.' >&2
    exit 6
fi
# Use the same controller IPv4 tailnet address as the SSH listener.
case "${SSH_CONNECTION:-}" in
    *' 192.0.2.10 18782') exec /usr/local/bin/buildhub-gate ;;
    *) printf '%s\n' 'Use the dedicated BuildHub SSH port.' >&2; exit 6 ;;
esac
