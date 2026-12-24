#!/usr/bin/env bash
# =============================================================================
# LightVela gateway key finder + verifier (run inside the LightVela VM)
# -----------------------------------------------------------------------------
# - Reads CUSTOM_API_KEY + CUSTOM_BASE_URL from the Hermes .env
# - Writes the key to /tmp/gateway_key (chmod 600) — NEVER printed
# - Verifies: GET /v1/models + POST /v1/chat/completions (model auto)
#
# Files checked, in order:
#   1. $HERMES_HOME/.env (if HERMES_HOME is set)
#   2. ~/.hermes/.env
#   3. /root/.hermes/.env
#   4. fallback: ~/.lightvela/gateway_key
# =============================================================================
set -euo pipefail

KEY_OUT="${KEY_OUT:-/tmp/gateway_key}"

python3 - "$KEY_OUT" <<'PY'
import json, os, pathlib, sys, urllib.error, urllib.request

key_out = pathlib.Path(sys.argv[1])
home = pathlib.Path.home()
candidates = []
if os.environ.get("HERMES_HOME"):
    candidates.append(pathlib.Path(os.environ["HERMES_HOME"]) / ".env")
candidates += [home / ".hermes" / ".env", pathlib.Path("/root/.hermes/.env")]

key = ""
base = ""
for p in candidates:
    if not p.is_file():
        continue
    for line in p.read_text(errors="ignore").splitlines():
        line = line.strip()
        if line.startswith("export "):
            line = line[len("export "):].strip()
        if "=" not in line:
            continue
        k, v = line.split("=", 1)
        k, v = k.strip(), v.strip().strip('"').strip("'")
        if k == "CUSTOM_API_KEY" and not key and v:
            key = v
        if k == "CUSTOM_BASE_URL" and not base and v:
            base = v
    if key:
        break

if not key:
    g = home / ".lightvela" / "gateway_key"
    if g.is_file():
        key = g.read_text(errors="ignore").strip()

if not key:
    print("GATEWAY_KEY_NOT_FOUND")
    print("Searched: " + ", ".join(str(c) for c in candidates) + f", {home / '.lightvela' / 'gateway_key'}")
    sys.exit(1)

base = (base or "https://token.lightvela.ai/v1").rstrip("/")

key_out.write_text(key)
os.chmod(key_out, 0o600)
print("LIGHTVELA_KEY_PATH=" + str(key_out))
print("KEY_LENGTH=" + str(len(key)))
print("KEY_PREFIX=" + key[:3])
print("LIGHTVELA_BASE_URL=" + base)
if not key.startswith("sk-"):
    print("WARNING_KEY_PREFIX_UNEXPECTED")
if len(key) != 95:
    print("WARNING_KEY_LENGTH_UNEXPECTED expected=95 got=" + str(len(key)))

def call(label, req):
    try:
        with urllib.request.urlopen(req, timeout=90) as r:
            body = r.read().decode("utf-8", "replace")
            print(label + "_STATUS=" + str(r.status))
            print(label + "=" + body[:800])
            return r.status, body
    except urllib.error.HTTPError as e:
        body = e.read().decode("utf-8", "replace")
        print(label + "_STATUS=" + str(e.code))
        print(label + "=" + body[:600])
        return e.code, body
    except Exception as e:
        print(label + "_STATUS=ERR")
        print(label + "=" + str(e))
        return None, str(e)

call(
    "LIGHTVELA_MODELS",
    urllib.request.Request(
        base + "/models",
        headers={"Authorization": "Bearer " + key, "Accept": "application/json"},
        method="GET",
    ),
)

payload = json.dumps({
    "model": "auto",
    "messages": [{"role": "user", "content": "reply with exactly: OK"}],
    "max_tokens": 4000,
}).encode()
status, body = call(
    "LIGHTVELA_CHAT",
    urllib.request.Request(
        base + "/chat/completions",
        data=payload,
        headers={
            "Authorization": "Bearer " + key,
            "Content-Type": "application/json",
            "Accept": "application/json",
        },
        method="POST",
    ),
)

try:
    obj, _ = json.JSONDecoder().raw_decode(body)
    print("LIGHTVELA_CHAT_MODEL=" + str(obj.get("model")))
    print("LIGHTVELA_CHAT_CONTENT=" + repr(obj["choices"][0]["message"].get("content")))
except Exception as e:
    print("LIGHTVELA_CHAT_PARSE_ERROR=" + str(e))
PY
