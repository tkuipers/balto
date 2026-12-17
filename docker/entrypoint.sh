#!/bin/bash
# Runs balto as the person who owns the home folder, never as root.
set -euo pipefail

data=$XDG_DATA_HOME/balto
run=$(dirname "$BALTO_SOCKET")

if [ "$(id -u)" = 0 ]; then
	# The worker has only ~/.claude from the home folder, so ask that first.
	for owned in "$HOME/.claude" "$HOME"; do
		if [ -e "$owned" ] && [ "$(stat -c %u "$owned")" != 0 ]; then
			break
		fi
	done
	uid=$(stat -c %u "$owned") gid=$(stat -c %g "$owned")
	if [ "$uid" = 0 ]; then
		echo "cannot tell who you are: $owned belongs to root" >&2
		exit 1
	fi
	getent group "$gid" >/dev/null || groupadd --gid "$gid" user
	getent passwd "$uid" >/dev/null || useradd --uid "$uid" --gid "$gid" --home-dir "$HOME" --no-create-home user
	# Docker makes folders that are missing, and they belong to root.
	mkdir -p "$data" "$run"
	for dir in "$HOME" "$data" "$run"; do
		[ "$(stat -c %u "$dir")" != 0 ] || chown "$uid:$gid" "$dir"
	done
	chmod 700 "$run"
	exec setpriv --reuid "$uid" --regid "$gid" --groups "$gid,$(stat -c %g /var/run/docker.sock)" "$0" "$@"
fi

if [ "${1:-}" != work ]; then
	exec balto "$@"
fi

# The worker registers itself the first time, and keeps its name and token. It does
# so again if the server does not know it, as after its database was removed.
kept=$data/compose-worker
name=$(head -n 1 "$kept" 2>/dev/null || true)
if [ -z "$name" ] || ! balto status | grep -q "^worker $name:"; then
	name=compose-$(date +%Y%m%d-%H%M%S)
	(umask 077 && echo "$name" >"$kept.new" && balto worker add "$name" >>"$kept.new")
	mv "$kept.new" "$kept"
fi
BALTO_WORKER_TOKEN=$(tail -n 1 "$kept")
export BALTO_WORKER_TOKEN
exec balto worker --config /etc/balto/worker.json
