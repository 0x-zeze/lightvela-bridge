# lightvela-bridge

OpenAI-compatible facade that turns a web-only chat agent (LightVela) into a local
`/v1/chat/completions` API by relaying messages over Tencent IM (TIM) inside a
headless Chrome driven through CDP.

```
client ──HTTP──> bridge (127.0.0.1:20130) ──CDP──> Chrome tab on lightvela.ai
                        │                              │
                        │                    @tencentcloud/chat SDK
                        │                              │
                        └──────── reply ◄──── TIM C2C ── bot (LightVela agent)
```

## Why

LightVela's chat runs through Tencent IM / TAT, not a plain REST endpoint, so a
normal HTTP replay does not work. The bridge drives the actual IM SDK in a real
browser tab (via CDP), sends the prompt as a C2C message to the agent bot, waits
for its reply, and returns it in OpenAI response shape.

## Files

- `server.py` — FastAPI bridge: `/health`, `/v1/models`, `/v1/chat/completions`
- `ingest.py` — optional one-shot ingest helper (writes a POST body to a 600 file)

## Requirements

- Python: `fastapi`, `uvicorn`, `aiohttp`, `websockets`
- Chrome/Chromium binary reachable by CDP (headless is fine)
- A LightVela web session (bearer + `lc_session` / `lc_rce_browser` cookies) in
  `~/.lightvela/session.env`, used once to mint the IM credentials
  (`/v1/collaboration/me/im/session`) cached in `~/.lightvela/im_session.json` (600)
- The IM bot user id and instance id of the target agent

## Credential rules (mandatory)

- Secrets never go through chat. Keep them in files with `chmod 600`; share only
  the path.
- Files the bridge reads at runtime:
  - `session.env` → `BEARER`, `LC_SESSION`, `LC_RCE_BROWSER`, `API`
  - `im_session.json` → `sdkAppId`, `userId`, `userSig` (cached, expires)
  - `gateway_key` → LightVela gateway key (direct route only)
- Never print the contents of these files to logs or chat.

## Quick start (tutorial)

1. **Session** — put the LightVela web session in `session.env` (600):
   `BEARER`, `LC_SESSION`, `LC_RCE_BROWSER`, `API`. Verify:
   ```bash
   set -a; . path/to/session.env; set +a
   curl -s "$API/auth/session" \
     -H "authorization: Bearer $BEARER" \
     -H "cookie: lc_session=$LC_SESSION; lc_rce_browser=$LC_RCE_BROWSER"
   # → user data
   ```

2. **IM credentials** — automatic. The bridge calls
   `POST /v1/collaboration/me/im/session` once and caches `im_session.json` (600);
   it refreshes when `userSig` expires.

3. **Run**:
   ```bash
   LV_BOT_ID=<bot-id> LV_INSTANCE_ID=<instance-id> python3 server.py
   curl -s http://127.0.0.1:20130/health      # {"ok":true}
   curl -s http://127.0.0.1:20130/v1/models    # [{"id":"lightvela-agent",...}]
   ```
   Or install the systemd unit below.

4. **Register in 9router** (prefix `lvagent`, upstream `http://127.0.0.1:20130/v1`):
   ```bash
   TOKEN=$(python3 -c "import hashlib,os;print(hashlib.sha256((open(os.path.expanduser('~/.9router/machine-id')).read().strip()+'9r-cli-auth'+open(os.path.expanduser('~/.9router/auth/cli-secret')).read().strip()).encode()).hexdigest()[:16])")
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

5. **Verify E2E**:
   ```bash
   curl -s http://127.0.0.1:20128/v1/chat/completions \
     -H "Authorization: Bearer $CLIENT_KEY" -H 'content-type: application/json' \
     -d '{"model":"lvagent/lightvela-agent","messages":[{"role":"user","content":"ping"}]}'
   ```
   The body may end with `data: [DONE]`; parse with
   `json.JSONDecoder().raw_decode`. `usage` tokens are 0 because IM does not
   report token counts.

## Configuration (env)

| var | default | meaning |
|-----|---------|---------|
| `LV_BRIDGE_PORT` | `20130` | listen port |
| `LV_BOT_ID` | (required) | TIM user id of the agent bot |
| `LV_INSTANCE_ID` | (required) | LightVela instance id |
| `LV_TAB_MATCH` | `lightvela.ai` | URL substring of the tab to drive |
| `CDP_PORT` | `9223` | Chrome remote debugging port |
| `CDP_HTTP` | – | full CDP base URL override |
| `CHROME_BIN` | first Chrome in PATH | Chrome executable path |
| `CHROME_DIR` | `./chrome` | Chrome user-data-dir owned by the bridge |
| `LV_HOME` | `~/.lightvela` | dir holding `session.env` / `im_session.json` |
| `LV_API_BASE` | `https://api.lightvela.ai` | LightVela API base override |
| `LV_REPLY_TIMEOUT` | `240` | seconds to wait for the bot reply |
| `LV_QUIET_SECONDS` | `5` | quiet window before a reply is considered final |

## systemd unit

```ini
# /etc/systemd/system/lightvela-bridge.service
[Unit]
Description=LightVela IM bridge (OpenAI-compatible facade on 127.0.0.1:20130)
After=network-online.target

[Service]
Type=simple
WorkingDirectory=/path/to/lightvela-bridge
ExecStart=/usr/bin/python3 /path/to/lightvela-bridge/server.py
Environment=LV_BOT_ID=...
Environment=LV_INSTANCE_ID=...
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```bash
systemctl daemon-reload && systemctl enable --now lightvela-bridge
```

Headless Chrome is spawned on demand on CDP port `9223` and kept alive.

## API

```bash
curl -s http://127.0.0.1:20130/v1/chat/completions \
  -H 'content-type: application/json' \
  -d '{"model":"lightvela-agent","messages":[{"role":"user","content":"hello"}]}'
```

`/v1/models` returns a single entry, `lightvela-agent`. Token usage is reported as
zero because TIM does not expose token counts.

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
| `SDK not ready ... kicked offline` | Another LightVela session logged in with the same IM account | Close the other session; the bridge re-logins and retries once |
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

## Notes

- No credentials live in this repo; the session and IM files are read from disk
  at runtime and never logged.
- The bridge is only reachable on localhost. Expose it through your own gateway
  (e.g. register it as a custom provider in 9router with prefix `lvagent`).
