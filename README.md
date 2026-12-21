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

## Run

```bash
python3 server.py          # listens on 127.0.0.1:20130
```

Optional systemd unit runs it as a service; Chrome is spawned on demand and kept
alive on the CDP port.

## Configuration (env)

| var | default | meaning |
|-----|---------|---------|
| `LV_BRIDGE_PORT` | `20130` | listen port |
| `LV_BOT_ID` | (agent bot id) | TIM user id of the agent bot |
| `LV_INSTANCE_ID` | (instance id) | LightVela instance id |
| `LV_TAB_MATCH` | `lightvela.ai` | URL substring of the tab to drive |
| `CDP_PORT` | `9223` | Chrome remote debugging port |
| `CDP_HTTP` | – | full CDP base URL override |
| `CHROME_BIN` | – | Chrome executable path |
| `CHROME_DIR` | `./chrome` | Chrome user-data-dir owned by the bridge |
| `LV_REPLY_TIMEOUT` | `240` | seconds to wait for the bot reply |
| `LV_QUIET_SECONDS` | `5` | quiet window before a reply is considered final |

## API

```bash
curl -s http://127.0.0.1:20130/v1/chat/completions \
  -H 'content-type: application/json' \
  -d '{"model":"lightvela-agent","messages":[{"role":"user","content":"hello"}]}'
```

`/v1/models` returns a single entry, `lightvela-agent`. Token usage is reported as
zero because TIM does not expose token counts.

## Notes

- No credentials live in this repo; the session and IM files are read from disk
  at runtime and never logged.
- The bridge is only reachable on localhost. Expose it through your own gateway
  (e.g. register it as a custom provider in 9router with prefix `lvagent`).
