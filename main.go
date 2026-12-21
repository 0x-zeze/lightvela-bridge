// Command lightvela-bridge exposes the LightVela web agent as a local
// OpenAI-compatible API by relaying messages over Tencent IM inside a
// headless Chrome driven through CDP.
//
// Requires:
//   - Chrome/Chromium (headless is fine; set CHROME_BIN if not in PATH)
//   - ~/.lightvela/session.env  (BEARER / LC_SESSION / LC_RCE_BROWSER)
//   - a tab on lightvela.ai already logged into the IM SDK
//     (this service re-initialises it from /v1/collaboration/me/im/session)
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

// ---------------------------------------------------------------- config

type config struct {
	home         string
	sessionEnv   string
	imCache      string
	botID        string
	instanceID   string
	cdpHTTP      string
	chromeDir    string
	chromeBin    string
	cdpPort      int
	tabMatch     string
	apiBase      string
	replyTimeout int
	quietSeconds int
	bridgePort   int
}

const sdkURL = "https://cdn.jsdelivr.net/npm/@tencentcloud/chat@3.6.7/index.js"

func envStr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func findChrome() string {
	for _, name := range []string{"google-chrome", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func configFromEnv() *config {
	home := envStr("LV_HOME", filepath.Join(os.Getenv("HOME"), ".lightvela"))
	return &config{
		home:         home,
		sessionEnv:   filepath.Join(home, "session.env"),
		imCache:      filepath.Join(home, "im_session.json"),
		botID:        os.Getenv("LV_BOT_ID"),
		instanceID:   os.Getenv("LV_INSTANCE_ID"),
		cdpHTTP:      os.Getenv("CDP_HTTP"),
		chromeDir:    envStr("CHROME_DIR", "./chrome"),
		chromeBin:    envStr("CHROME_BIN", findChrome()),
		cdpPort:      envInt("CDP_PORT", 9223),
		tabMatch:     envStr("LV_TAB_MATCH", "lightvela.ai"),
		apiBase:      envStr("LV_API_BASE", "https://api.lightvela.ai"),
		replyTimeout: envInt("LV_REPLY_TIMEOUT", 240),
		quietSeconds: envInt("LV_QUIET_SECONDS", 5),
		bridgePort:   envInt("LV_BRIDGE_PORT", 20130),
	}
}

// ------------------------------------------------------- session files

func loadEnvFile(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			env[k] = v
		}
	}
	return env, nil
}

func decodeJSON(r io.Reader) (map[string]any, error) {
	var m map[string]any
	dec := json.NewDecoder(r)
	dec.UseNumber()
	err := dec.Decode(&m)
	return m, err
}

func loadIM(path string) map[string]any {
	f, err := os.Open(path)
	if err != nil {
		return map[string]any{}
	}
	defer f.Close()
	m, err := decodeJSON(f)
	if err != nil {
		return map[string]any{}
	}
	return m
}

func saveIM(path string, m map[string]any) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// freshIM reports whether the cached IM session has a userSig valid for
// more than 5 more minutes.
func freshIM(m map[string]any) bool {
	exp, _ := m["expiresAt"].(string)
	if exp == "" || m["userSig"] == nil {
		return false
	}
	e, err := time.Parse(time.RFC3339, strings.Replace(exp, "Z", "+00:00", 1))
	if err != nil {
		return false
	}
	return time.Until(e) > 5*time.Minute
}

// ------------------------------------------------------------ bridge

type bridge struct {
	cfg *config
	mu  sync.Mutex
}

var jsHTTP = &http.Client{Timeout: 10 * time.Second}

func (b *bridge) refreshIM() (map[string]any, error) {
	env, err := loadEnvFile(b.cfg.sessionEnv)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]any{})
	req, err := http.NewRequest(http.MethodPost, b.cfg.apiBase+"/v1/collaboration/me/im/session", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("authorization", "Bearer "+env["BEARER"])
	req.Header.Set("content-type", "application/json")
	resp, err := jsHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	m, err := decodeJSON(resp.Body)
	if err != nil {
		return nil, err
	}
	if err := saveIM(b.cfg.imCache, m); err != nil {
		return nil, err
	}
	return m, nil
}

func (b *bridge) getIM() (map[string]any, error) {
	m := loadIM(b.cfg.imCache)
	if freshIM(m) {
		return m, nil
	}
	return b.refreshIM()
}

func mustJSON(v any) string {
	j, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(j)
}

// bridgeJS is the in-page client for the Tencent IM SDK.
const bridgeJS = `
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
`

// ---------------------------------------------------------------- CDP

type target struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// chromePort returns the CDP port if Chrome answers on it, else 0.
func (b *bridge) chromePort() int {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", b.cfg.cdpPort))
	if err != nil {
		return 0
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return b.cfg.cdpPort
	}
	return 0
}

// ensureChrome starts our own headless Chrome if it is not running and
// returns the CDP port.
func (b *bridge) ensureChrome() (int, error) {
	if port := b.chromePort(); port != 0 {
		return port, nil
	}
	if b.cfg.chromeBin == "" {
		return 0, fmt.Errorf("no Chrome found: install Chrome/Chromium or set CHROME_BIN")
	}
	if err := os.MkdirAll(b.cfg.chromeDir, 0o755); err != nil {
		return 0, err
	}
	cmd := exec.Command(b.cfg.chromeBin, "--headless=new", "--no-sandbox", "--disable-gpu",
		"--disable-dev-shm-usage", fmt.Sprintf("--remote-debugging-port=%d", b.cfg.cdpPort),
		"--user-data-dir="+b.cfg.chromeDir, "about:blank")
	cmd.Stdout, cmd.Stderr = nil, nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	for i := 0; i < 50; i++ {
		time.Sleep(300 * time.Millisecond)
		if port := b.chromePort(); port != 0 {
			return port, nil
		}
	}
	return 0, fmt.Errorf("chrome did not start")
}

func (b *bridge) cdpBase() (string, error) {
	if b.cfg.cdpHTTP != "" {
		return b.cfg.cdpHTTP, nil
	}
	port, err := b.ensureChrome()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port), nil
}

// ensureTab returns a page target, creating one if none exists and
// cleaning up blank tabs once.
func (b *bridge) ensureTab(base string) (*target, error) {
	resp, err := jsHTTP.Get(base + "/json")
	if err != nil {
		return nil, err
	}
	var targets []target
	err = json.NewDecoder(resp.Body).Decode(&targets)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	var pages []target
	for _, t := range targets {
		if t.Type == "page" {
			pages = append(pages, t)
		}
	}
	for _, t := range pages {
		if strings.Contains(t.URL, b.cfg.tabMatch) {
			return &t, nil
		}
	}
	for _, t := range pages {
		if t.URL == "about:blank" {
			if r, err := jsHTTP.Get(base + "/json/close/" + t.ID); err == nil {
				io.Copy(io.Discard, r.Body)
				r.Body.Close()
			}
		}
	}
	req, err := http.NewRequest(http.MethodPut, base+"/json/new?url=about:blank", nil)
	if err != nil {
		return nil, err
	}
	resp, err = jsHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var page target
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, err
	}
	return &page, nil
}

func (b *bridge) sendCDP(conn *websocket.Conn, msg map[string]any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	return conn.WriteMessage(websocket.TextMessage, data)
}

// readCDP reads until the reply with the wanted id arrives, skipping
// events and other replies.
func readCDP(conn *websocket.Conn, id int, timeout time.Duration) (map[string]any, error) {
	deadline := time.Now().Add(timeout)
	want := strconv.Itoa(id)
	for {
		conn.SetReadDeadline(deadline)
		_, data, err := conn.ReadMessage()
		if err != nil {
			return nil, err
		}
		m, err := decodeJSON(bytes.NewReader(data))
		if err != nil {
			continue
		}
		if n, ok := m["id"].(json.Number); ok && n.String() == want {
			return m, nil
		}
	}
}

// cdpWait polls location.href/readyState on a page websocket until the
// wanted URL is loaded, returning the last state seen.
func (b *bridge) cdpWait(conn *websocket.Conn, urlSubstr string, timeout time.Duration) string {
	end := time.Now().Add(timeout)
	i := 100
	val := ""
	for time.Now().Before(end) {
		i++
		if err := b.sendCDP(conn, map[string]any{
			"id": i, "method": "Runtime.evaluate",
			"params": map[string]any{"expression": "location.href + '|' + document.readyState", "returnByValue": true},
		}); err != nil {
			return val
		}
		m, err := readCDP(conn, i, 30*time.Second)
		if err != nil {
			return val
		}
		res, _ := m["result"].(map[string]any)
		if r, ok := res["result"].(map[string]any); ok {
			val, _ = r["value"].(string)
		}
		if strings.Contains(val, urlSubstr) && strings.HasSuffix(val, "complete") {
			return val
		}
		time.Sleep(time.Second)
	}
	return val
}

func (b *bridge) cdpEval(expr string, timeout time.Duration) (any, error) {
	base, err := b.cdpBase()
	if err != nil {
		return nil, err
	}
	page, err := b.ensureTab(base)
	if err != nil {
		return nil, err
	}
	if page.WebSocketDebuggerURL == "" {
		return nil, fmt.Errorf("no browser tab matching %q on %s", b.cfg.tabMatch, base)
	}
	conn, _, err := websocket.DefaultDialer.Dial(page.WebSocketDebuggerURL, nil)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if !strings.Contains(page.URL, b.cfg.tabMatch) {
		if err := b.sendCDP(conn, map[string]any{"id": 1, "method": "Page.navigate",
			"params": map[string]any{"url": "https://lightvela.ai/"}}); err != nil {
			return nil, err
		}
		state := b.cdpWait(conn, b.cfg.tabMatch, 45*time.Second)
		if !strings.Contains(state, b.cfg.tabMatch) {
			return nil, fmt.Errorf("navigation failed: %s", state)
		}
		time.Sleep(time.Second)
	}
	if err := b.sendCDP(conn, map[string]any{
		"id": 2, "method": "Runtime.evaluate",
		"params": map[string]any{"expression": expr, "awaitPromise": true, "returnByValue": true},
	}); err != nil {
		return nil, err
	}
	m, err := readCDP(conn, 2, timeout)
	if err != nil {
		return nil, err
	}
	res, _ := m["result"].(map[string]any)
	if exc, ok := res["exceptionDetails"]; ok && exc != nil {
		j, _ := json.Marshal(exc)
		s := string(j)
		if len(s) > 500 {
			s = s[:500]
		}
		return nil, fmt.Errorf("%s", s)
	}
	if r, ok := res["result"].(map[string]any); ok {
		return r["value"], nil
	}
	return nil, nil
}

func (b *bridge) ensureLogin(force bool) error {
	if b.cfg.botID == "" {
		return fmt.Errorf("LV_BOT_ID is not set")
	}
	ready := any(nil)
	for i := 0; i < 20; i++ {
		v, err := b.cdpEval("document.readyState", 60*time.Second)
		if err != nil {
			return err
		}
		ready = v
		if v == "complete" {
			break
		}
		time.Sleep(time.Second)
	}
	ok, err := b.cdpEval("typeof window.__lvBridge !== 'undefined'", 60*time.Second)
	if err != nil {
		return err
	}
	if ok != true {
		js := strings.ReplaceAll(bridgeJS, "BOT_ID_PLACEHOLDER", b.cfg.botID)
		js = strings.ReplaceAll(js, "SDK_URL_PLACEHOLDER", sdkURL)
		if _, err := b.cdpEval(js, 60*time.Second); err != nil {
			return err
		}
		ok, err = b.cdpEval("typeof window.__lvBridge !== 'undefined'", 60*time.Second)
		if err != nil {
			return err
		}
		if ok != true {
			return fmt.Errorf("bridge JS injection failed (readyState=%v)", ready)
		}
	}
	aliveVal, err := b.cdpEval("!!(window.__chat && window.__chat.isReady && window.__chat.isReady())", 60*time.Second)
	if err != nil {
		return err
	}
	alive := aliveVal == true
	if alive && !force {
		return nil
	}
	im, err := b.getIM()
	if err != nil {
		return err
	}
	initExpr := func(im map[string]any) string {
		return fmt.Sprintf("window.__lvBridge.init(%v, %s, %s)",
			im["sdkAppId"], mustJSON(im["userId"]), mustJSON(im["userSig"]))
	}
	res, err := b.cdpEval(initExpr(im), 60*time.Second)
	if err != nil {
		return err
	}
	log.Printf("[bridge] login: %v", res)
	readyVal, err := b.cdpEval("!!(window.__chat && window.__chat.isReady && window.__chat.isReady())", 60*time.Second)
	if err != nil {
		return err
	}
	isReady := readyVal == true
	if !isReady {
		im, err = b.refreshIM()
		if err != nil {
			return err
		}
		res, err = b.cdpEval(initExpr(im), 60*time.Second)
		if err != nil {
			return err
		}
		log.Printf("[bridge] login retry: %v", res)
		readyVal, err = b.cdpEval("!!(window.__chat && window.__chat.isReady && window.__chat.isReady())", 60*time.Second)
		if err != nil {
			return err
		}
		isReady = readyVal == true
	}
	code := 0
	if !isReady {
		code = -1
	}
	if _, err := b.cdpEval(fmt.Sprintf("window.__login = {code: %d}; 0", code), 60*time.Second); err != nil {
		return err
	}
	if !isReady {
		return fmt.Errorf("IM login not ready (account kicked offline? close other LightVela sessions)")
	}
	return nil
}

// ------------------------------------------------------------ HTTP API

func randHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf)
}

func openAIResponse(model, content string) map[string]any {
	return map[string]any{
		"id":      "chatcmpl-" + randHex(12),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": content},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func errJSON(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": map[string]any{"message": msg}})
}

func (b *bridge) handleModels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data": []any{map[string]any{
			"id": "lightvela-agent", "object": "model", "owned_by": "lightvela",
		}},
	})
}

func (b *bridge) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func firstN(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func (b *bridge) handleChat(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		errJSON(w, http.StatusBadRequest, "bad json")
		return
	}
	model, _ := body["model"].(string)
	if model == "" {
		model = "lightvela-agent"
	}
	var lines []string
	if msgs, ok := body["messages"].([]any); ok {
		for _, raw := range msgs {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			c := m["content"]
			if c == nil {
				continue
			}
			s := fmt.Sprint(c)
			if s == "" {
				continue
			}
			lines = append(lines, fmt.Sprintf("%v: %s", m["role"], s))
		}
	}
	text := strings.Join(lines, "\n")
	if text == "" {
		errJSON(w, http.StatusBadRequest, "no messages")
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	send := func() (any, error) {
		return b.cdpEval(fmt.Sprintf("window.__lvBridge.send(%s)", mustJSON(text)), 60*time.Second)
	}
	sentTime := func(v any) (json.Number, bool) {
		m, ok := v.(map[string]any)
		if !ok {
			return "", false
		}
		t, ok := m["time"].(json.Number)
		return t, ok
	}

	if err := b.ensureLogin(false); err != nil {
		errJSON(w, http.StatusBadGateway, "bridge error: "+err.Error())
		return
	}
	sent, err := send()
	if err != nil {
		errJSON(w, http.StatusBadGateway, "bridge error: "+err.Error())
		return
	}
	since, hasTime := sentTime(sent)
	if !hasTime && strings.Contains(strings.ToLower(fmt.Sprint(sent)), "kicked") {
		if err := b.ensureLogin(true); err != nil {
			errJSON(w, http.StatusBadGateway, "bridge error: "+err.Error())
			return
		}
		sent, err = send()
		if err != nil {
			errJSON(w, http.StatusBadGateway, "bridge error: "+err.Error())
			return
		}
		since, hasTime = sentTime(sent)
	}
	if !hasTime {
		errJSON(w, http.StatusBadGateway, fmt.Sprintf("send failed: %v", sent))
		return
	}

	deadline := time.Now().Add(time.Duration(b.cfg.replyTimeout) * time.Second)
	lastChange := time.Now()
	type part struct {
		t   float64
		key string
		txt string
	}
	parts := map[string]string{}
	var order []part
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		got, err := b.cdpEval(fmt.Sprintf("window.__lvBridge.poll(%s)", since.String()), 60*time.Second)
		if err != nil {
			errJSON(w, http.StatusBadGateway, "bridge error: "+err.Error())
			return
		}
		arr, _ := got.([]any)
		changed := false
		for _, raw := range arr {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			txt, _ := m["txt"].(string)
			num, _ := m["time"].(json.Number)
			key := num.String() + ":" + firstN(txt, 40)
			if _, seen := parts[key]; !seen {
				parts[key] = txt
				tf, _ := num.Float64()
				order = append(order, part{t: tf, key: key, txt: txt})
				changed = true
			}
		}
		if changed {
			lastChange = time.Now()
		}
		if len(parts) > 0 && time.Since(lastChange) >= time.Duration(b.cfg.quietSeconds)*time.Second {
			break
		}
	}
	if len(parts) == 0 {
		errJSON(w, http.StatusGatewayTimeout, "no reply from LightVela agent within timeout")
		return
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i].t < order[j].t })
	txts := make([]string, len(order))
	for i, p := range order {
		txts[i] = parts[p.key]
	}
	writeJSON(w, http.StatusOK, openAIResponse(model, strings.Join(txts, "\n\n")))
}

func (b *bridge) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", b.handleModels)
	mux.HandleFunc("/health", b.handleHealth)
	mux.HandleFunc("/v1/chat/completions", b.handleChat)
	return mux
}

// --------------------------------------------------------------- ingest

// runIngest is the one-shot helper: accept a POST body and save it to
// ~/.lightvela/gateway_key (600).
func runIngest() {
	out := envStr("LV_INGEST_OUT", filepath.Join(envStr("LV_HOME", filepath.Join(os.Getenv("HOME"), ".lightvela")), "gateway_key"))
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(r.Body)
		body = bytes.TrimSpace(body)
		if err != nil || len(body) == 0 {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, "empty\n")
			return
		}
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.Write(append(body, '\n'))
		f.Close()
		os.Chmod(out, 0o600)
		fmt.Fprintf(w, "ok %d bytes\n", len(body))
	})
	log.Printf("ingest listening on 127.0.0.1:20999 -> %s", out)
	log.Fatal(http.ListenAndServe("127.0.0.1:20999", mux))
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "ingest" {
		runIngest()
		return
	}
	cfg := configFromEnv()
	b := &bridge{cfg: cfg}
	addr := fmt.Sprintf("127.0.0.1:%d", cfg.bridgePort)
	log.Printf("lightvela-bridge listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, b.routes()))
}
