#!/usr/bin/env bash
# Put the gateway on https://api.bitllm.org through a named Cloudflare tunnel.
# Needs a one-time `cloudflared tunnel login` (browser, pick the bitllm.org zone)
# which leaves ~/.cloudflared/cert.pem. Idempotent.
set -euo pipefail
NAME=bitllm-api HOST=${HOST:-api.bitllm.org} PORT=${PORT:-8897}
CF=~/.local/bin/cloudflared
[ -f ~/.cloudflared/cert.pem ] || { echo "run: cloudflared tunnel login (pick bitllm.org)"; exit 1; }
$CF tunnel list -o json | grep -q "\"name\":\"$NAME\"" || $CF tunnel create "$NAME"
ID=$($CF tunnel list -o json | python3 -c "import sys,json;print([t['id'] for t in json.load(sys.stdin) if t['name']=='$NAME'][0])")
cat > ~/.cloudflared/$NAME.yml <<Y
tunnel: $ID
credentials-file: $HOME/.cloudflared/$ID.json
ingress:
  - hostname: $HOST
    service: http://127.0.0.1:$PORT
  - service: http_status:404
Y
$CF tunnel route dns --overwrite-dns "$NAME" "$HOST"
mkdir -p ~/.config/systemd/user
cat > ~/.config/systemd/user/bitllm-api-tunnel.service <<U
[Unit]
Description=Cloudflare tunnel $HOST -> bitllm-gw (127.0.0.1:$PORT)
After=network-online.target bitllm-gw.service

[Service]
ExecStart=$CF tunnel --no-autoupdate --config $HOME/.cloudflared/$NAME.yml run $NAME
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
U
systemctl --user daemon-reload
systemctl --user enable --now bitllm-api-tunnel bitllm-gw bitllm-pool-node
sleep 5
curl -fsS "https://$HOST/" | head -3
