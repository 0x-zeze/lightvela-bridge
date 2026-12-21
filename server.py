#!/usr/bin/env python3
"""
LightVela -> OpenAI-compatible bridge.

Exposes /v1/chat/completions locally and forwards the prompt to the
LightVela agent through Tencent IM, using an always-on Chrome tab that
holds the @tencentcloud/chat SDK session (driven over CDP).

Requires:
  - Chrome/Chromium (headless is fine; set CHROME_BIN if not in PATH)
  - ~/.lightvela/session.env  (BEARER / LC_SESSION / LC_RCE_BROWSER)
  - a tab on lightvela.ai already logged into the IM SDK
    (this service re-initialises it from /v1/collaboration/me/im/session)
"""
import asyncio
import json
import os
import shutil
import time
import uuid

import aiohttp
import websockets
from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse

HOME = os.environ.get('LV_HOME', os.path.expanduser('~/.lightvela'))
SESSION_ENV = f'{HOME}/session.env'
IM_CACHE = f'{HOME}/im_session.json'
BOT_ID = os.environ.get('LV_BOT_ID', '')
INSTANCE_ID = os.environ.get('LV_INSTANCE_ID', '')
CDP_HTTP = os.environ.get('CDP_HTTP')  # optional override
CHROME_DIR = os.environ.get('CHROME_DIR', './chrome')
CHROME_BIN = (os.environ.get('CHROME_BIN')
              or shutil.which('google-chrome') or shutil.which('chromium')
              or shutil.which('chromium-browser') or shutil.which('chrome') or '')
CDP_PORT = int(os.environ.get('CDP_PORT', '9223'))
TAB_MATCH = os.environ.get('LV_TAB_MATCH', 'lightvela.ai')
API_BASE = os.environ.get('LV_API_BASE', 'https://api.lightvela.ai')
REPLY_TIMEOUT = int(os.environ.get('LV_REPLY_TIMEOUT', '240'))
QUIET_SECONDS = int(os.environ.get('LV_QUIET_SECONDS', '5'))
SDK_URL = 'https://cdn.jsdelivr.net/npm/@tencentcloud/chat@3.6.7/index.js'

lock = asyncio.Lock()
app = FastAPI(title='lightvela-bridge')


def load_env():
    env = {}
    with open(SESSION_ENV) as f:
        for line in f:
            line = line.strip()
            if '=' in line and not line.startswith('#'):
                k, v = line.split('=', 1)
                env[k] = v
    return env


def load_im():
    if os.path.exists(IM_CACHE):
        with open(IM_CACHE) as f:
            return json.load(f)
    return {}


def save_im(d):
    with open(IM_CACHE, 'w') as f:
        json.dump(d, f)
    os.chmod(IM_CACHE, 0o600)


async def refresh_im_session():
    env = load_env()
    headers = {
        'authorization': 'Bearer ' + env['BEARER'],
        'content-type': 'application/json',
    }
    async with aiohttp.ClientSession() as s:
        async with s.post(f'{API_BASE}/v1/collaboration/me/im/session', headers=headers, json={}) as r:
            data = await r.json()
    save_im(data)
    return data


async def get_im_session():
    d = load_im()
    exp = d.get('expiresAt')
    fresh = False
    if exp and d.get('userSig'):
        try:
            from datetime import datetime, timezone
            e = datetime.fromisoformat(exp.replace('Z', '+00:00'))
            fresh = (e - datetime.now(timezone.utc)).total_seconds() > 300
        except Exception:
            fresh = False
    if not fresh:
        d = await refresh_im_session()
    return d


BRIDGE_JS = r"""
(() => {
  if (window.__lvBridge) return 'exists';
  const BOT = 'BOT_ID_PLACEHOLDER';
  window.__lvBridge = {
    init: async (appId, userId, userSig) => {
      if (!window.TencentCloudChat) {
        await new Promise((res, rej) => {
          const s = document.createElement('script');
          s.src = 'SDK_URL_PLACEHOLDER';
          s.onload = res; s.onerror = () => rej('sdk load failed');
          document.head.appendChild(s);
        });
      }
      if (window.__chat) { try { await window.__chat.destroy(); } catch (e) {} window.__chat = null; }
      window.__chat = window.TencentCloudChat.create({ SDKAppID: appId });
      try {
        window.__chat.on(window.TencentCloudChat.EVENT.KICKED_OUT, () => { window.__login = {code: -2}; });
      } catch (e) {}
      const r = await window.__chat.login({ userID: userId, userSig: userSig });
      return r && r.data ? (r.data.errorInfo || 'login:' + JSON.stringify(r.data).slice(0, 200)) : 'login:' + JSON.stringify(r).slice(0, 200);
    },
    send: async (text) => {
      if (!window.__chat) return { error: 'not logged in' };
      const msg = window.__chat.createTextMessage({
        to: BOT,
        conversationType: window.TencentCloudChat.TYPES.CONV_C2C,
        payload: { text },
      });
      const r = await window.__chat.sendMessage(msg);
      return r && r.data && r.data.message ? { time: r.data.message.time } : { error: JSON.stringify(r).slice(0, 300) };
    },
    poll: async (since) => {
      if (!window.__chat) return [];
      const r = await window.__chat.getMessageList({ conversationID: 'C2C' + BOT, count: 30 });
      const list = ((r.data && r.data.messageList) || [])
        .filter(m => m.from === BOT && m.time >= since)
        .map(m => ({ time: m.time, txt: ((m._elements || [])).map(el => (el.content && el.content.text) || '').join('') }))
        .filter(m => m.txt)
        .sort((a, b) => a.time - b.time);
      return list;
    }
  };
  return 'installed';
})()
"""


def chrome_port():
    """Return the CDP port if Chrome answers on it, else None."""
    import urllib.request
    try:
        with urllib.request.urlopen(f'http://127.0.0.1:{CDP_PORT}/json/version', timeout=2) as r:
            if r.status == 200:
                return str(CDP_PORT)
    except Exception:
        pass
    return None


def ensure_chrome():
    """Start our own headless Chrome if it is not running. Returns the port."""
    port = chrome_port()
    if port:
        return port
    if not CHROME_BIN:
        raise RuntimeError('no Chrome found: install Chrome/Chromium or set CHROME_BIN')
    import subprocess
    os.makedirs(CHROME_DIR, exist_ok=True)
    subprocess.Popen(
        [CHROME_BIN, '--headless=new', '--no-sandbox', '--disable-gpu',
         '--disable-dev-shm-usage', f'--remote-debugging-port={CDP_PORT}',
         f'--user-data-dir={CHROME_DIR}', 'about:blank'],
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True,
    )
    for _ in range(50):
        time.sleep(0.3)
        port = chrome_port()
        if port:
            return port
    raise RuntimeError('chrome did not start')


def cdp_base():
    if CDP_HTTP:
        return CDP_HTTP
    return f'http://127.0.0.1:{ensure_chrome()}'


async def ensure_tab(base):
    """Return a page target; create one if none exists. Cleanup blank tabs once."""
    async with aiohttp.ClientSession() as s:
        async with s.get(base + '/json') as r:
            targets = await r.json()
        pages = [t for t in targets if t.get('type') == 'page']
        matching = [t for t in pages if TAB_MATCH in (t.get('url') or '')]
        if matching:
            return matching[0]
        for t in pages:
            if (t.get('url') or '') == 'about:blank':
                async with s.get(base + '/json/close/' + t['id']) as r:
                    await r.text()
        async with s.put(base + '/json/new?url=about:blank') as r:
            page = await r.json()
        return page


async def cdp_wait(page_ws, url_substr, timeout=45):
    """Poll location.href/readyState on a page websocket."""
    end = time.time() + timeout
    i = 100
    while time.time() < end:
        i += 1
        await page_ws.send(json.dumps({
            'id': i, 'method': 'Runtime.evaluate',
            'params': {'expression': "location.href + '|' + document.readyState", 'returnByValue': True},
        }))
        while True:
            data = json.loads(await asyncio.wait_for(page_ws.recv(), 30))
            if data.get('id') == i:
                break
        val = ((data.get('result') or {}).get('result') or {}).get('value') or ''
        if url_substr in val and val.endswith('complete'):
            return val
        await asyncio.sleep(1)
    return val


async def cdp_eval(expr, timeout=60):
    base = cdp_base()
    page = await ensure_tab(base)
    if not page or not page.get('webSocketDebuggerUrl'):
        raise RuntimeError(f'no browser tab matching {TAB_MATCH!r} on {base}')
    async with websockets.connect(page['webSocketDebuggerUrl'], max_size=None) as ws:
        if TAB_MATCH not in (page.get('url') or ''):
            await ws.send(json.dumps({'id': 1, 'method': 'Page.navigate',
                                      'params': {'url': 'https://lightvela.ai/'}}))
            state = await cdp_wait(ws, TAB_MATCH)
            if TAB_MATCH not in state:
                raise RuntimeError(f'navigation failed: {state}')
            await asyncio.sleep(1)
        await ws.send(json.dumps({
            'id': 2, 'method': 'Runtime.evaluate',
            'params': {'expression': expr, 'awaitPromise': True, 'returnByValue': True},
        }))
        while True:
            data = json.loads(await asyncio.wait_for(ws.recv(), timeout))
            if data.get('id') != 2:
                continue
            res = data.get('result') or {}
            if res.get('exceptionDetails'):
                raise RuntimeError(json.dumps(res['exceptionDetails'])[:500])
            return (res.get('result') or {}).get('value')


async def ensure_login(force=False):
    if not BOT_ID:
        raise RuntimeError('LV_BOT_ID is not set')
    ready = None
    for _ in range(20):
        ready = await cdp_eval("document.readyState")
        if ready == 'complete':
            break
        await asyncio.sleep(1)
    ok = await cdp_eval("typeof window.__lvBridge !== 'undefined'")
    if not ok:
        js = BRIDGE_JS.replace('BOT_ID_PLACEHOLDER', BOT_ID).replace('SDK_URL_PLACEHOLDER', SDK_URL)
        await cdp_eval(js)
        ok = await cdp_eval("typeof window.__lvBridge !== 'undefined'")
        if not ok:
            raise RuntimeError(f'bridge JS injection failed (readyState={ready})')
    alive = await cdp_eval("!!(window.__chat && window.__chat.isReady && window.__chat.isReady())")
    if alive and not force:
        return
    im = await get_im_session()
    res = await cdp_eval(
        f"window.__lvBridge.init({im['sdkAppId']}, {json.dumps(im['userId'])}, {json.dumps(im['userSig'])})"
    )
    print('[bridge] login:', res, flush=True)
    ready = await cdp_eval("!!(window.__chat && window.__chat.isReady && window.__chat.isReady())")
    if not ready:
        im = await refresh_im_session()
        res = await cdp_eval(
            f"window.__lvBridge.init({im['sdkAppId']}, {json.dumps(im['userId'])}, {json.dumps(im['userSig'])})"
        )
        print('[bridge] login retry:', res, flush=True)
        ready = await cdp_eval("!!(window.__chat && window.__chat.isReady && window.__chat.isReady())")
    await cdp_eval(f"window.__login = {{code: {0 if ready else -1}}}; 0")
    if not ready:
        raise RuntimeError('IM login not ready (account kicked offline? close other LightVela sessions)')


def openai_response(model, content):
    return {
        'id': 'chatcmpl-' + uuid.uuid4().hex[:24],
        'object': 'chat.completion',
        'created': int(time.time()),
        'model': model,
        'choices': [{
            'index': 0,
            'message': {'role': 'assistant', 'content': content},
            'finish_reason': 'stop',
        }],
        'usage': {'prompt_tokens': 0, 'completion_tokens': 0, 'total_tokens': 0},
    }


@app.get('/v1/models')
async def models():
    return {'object': 'list', 'data': [{'id': 'lightvela-agent', 'object': 'model', 'owned_by': 'lightvela'}]}


@app.get('/health')
async def health():
    return {'ok': True}


@app.post('/v1/chat/completions')
async def chat_completions(req: Request):
    body = await req.json()
    model = body.get('model') or 'lightvela-agent'
    msgs = body.get('messages') or []
    text = '\n'.join(f"{m.get('role')}: {m.get('content')}" for m in msgs if m.get('content'))
    if not text:
        return JSONResponse({'error': {'message': 'no messages'}}, status_code=400)
    async with lock:
        try:
            await ensure_login()
            sent = await cdp_eval(f"window.__lvBridge.send({json.dumps(text)})")
            if (not isinstance(sent, dict) or 'time' not in sent) and 'kicked' in str(sent).lower():
                await ensure_login(force=True)
                sent = await cdp_eval(f"window.__lvBridge.send({json.dumps(text)})")
            if not isinstance(sent, dict) or 'time' not in sent:
                return JSONResponse({'error': {'message': f'send failed: {sent}'}}, status_code=502)
            since = sent['time']
            deadline = time.time() + REPLY_TIMEOUT
            last_seen = since
            last_change = time.time()
            parts = {}
            while time.time() < deadline:
                await asyncio.sleep(2)
                got = await cdp_eval(f"window.__lvBridge.poll({since})") or []
                changed = False
                for m in got:
                    key = f"{m['time']}:{m['txt'][:40]}"
                    if key not in parts:
                        parts[key] = m['txt']
                        changed = True
                    if m['time'] > last_seen:
                        last_seen = m['time']
                if changed:
                    last_change = time.time()
                if parts and (time.time() - last_change) >= QUIET_SECONDS:
                    break
            if not parts:
                return JSONResponse({'error': {'message': 'no reply from LightVela agent within timeout'}}, status_code=504)
            content = '\n\n'.join(parts[k] for k in sorted(parts))
            return openai_response(model, content)
        except Exception as e:
            return JSONResponse({'error': {'message': f'bridge error: {e}'}}, status_code=502)


if __name__ == '__main__':
    import uvicorn
    uvicorn.run(app, host='127.0.0.1', port=int(os.environ.get('LV_BRIDGE_PORT', '20130')))
