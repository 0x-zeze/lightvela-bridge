# lightvela-bridge

OpenAI-compatible access to LightVela.

**Focus: the raw model.** The main route talks directly to the LightVela
gateway (`https://token.lightvela.ai/v1`) and returns the model's own output
(`glm-5.3-flash`). The Tencent IM bridge in `main.go` (Go) is an optional
legacy path that drives the full web agent instead.

## Main route: raw model via the LightVela gateway

```
client ──HTTP──> 9router ──HTTPS──> https://token.lightvela.ai/v1 ──> glm-5.3-flash
```

No browser, no IM, no agent layer: the gateway speaks plain OpenAI-compatible
HTTP.

1. **Get the gateway key.** In the LightVela VM it lives in the Hermes `.env`
   (`CUSTOM_API_KEY`), or export it from the dashboard. Store it in a
   `chmod 600` file and never paste it into chat.

2. **Register the provider node** in 9router (`prefix=lightvela`,
   `baseUrl=https://token.lightvela.ai/v1`):

   ```bash
   TOKEN=$(python3 -c "import hashlib,os;print(hashlib.sha256((open(os.path.expanduser('~/.9router/machine-id')).read().strip()+'9r-cli-auth'+open(os.path.expanduser('~/.9router/auth/cli-secret')).read().strip()).encode()).hexdigest()[:16])")
   H=(-H "x-9r-cli-token: $TOKEN" -H 'content-type: application/json')

   curl -s -X POST http://127.0.0.1:20128/api/provider-nodes "${H[@]}" \
     -d '{"name":"LightVela","prefix":"lightvela","baseUrl":"https://token.lightvela.ai/v1","type":"openai-compatible","apiType":"chat"}'
   ```

3. **Create the connection** with the gateway key, then test it:

   ```bash
   curl -s -X POST http://127.0.0.1:20128/api/providers "${H[@]}" \
     -d '{"provider":"<node.id>","name":"LightVela","apiKey":"<gateway-key>"}'
   curl -s -X POST http://127.0.0.1:20128/api/providers/<connection.id>/test "${H[@]}"
   # → {"valid":true,"stage":"ok"}
   ```

4. **Register the model** with the raw id (no prefix), `type: llm` and the caps:

   ```bash
   curl -s -X POST http://127.0.0.1:20128/api/models/custom "${H[@]}" \
     -d '{"providerAlias":"<node.id>","id":"auto","name":"LightVela Auto","type":"llm","caps":{"contextWindow":1000000,"maxOutput":65536}}'
   ```

   The id is registered raw because 9router adds the prefix itself: calling
   `lightvela/auto` resolves to model id `auto`. Registering `lightvela/auto`
   would double the prefix and yield 503.

5. **Verify** with a client key:

   ```bash
   curl -s http://127.0.0.1:20128/v1/chat/completions \
     -H "Authorization: Bearer $CLIENT_KEY" -H 'content-type: application/json' \
     -d '{"model":"lightvela/auto","messages":[{"role":"user","content":"ping"}]}'
   # → "model": "glm-5.3-flash"
   ```

   The body may end with `data: [DONE]`; parse with
   `json.JSONDecoder().raw_decode`. The key is shown masked in the UI; read the
   full value from the DB or the creation response and keep it in a 600 file.

## Optional legacy path: IM agent bridge

`main.go` exposes the full LightVela web agent (not the raw model) as a local
OpenAI-compatible API by relaying messages over Tencent IM inside a headless
Chrome driven through CDP:

```
client ──HTTP──> bridge (127.0.0.1:20130) ──CDP──> Chrome tab on lightvela.ai
                        │                              │
                        │                    @tencentcloud/chat SDK
                        │                              │
                        └──────── reply ◄──── TIM C2C ── bot (LightVela agent)
```

Use it only if you need the agent's tools and VM context; it is slower than the
raw route, reports zero token usage, and depends on the IM session (another
login with the same account can kick it offline; the bridge re-logins and
retries once).

Setup: put the web session in `~/.lightvela/session.env` (600) with `BEARER`,
`LC_SESSION`, `LC_RCE_BROWSER`, `API`, then:

```bash
go build -o lightvela-bridge .
LV_BOT_ID=<bot-id> LV_INSTANCE_ID=<instance-id> ./lightvela-bridge
curl -s http://127.0.0.1:20130/health      # {"ok":true}
curl -s http://127.0.0.1:20130/v1/models    # [{"id":"lightvela-agent",...}]
```

Register it in 9router like the raw route, with prefix `lvagent`, upstream
`http://127.0.0.1:20130/v1`, and model id `lightvela-agent` (raw, no prefix).

## Files

- `main.go` — legacy IM bridge (Go): `/health`, `/v1/models`,
  `/v1/chat/completions`, plus the `ingest` subcommand
- `main_test.go` — handler, IM-expiry and live-CDP tests (`go test ./...`)
- `go.mod` / `go.sum` — module `github.com/0x-zeze/lightvela-bridge`
  (only dependency: `gorilla/websocket`)

`./lightvela-bridge ingest` is the optional one-shot helper (listens on
`127.0.0.1:20999`, writes a POST body to a 600 file, default
`~/.lightvela/gateway_key`).

## Configuration (bridge env)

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

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| 503 on the model | double prefix (`lightvela/lightvela/auto`) | register the raw id `auto` |
| 401 on `/v1/models` | client key vs gateway key mixed up | `sk-<machineId>-...` is a 9router client key |
| `Extra data` when parsing | trailing `data: [DONE]` | `raw_decode` |
| `Missing API key` on `oc/*` | provider has no credentials | upstream empty, not a config bug |
| `SDK not ready ... kicked offline` | another LightVela session logged in with the same IM account | close the other session; the bridge re-logins and retries once |
| `chrome did not start` | `DevToolsActivePort` not written in user-data-dir | probe `GET /json/version` instead of the file |
| All tabs `about:blank` | `/json/new?url=` does not navigate in headless | navigate via CDP `Page.navigate`, wait for `readyState complete` |
| `bridge JS injection failed` | injection landed in a context replaced by navigation | wait for the page to settle, then inject |
| `debug/exec` → 502 | envd stream error | use `tat/session`, IM, or rescue_export |
| `usage` is 0 | IM reports no token counts | expected on the bridge |

## Final checklist

Raw route:

- [ ] gateway key stored in a 600 file, never in chat
- [ ] provider node `lightvela` → `https://token.lightvela.ai/v1`
- [ ] connection test `valid:true`
- [ ] custom model raw id `auto`, caps 1000000 / 65536
- [ ] `lightvela/auto` answered by `glm-5.3-flash`

Legacy bridge (optional):

- [ ] `session.env` valid → `/auth/session` OK
- [ ] `im_session.json` present (600), `userSig` fresh
- [ ] `/health` ok, `/v1/models` → `lightvela-agent`
- [ ] E2E through 9router returns the agent reply

## Notes

- No credentials live in this repo; session and IM files are read from disk at
  runtime and never logged.
- Keep secrets in `chmod 600` files and share only the path.
