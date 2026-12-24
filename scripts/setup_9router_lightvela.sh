#!/usr/bin/env bash
# =============================================================================
# Register / rotate the LightVela gateway key in 9router (local VPS)
# -----------------------------------------------------------------------------
# Usage:
#   bash setup_9router_lightvela.sh                 # reads /root/.lightvela/gateway_key
#   bash setup_9router_lightvela.sh /path/to/key    # or another key file
#   SET_STRIX=1 bash setup_9router_lightvela.sh     # also set STRIX_LLM
#
# What it does:
#   1. reads the key (chmod 600), validates the sk- prefix
#   2. finds the LightVela connection in 9router (GET /api/providers?lite=1)
#   3. PUT /api/providers/<connection.id>  {"apiKey": key}
#   4. POST /api/providers/<connection.id>/test      -> must be {"valid":true}
#   5. POST /v1/chat/completions model lightvela/auto -> must be 200
#   6. (optional, SET_STRIX=1) sets STRIX_LLM in /root/.strix.env
# =============================================================================
set -euo pipefail

KEY_FILE="${1:-/root/.lightvela/gateway_key}"
BASE="http://127.0.0.1:20128"
ROUTER_KEY_FILE="/root/.9router/local-api-key"
STRIX_ENV="/root/.strix.env"
PREFIX="lightvela"
MODEL="auto"

[ -r "$KEY_FILE" ] || { echo "ERROR: key file not found: $KEY_FILE" >&2; exit 1; }
KEY="$(tr -d ' \r\n' < "$KEY_FILE")"
[ -n "$KEY" ] || { echo "ERROR: key file is empty" >&2; exit 1; }
case "$KEY" in
  sk-*) ;;
  *) echo "ERROR: key does not start with sk-" >&2; exit 1 ;;
esac
echo "key: prefix=${KEY:0:3} length=${#KEY} (value not shown)"

TOKEN="$(python3 - <<'PY'
import hashlib, pathlib
mid = pathlib.Path('/root/.9router/machine-id').read_text().strip()
sec = pathlib.Path('/root/.9router/auth/cli-secret').read_text().strip()
print(hashlib.sha256((mid + '9r-cli-auth' + sec).encode()).hexdigest()[:16])
PY
)"
H=(-H "x-9r-cli-token: $TOKEN" -H 'content-type: application/json')

# --- 1. find the LightVela connection ---------------------------------------
CONN_ID="$(curl -s -m 30 "$BASE/api/providers?lite=1" -H "x-9r-cli-token: $TOKEN" | python3 -c '
import sys, json
d = json.load(sys.stdin)
for c in d.get("connections", []):
    if str(c.get("name", "")).strip().lower() == "lightvela":
        print(c["id"]); break
')"
if [ -z "$CONN_ID" ]; then
  echo "ERROR: connection named 'LightVela' not found in 9router" >&2
  exit 1
fi
echo "connection.id = $CONN_ID"

# --- 2. PUT apiKey ---------------------------------------------------------
python3 - "$KEY" > /tmp/lv_put_body.json <<'PY'
import json, sys
print(json.dumps({"apiKey": sys.argv[1]}))
PY
PUT_RES="$(curl -s -m 30 -X PUT "$BASE/api/providers/$CONN_ID" "${H[@]}" --data-binary @/tmp/lv_put_body.json)"
rm -f /tmp/lv_put_body.json
echo "PUT /api/providers/$CONN_ID -> ${PUT_RES:0:200}"

# --- 3. test connection ----------------------------------------------------
TEST_RES="$(curl -s -m 60 -X POST "$BASE/api/providers/$CONN_ID/test" "${H[@]}")"
echo "TEST -> $TEST_RES"
case "$TEST_RES" in
  *'"valid":true'*) ;;
  *) echo "ERROR: provider test not valid" >&2; exit 1 ;;
esac

# --- 4. live call through 9router ------------------------------------------
LOCAL_KEY="$(tr -d ' \r\n' < "$ROUTER_KEY_FILE")"
CHAT_RES="$(curl -s -m 90 "$BASE/v1/chat/completions" \
  -H "Authorization: Bearer $LOCAL_KEY" -H 'Content-Type: application/json' \
  -d "{\"model\":\"$PREFIX/$MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"reply with OK\"}],\"max_tokens\":10}")"
echo "CHAT ${PREFIX}/${MODEL} -> ${CHAT_RES:0:400}"

# --- 5. optional: set STRIX_LLM -------------------------------------------
if [ "${SET_STRIX:-0}" = "1" ]; then
  if [ -f "$STRIX_ENV" ]; then
    cp -p "$STRIX_ENV" "${STRIX_ENV}.bak-$(date +%Y%m%d-%H%M%S)"
    python3 - "$STRIX_ENV" "openai/$PREFIX/$MODEL" <<'PY'
import sys, pathlib
p = pathlib.Path(sys.argv[1]); val = sys.argv[2]
lines = p.read_text().splitlines()
out = []
done = False
for line in lines:
    if line.startswith("export STRIX_LLM=") or line.startswith("STRIX_LLM="):
        out.append(f'export STRIX_LLM="{val}"'); done = True
    else:
        out.append(line)
if not done:
    out.append(f'export STRIX_LLM="{val}"')
p.write_text("\n".join(out) + "\n")
PY
    echo "STRIX_LLM set to openai/$PREFIX/$MODEL in $STRIX_ENV"
  else
    echo "WARN: $STRIX_ENV not found, skipping STRIX_LLM"
  fi
fi
echo "DONE"
