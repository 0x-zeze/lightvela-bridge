package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testBridge(t *testing.T) *bridge {
	t.Helper()
	cfg := configFromEnv()
	cfg.chromeDir = t.TempDir()
	cfg.cdpPort = 9444
	cfg.tabMatch = "about:blank"
	cfg.imCache = t.TempDir() + "/im_session.json"
	cfg.sessionEnv = t.TempDir() + "/session.env"
	return &bridge{cfg: cfg}
}

func TestHandlers(t *testing.T) {
	b := testBridge(t)
	srv := httptest.NewServer(b.routes())
	defer srv.Close()

	get := func(path string) (int, string) {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		json.NewDecoder(resp.Body).Decode(&m)
		out, _ := json.Marshal(m)
		return resp.StatusCode, string(out)
	}

	if code, body := get("/health"); code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("health: %d %s", code, body)
	}
	if code, body := get("/v1/models"); code != 200 || !strings.Contains(body, "lightvela-agent") {
		t.Fatalf("models: %d %s", code, body)
	}

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty messages should be 400, got %d", resp.StatusCode)
	}
}

// TestCDPEval exercises the CDP machinery end to end against a real
// headless Chrome: launch, tab discovery, websocket eval, awaitPromise.
func TestCDPEval(t *testing.T) {
	if findChrome() == "" {
		t.Skip("no Chrome installed")
	}
	b := testBridge(t)

	v, err := b.cdpEval("1+1", 20*time.Second)
	if err != nil {
		t.Fatalf("cdpEval: %v", err)
	}
	if fmt.Sprint(v) != "2" {
		t.Fatalf("1+1 = %v, want 2", v)
	}

	v, err = b.cdpEval("new Promise(r => setTimeout(() => r('promised'), 100))", 20*time.Second)
	if err != nil {
		t.Fatalf("cdpEval promise: %v", err)
	}
	if v != "promised" {
		t.Fatalf("promise = %v, want promised", v)
	}

	// same chrome/tab reused on the second call
	if port := b.chromePort(); port != b.cfg.cdpPort {
		t.Fatalf("chrome port %d, want %d", port, b.cfg.cdpPort)
	}
}

func TestFreshIM(t *testing.T) {
	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	if !freshIM(map[string]any{"expiresAt": future, "userSig": "x"}) {
		t.Fatal("future expiry should be fresh")
	}
	if freshIM(map[string]any{"expiresAt": past, "userSig": "x"}) {
		t.Fatal("past expiry should be stale")
	}
	if freshIM(map[string]any{"userSig": "x"}) {
		t.Fatal("missing expiry should be stale")
	}
	if freshIM(map[string]any{"expiresAt": future}) {
		t.Fatal("missing userSig should be stale")
	}
}
