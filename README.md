# lightvela-bridge

OpenAI-compatible access to LightVela.

Two routes, one repo:

| Route | What you get | Transport |
|---|---|---|
| **Raw model (primary)** | the model's own output (`glm-5.3-flash`), plain OpenAI HTTP | `https://token.lightvela.ai/v1` |
| **IM agent bridge (legacy, optional)** | the full LightVela web agent + its VM tools | `main.go` → headless Chrome → Tencent IM |

```
RAW MODEL ROUTE
  client ──HTTP──> 9router ──HTTPS──> https://token.lightvela.ai/v1 ──> glm-5.3-flash

IM AGENT BRIDGE (optional)
  client ──HTTP──> bridge (127.0.0.1:20130) ──CDP──> Chrome tab on lightvela.ai
                          │                              │
                          │                    @tencentcloud/chat SDK
                          │                              │
                          └──────── reply ◄──── TIM C2C ── bot (LightVela agent)
```

No browser, no IM, no agent layer is needed for the raw route: the gateway
speaks plain OpenAI-compatible HTTP.

---

## Contents

1. [Raw model route](#1-raw-model-route)
   - [1.1 Get the gateway key](#11-get-the-gateway-key)
   - [1.2 Verify the key directly](#12-verify-the-key-directly)
2. [Register the key in 9router](#2-register-the-key-in-9router)
   - [2.1 CLI token](#21-cli-token)
   - [2.2 Provider node](#22-provider-node)
   - [2.3 Connection + test](#23-connection--test)
   - [2.4 Custom model](#24-custom-model)
   - [2.5 Client key + end-to-end test](#25-client-key--end-to-end-test)
   - [2.6 Rotate the key](#26-rotate-the-key)
   - [2.7 Multiple accounts / failover](#27-multiple-accounts--failover)
3. [Legacy IM agent bridge](#3-legacy-im-agent-bridge)
4. [Troubleshooting](#4-troubleshooting)
5. [Final checklist](#5-final-checklist)
6. [Security notes](#6-security-notes)
7. [Repository layout](#7-repository-layout)

---

## 1. Raw model route

### 1.1 Get the gateway key

**Where the key lives:** in the LightVela VM, Hermes stores it in
`/home/agentuser/.hermes/.env` (or `$HERMES_HOME/.env`) as `CUSTOM_API_KEY`.
The gateway base URL is `CUSTOM_BASE_URL` (default
`https://token.lightvela.ai/v1`).

**Key shapes (useful for telling keys apart):**

| Key | Prefix | Length | Where it works |
|---|---|---|---|
| LightVela gateway key | `sk-` | **95** chars | `https://token.lightvela.ai/v1` |
| 9router client key | `sk-` | **35** chars (`sk-<16hex>-<6hex>-<8hex>`) | `http://127.0.0.1:20128/v1` |

Using a 9router client key against `token.lightvela.ai` returns
`401 invalid bearer token`.

**Path A — you have a shell in the VM.** Run
[`scripts/get_lightvela_gateway_key.sh`](scripts/get_lightvela_gateway_key.sh).
It reads `CUSTOM_API_KEY` + `CUSTOM_BASE_URL` from the Hermes `.env`, writes
the key to `/tmp/gateway_key` (`chmod 600`), and verifies it. The key itself is
never printed.

```bash
bash scripts/get_lightvela_gateway_key.sh
# LIGHTVELA_KEY_PATH=/tmp/gateway_key
# KEY_LENGTH=95
# KEY_PREFIX=sk-
# LIGHTVELA_BASE_URL=https://token.lightvela.ai/v1
# LIGHTVELA_MODELS_STATUS=200
# LIGHTVELA_CHAT_STATUS=200
# LIGHTVELA_CHAT_MODEL=glm-5.3-flash
# LIGHTVELA_CHAT_CONTENT='OK'
```

If the key is not found, search other `.env` locations:

```bash
grep -rls 'CUSTOM_API_KEY' ~ /home/agentuser/.hermes /root/.hermes 2>/dev/null
```

**Path B — no shell, but you have a LightVela console cookie.** Use the
console's `debug/exec` endpoint to run a command inside the VM:

```bash
curl -s -X POST "https://api.lightvela.ai/v1/instances/<BOT_ID>/debug/exec" \
  -H "Cookie: <console_cookie>" -H 'Content-Type: application/json' \
  -d '{"command":"id"}'
# {"code":"OK","data":{"status":"SUCCESS","exit_code":0,"output":"uid=1001(agentuser) ..."}}
```

The command output is in `data.output` (or `data.stdout`). Read the key without
echoing it into chat:

```bash
curl -s -X POST "https://api.lightvela.ai/v1/instances/<BOT_ID>/debug/exec" \
  -H "Cookie: <console_cookie>" -H 'Content-Type: application/json' \
  -d '{"command":"grep -h ^CUSTOM_API_KEY= /home/agentuser/.hermes/.env | cut -d= -f2-"}'
```

Write the value straight into a `chmod 600` file; never paste it into chat or
logs.

**Path C — fallback: the `rescue_export` worker action.** From the console API:

```bash
curl -s -X POST https://api.lightvela.ai/api/worker-actions \
  -H "Cookie: <console_cookie>" -H 'Content-Type: application/json' \
  -d '{"bot_id":"<BOT_ID>","action":"rescue_export","params":{"archive_mode":"hermes","remote_paths":["/home/agentuser/.hermes"]}}'

# poll until the archive has a DownloadURL
curl -s "https://api.lightvela.ai/api/worker-actions?bot_id=<BOT_ID>&action=rescue_export" \
  -H "Cookie: <console_cookie>"
```

Download the zip from `Archive.DownloadURL` and read `.env` from it.
`rescue_export` is the slowest and least reliable path (it can fail with a
download error or a TAT timeout); prefer `debug/exec` when it responds.

Other console endpoints tried and found unavailable: `/v1/instances/{id}/file`,
`/files/list`, `/fs` → `404 route_not_allowed`.
`/v1/instances/{id}/tat/session` (`POST {"skipAgentSdkEnsure":true}`) → 200
returning a terminal `wsUrl` + `sessionId`, but it is not used for exec.

### 1.2 Verify the key directly

```bash
KEY="$(cat /tmp/gateway_key)"   # never echo the key

curl -s https://token.lightvela.ai/v1/models \
  -H "Authorization: Bearer $KEY"

curl -s https://token.lightvela.ai/v1/chat/completions \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"reply with exactly: OK"}],"max_tokens":4000}'
```

`GET /v1/models` returns `auto`, `deepseek-v4-pro-202606`, `ep-hyasr3`.
Model `auto` is answered by `glm-5.3-flash`.

Notes:

- Responses can carry trailing bytes (`\n\ndata: [DONE]\n\n`), so parse with
  `json.JSONDecoder().raw_decode(...)` instead of `json.loads`.
- Reasoning models need `max_tokens >= 4000`; otherwise you get
  `finish_reason: "length"` with empty content.
- `GET /v1/models` does not consume quota; `chat/completions` does.

---

## 2. Register the key in 9router

Local 9router in this setup: `http://127.0.0.1:20128`, data dir
`/root/.9router`, service `9router.service`.

### 2.1 CLI token

All admin endpoints accept `x-9r-cli-token`:

```bash
TOKEN=$(python3 -c "import hashlib;print(hashlib.sha256((open('$HOME/.9router/machine-id').read().strip()+'9r-cli-auth'+open('$HOME/.9router/auth/cli-secret').read().strip()).encode()).hexdigest()[:16])")
H=(-H "x-9r-cli-token: $TOKEN" -H 'content-type: application/json')
```

If `~/.9router/auth/cli-secret` does not exist yet, trigger it once with:

```bash
node -e "require('/usr/local/lib/node_modules/9router/src/cli/api/client.js')"
```

### 2.2 Provider node

```bash
curl -s -X POST http://127.0.0.1:20128/api/provider-nodes "${H[@]}" \
  -d '{"name":"LightVela","prefix":"lightvela","baseUrl":"https://token.lightvela.ai/v1","type":"openai-compatible","apiType":"chat"}'
# → node.id (openai-compatible-chat-<uuid>)
```

### 2.3 Connection + test

```bash
curl -s -X POST http://127.0.0.1:20128/api/providers "${H[@]}" \
  -d "{\"provider\":\"<node.id>\",\"name\":\"LightVela\",\"apiKey\":\"$KEY\"}"
# → connection.id

curl -s -X POST http://127.0.0.1:20128/api/providers/<connection.id>/test "${H[@]}"
# → {"valid":true,"error":null,"stage":"ok","refreshed":false}

curl -s http://127.0.0.1:20128/api/providers/<connection.id>/models "${H[@]}"
```

### 2.4 Custom model

The gateway already advertises `auto`, `deepseek-v4-pro-202606` and `ep-hyasr3`
in `GET /v1/models`, so `lightvela/auto` usually appears without a custom model.
Register one only if it is missing:

```bash
curl -s -X POST http://127.0.0.1:20128/api/models/custom "${H[@]}" \
  -d '{"providerAlias":"<node.id>","id":"auto","name":"LightVela Auto","type":"llm","caps":{"contextWindow":1000000,"maxOutput":65536}}'
```

- `id` must be the **raw** gateway model id, **without** the prefix: 9router adds
  `lightvela/` itself. Registering `lightvela/auto` doubles the prefix and
  yields `503 model_not_found`.
- Clear a cooldown:
  `POST /api/models/availability {"action":"clearCooldown","provider":"<node.id>","model":"auto"}`
- Delete:
  `DELETE /api/models/custom?providerAlias=<node.id>&id=<id>&type=llm`
- List: `GET /api/models/custom`

### 2.5 Client key + end-to-end test

```bash
curl -s -X POST http://127.0.0.1:20128/api/keys "${H[@]}" -d '{"name":"hermes-key"}'
# the API response is masked (sk-xxx...xxx) — that is normal
```

Read the full key from the local DB (the `sqlite3` CLI may not be installed;
use the Python module):

```bash
python3 -c "import sqlite3,os;print(sqlite3.connect('file:'+os.path.expanduser('~/.9router/db/data.sqlite')+'?mode=ro',uri=True).execute(\"SELECT key FROM apiKeys WHERE name='hermes-key'\").fetchone()[0])" > /tmp/9r_key
chmod 600 /tmp/9r_key
```

```bash
curl -s http://127.0.0.1:20128/v1/chat/completions \
  -H "Authorization: Bearer $(cat /tmp/9r_key)" -H 'content-type: application/json' \
  -d '{"model":"lightvela/auto","messages":[{"role":"user","content":"reply with exactly: OK"}],"max_tokens":4000}'
# → "model": "glm-5.3-flash", content "OK"
```

### 2.6 Rotate the key

[`scripts/setup_9router_lightvela.sh`](scripts/setup_9router_lightvela.sh)
does the whole rotation: reads the key from a `chmod 600` file, finds the
`LightVela` connection, `PUT /api/providers/<id> {"apiKey": ...}`, tests it,
does a live `lightvela/auto` call, and optionally sets `STRIX_LLM`.

```bash
bash scripts/setup_9router_lightvela.sh /path/to/gateway_key
SET_STRIX=1 bash scripts/setup_9router_lightvela.sh   # also set STRIX_LLM=openai/lightvela/auto
```

### 2.7 Multiple accounts / failover

Create a second connection on the same node (e.g. name `LightVela-2`) with the
second account's gateway key. 9router keeps using the first connection and
fails over only when it is rate-limited or errors — a successful test of
`lightvela/auto` still lands on the first account, so the second one stays
standby. Check usage per key on the LightVela side to confirm which account
served a request.

Each LightVela account has its own quota. When an account runs out the gateway
answers:

```json
{"error":{"message":"用户额度不足, 剩余额度: ￥0.000000","type":"new_api_error","code":"insufficient_user_quota"}}
```

→ HTTP 403 `insufficient_user_quota`. Top up that account or let 9router fail
over to the next one.

---

## 3. Legacy IM agent bridge

`main.go` exposes the full LightVela **web agent** (not the raw model) as a
local OpenAI-compatible API by relaying messages over Tencent IM inside a
headless Chrome driven through CDP.

Use it only if you need the agent's tools and VM context. It is slower than the
raw route, reports zero token usage, and depends on the IM session (another
login with the same account can kick it offline; the bridge re-logins and
retries once).

### Setup

Put the web session in `~/.lightvela/session.env` (chmod 600) with `BEARER`,
`LC_SESSION`, `LC_RCE_BROWSER`, `API`, then:

```bash
go build -o lightvela-bridge .
LV_BOT_ID=<bot-id> LV_INSTANCE_ID=<instance-id> ./lightvela-bridge
curl -s http://127.0.0.1:20130/health      # {"ok":true}
curl -s http://127.0.0.1:20130/v1/models    # [{"id":"lightvela-agent",...}]
```

Register it in 9router like the raw route, with prefix `lvagent`, upstream
`http://127.0.0.1:20130/v1`, and model id `lightvela-agent` (raw, no prefix).

### Configuration (bridge env)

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
| `LV_INGEST_OUT` | `$LV_HOME/gateway_key` | output file for the `ingest` subcommand |

`./lightvela-bridge ingest` is the optional one-shot helper (listens on
`127.0.0.1:20999`, writes a POST body to a 600 file).

---

## 4. Troubleshooting

### Raw route

| Symptom | Cause | Fix |
|---|---|---|
| `503 model_not_found` for `lightvela/lightvela/auto` | double prefix | register the raw id `auto` |
| `401 invalid bearer token` on `token.lightvela.ai` | a 9router client key (35 chars) was used instead of the gateway key (95 chars) | use `CUSTOM_API_KEY` from the Hermes `.env` |
| `403 insufficient_user_quota` | LightVela account credit exhausted | top up in the LightVela dashboard, or add a second account and let 9router fail over |
| `finish_reason:"length"`, empty content | reasoning consumed the tokens | `max_tokens >= 4000` |
| `json.loads` → `Extra data` | trailing `data: [DONE]` | use `json.JSONDecoder().raw_decode` |
| `Missing API key` on `oc/*` | provider has no credentials configured | upstream config issue, not a bridge bug |
| Key shown masked (`sk-xxx...xxx`) | the API masks keys on purpose | read the full value from the 9router DB (`apiKeys`) |
| All but one model rejected | the gateway opens one channel per key | expected; use the live model |
| `debug/exec` → 500 `DEBUG_EXEC_FAILED` | endpoint was down on 2026-12-21 and working again on 2026-12-24 | retry; fall back to `rescue_export` |
| `rescue_export` → `stage=download ... exit_code=56` or `导出等待超时` | download failure / TAT timeout | use `debug/exec` instead |

### 9router

| Symptom | Cause | Fix |
|---|---|---|
| `/api/*` → 401 with the CLI token | wrong header | `x-9r-cli-token: sha256(machine-id + "9r-cli-auth" + auth/cli-secret)[:16]` |
| `auth/cli-secret` missing | the CLI API was never used | `node -e "require('/usr/local/lib/node_modules/9router/src/cli/api/client.js')"` |
| connection unavailable though the gateway is healthy | cooldown lock | `POST /api/models/availability {"action":"clearCooldown","provider":"<node.id>","model":"auto"}` then test again |
| `lightvela/auto` → 404 / `model_not_found` | prefix mismatch (case-sensitive) or model not listed yet | check `GET /v1/models` for `lightvela/auto`; otherwise register the raw id `auto` |
| `connection 'LightVela' not found` | node/connection deleted | recreate with sections 2.2–2.3 |
| `npm -g` permission denied | global dir not owned by user | `sudo -n npm install -g 9router` |
| Remote login: "Default password must be changed" | `hasPassword` is still false | log in on localhost with the default password, then set a password |
| Locked out after overwriting the password file | the session was not verified first | `POST /api/auth/reset-password` with `x-9r-cli-token` from localhost (resets to null), log in with the default, set again |
| Tunnel 530 / dead URL | the external tunnel died | use the built-in `POST /api/tunnel/enable` |
| Server dies while probing the CLI | process-group kill | restart with `setsid` |

### Legacy bridge

| Symptom | Cause | Fix |
|---|---|---|
| `SDK not ready ... kicked offline` | another LightVela session logged in with the same IM account | close the other session; the bridge re-logins and retries once |
| `chrome did not start` | `DevToolsActivePort` not written in the user-data-dir | probe `GET /json/version` instead of the file |
| All tabs `about:blank` | `/json/new?url=` does not navigate in headless | navigate via CDP `Page.navigate`, wait for `readyState complete` |
| `bridge JS injection failed` | injection landed in a context replaced by navigation | wait for the page to settle, then inject |
| `usage` is 0 | IM reports no token counts | expected on the bridge |
| `lightvela-bridge.service` dead | legacy service retired (IM session expired) | not needed — use the raw gateway route |

---

## 5. Final checklist

Raw route:

- [ ] gateway key stored in a `chmod 600` file, never in chat or logs
- [ ] provider node `lightvela` → `https://token.lightvela.ai/v1`
- [ ] connection test `{"valid":true}`
- [ ] custom model raw id `auto`, caps 1000000 / 65536
- [ ] `lightvela/auto` answered by `glm-5.3-flash`
- [ ] (optional) `STRIX_LLM="openai/lightvela/auto"` in `.strix.env`

Legacy bridge (optional):

- [ ] `session.env` valid → `/auth/session` OK
- [ ] `im_session.json` present (600), `userSig` fresh
- [ ] `/health` ok, `/v1/models` → `lightvela-agent`
- [ ] E2E through 9router returns the agent reply

---

## 6. Security notes

- No credentials live in this repo. Session and IM files are read from disk at
  runtime and never logged.
- Keep secrets in `chmod 600` files and share only the path.
- Never paste a gateway key or console cookie into chat, issues, or commit
  messages.
- The scripts only print the key's length and its first 3 characters.

---

## 7. Repository layout

- `main.go` — legacy IM bridge (Go): `/health`, `/v1/models`,
  `/v1/chat/completions`, plus the `ingest` subcommand
- `main_test.go` — handler, IM-expiry and live-CDP tests (`go test ./...`)
- `go.mod` / `go.sum` — module `github.com/0x-zeze/lightvela-bridge`
  (only dependency: `gorilla/websocket`)
- `scripts/get_lightvela_gateway_key.sh` — find + verify the gateway key on the
  LightVela VM
- `scripts/setup_9router_lightvela.sh` — register / rotate the key in 9router
  (and optionally set `STRIX_LLM`)
