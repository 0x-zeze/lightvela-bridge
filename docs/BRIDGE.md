# Bridge Guide

Complete setup guide for `lightvela-bridge`: exposing a web-only LightVela chat
agent as an OpenAI-compatible API.

## Overview

```
client ──HTTP──> bridge (127.0.0.1:20130) ──CDP──> Chrome tab on lightvela.ai
                        │                              │
                        │                    @tencentcloud/chat SDK
                        └──────── reply ◄──── TIM C2C ── bot (LightVela agent)
```

LightVela chat runs over Tencent IM / TAT, not a plain REST endpoint, so HTTP
replay does not work. The bridge drives the real IM SDK in a browser tab
(through CDP), sends the prompt as a C2C message to the agent bot, waits for
the reply, and returns it in OpenAI response shape.

## Credential rules (mandatory)

- Secrets never go through chat. Keep them in files with `chmod 600`; share
  only the path.
- Files the bridge reads at runtime:
  - `session.env` → `BEARER`, `LC_SESSION`, `LC_RCE_BROWSER`, `API`
  - `im_session.json` → `sdkAppId`, `userId`, `userSig` (cached, expires)
  - `gateway_key` → LightVela gateway key (direct route only)
- Never print the contents of these files to logs or chat.

## Prerequisites

- Python: `fastapi`, `uvicorn`, `aiohttp`, `websockets`
- Chrome/Chromium that can run headless (CDP)
- A logged-in LightVela web session (bearer + cookies)
- The agent bot id (`LV_BOT_ID`) and instance id (`LV_INSTANCE_ID`)

## Step 1 — LightVela session

Copy the request headers from a logged-in browser into `session.env` (600),
then verify:

```bash
set -a; . /path/to/session.env; set +a
curl -s "$API/auth/session" \
  -H "authorization: Bearer $BEARER" \
  -H "cookie: lc_session=$LC_SESSION; lc_rce_browser=$LC_RCE_BROWSER"
# → user data
```

## Step 2 — IM credentials

The bridge does this automatically: `POST /v1/collaboration/me/im/session`
and caches the result in `im_session.json` (600). It refreshes on expiry.

## Step 3 — Run the bridge

```bash
LV_BOT_ID=<bot-id> LV_INSTANCE_ID=<instance-id> python3 server.py
# listens on 127.0.0.1:20130
```

As a service:

```ini
# /etc/systemd/system/lightvela-bridge.service
[Service]
WorkingDirectory=/path/to/lightvela-bridge
ExecStart=/usr/bin/python3 /path/to/lightvela-bridge/server.py
Environment=LV_BOT_ID=...
Environment=LV_INSTANCE_ID=...
Restart=on-failure
```

```bash
systemctl daemon-reload && systemctl enable --now lightvela-bridge
curl -s http://127.0.0.1:20130/health      # {"ok":true}
curl -s http://127.0.0.1:20130/v1/models    # [{"id":"lightvela-agent",...}]
```

Headless Chrome is spawned on demand on CDP port `9223` and kept alive.

## Step 4 — Register in 9router

```bash
TOKEN=$(python3 -c "import hashlib;print(hashlib.sha256((open('$HOME/.9router/machine-id').read().strip()+'9r-cli-auth'+open('$HOME/.9router/auth/cli-secret').read().strip()).encode()).hexdigest()[:16])")
H=(-H "x-9r-cli-token: $TOKEN" -H 'content-type: application/json')

# 1) provider node
curl -s -X POST http://127.0.0.1:20128/api/provider-nodes "${H[@]}" \
  -d '{"name":"LightVela Agent","prefix":"lvagent","baseUrl":"http://127.0.0.1:20130/v1","type":"openai-compatible","apiType":"chat"}'

# 2) connection (placeholder key, the bridge does not check it)
curl -s -X POST http://127.0.0.1:20128/api/providers "${H[@]}" \
  -d '{"provider":"<node.id>","name":"LightVela Agent","apiKey":"local"}'

# 3) test → must be valid:true
curl -s -X POST http://127.0.0.1:20128/api/providers/<connection.id>/test "${H[@]}"

# 4) custom model (raw id, no prefix)
curl -s -X POST http://127.0.0.1:20128/api/models/custom "${H[@]}" \
  -d '{"providerAlias":"<node.id>","id":"lightvela-agent","name":"LightVela Agent"}'
```

## Step 5 — End-to-end check

```bash
curl -s http://127.0.0.1:20128/v1/chat/completions \
  -H "Authorization: Bearer $CLIENT_KEY" -H 'content-type: application/json' \
  -d '{"model":"lvagent/lightvela-agent","messages":[{"role":"user","content":"ping"}]}'
```

The body may carry a trailing `data: [DONE]`; parse with
`json.JSONDecoder().raw_decode`. `usage` tokens are 0 because IM does not
report token counts.

## Direct route (faster) — LightVela gateway

To reach the real model instead of the agent:

1. Get the gateway key (in the VM: Hermes `.env` → `CUSTOM_API_KEY`, or the
   dashboard). Store it in a 600 file.
2. 9router: provider node `prefix=lightvela`,
   `baseUrl=https://token.lightvela.ai/v1`
3. Connection with that key → test `valid:true`
4. Custom model: id `auto`, `type: llm`,
   caps `{contextWindow:1000000, maxOutput:65536}`
5. Call `lightvela/auto` → answered by `glm-5.3-flash`

## Pulling files from the VM without a shell

Console endpoint: `POST https://api.lightvela.ai/api/worker-actions`

```json
{"bot_id":"<instance>","action":"rescue_export",
 "params":{"archive_mode":"hermes","remote_paths":["/home/agentuser/.hermes"]}}
```

Then poll `GET /api/worker-actions?bot_id=<instance>&action=rescue_export`
until `Archive.DownloadURL` is filled. `debug/exec` may sit at 502
`envd process stream error` and is not reliable.

## Troubleshooting (real incidents)

| Symptom | Cause | Fix |
|---|---|---|
| `chrome did not start` | `DevToolsActivePort` not written in user-data-dir | Probe `GET /json/version` instead of the file |
| All tabs `about:blank` | `/json/new?url=` does not navigate in headless | Navigate via CDP `Page.navigate`, wait for `readyState complete` |
| `bridge JS injection failed` | Injection landed in a context replaced by navigation | Wait for the page to settle, then inject |
| `Cannot read properties of undefined (reading 'init')` | `__lvBridge` wiped by navigation | Re-inject; check `typeof window.__lvBridge` |
| `debug/exec` → 502 | envd stream error | Use `tat/session`, IM, or rescue_export |
| `usage` is 0 | IM reports no token counts | Expected |
| `Extra data` when parsing | trailing `data: [DONE]` | `raw_decode` |
| 401 on pro `/v1/models` | client key vs gateway key mixed up | `sk-<machineId>-...` is a 9router client key |
| `Missing API key` on `oc/*` | provider has no credentials | Upstream empty, not a config bug |

## Final checklist

- [ ] `session.env` valid → `/auth/session` OK
- [ ] `im_session.json` present (600), `userSig` fresh
- [ ] Bridge `/health` ok, `/v1/models` → `lightvela-agent`
- [ ] Provider test `valid:true`
- [ ] Custom model uses the raw id (no double prefix)
- [ ] E2E through 9router returns the agent reply
- [ ] Direct route `lightvela/auto` → `glm-5.3-flash`
- [ ] All secrets in 600 files; zero leaks in chat/log/repo
