#!/usr/bin/env bash
# Deploy receiver for GitHub Actions, installed on the VM OUTSIDE the repo:
#
#   install -D -m 755 ~/myBot/deploy/ci-deploy.sh ~/bin/frbot-deploy
#
# The CI key in ~/.ssh/authorized_keys is pinned to this script, so the key can
# only deploy — never open a shell:
#
#   command="/home/azureuser/bin/frbot-deploy",restrict ssh-ed25519 AAAA... github-deploy
#
# CI runs `ssh vm deploy < source.tar`. The tarball is unpacked over ~/myBot,
# never touching .env or secrets/, then the bot is rebuilt and must report
# "bot is online" or the run fails.
set -euo pipefail

APP_DIR="${APP_DIR:-$HOME/myBot}"
ONLINE_TIMEOUT="${ONLINE_TIMEOUT:-240}"

cd "$APP_DIR"
compose() { sudo docker compose --profile docker --profile warp "$@"; }

case "${SSH_ORIGINAL_COMMAND:-${1:-}}" in
deploy)
	tar -x --no-same-owner --exclude=.env --exclude='.env.*' --exclude='secrets/*'
	started="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
	compose up -d --build bot
	# The website serves ./web straight from disk; reload Caddy in case its
	# config changed. Skipped while the site isn't running.
	if sudo docker ps --format '{{.Names}}' | grep -qx frmusic-web; then
		sudo docker exec frmusic-web caddy reload --config /etc/caddy/Caddyfile || true
	fi
	for ((waited = 0; waited < ONLINE_TIMEOUT; waited += 5)); do
		if compose logs --since "$started" bot 2>/dev/null | grep -q '"bot is online"'; then
			echo "bot is online after ~${waited}s"
			compose ps --format '{{.Service}}: {{.Status}}'
			sudo docker image prune -f >/dev/null || true
			exit 0
		fi
		sleep 5
	done
	echo "bot did not come online within ${ONLINE_TIMEOUT}s — last logs:" >&2
	compose logs --since "$started" bot | tail -25 >&2
	exit 1
	;;
status)
	compose ps --format '{{.Service}}: {{.Status}}'
	;;
*)
	echo "usage: deploy | status" >&2
	exit 2
	;;
esac
