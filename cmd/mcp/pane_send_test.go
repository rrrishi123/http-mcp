package main

// pane_send is thin by CONTRACT, so thinness is what these tests pin:
//   t1 golden     — the verb produces the byte-identical request an http_request
//                   with the same body would (method, path, headers, body).
//   t2 verdict    — a rail denial from the hub arrives in the result UNTOUCHED.
//   t3 no actor   — no HTTP_MCP_ACTOR => no X-8-Actor header (undeclared caller).
//   t4 no hub     — no hub argument and no HTTP_MCP_HUB => the verb refuses; it
//                   never defaults, because a bare %N is per tmux server.
// Hermetic: httptest only.

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type seenReq struct {
	Method, Path, Actor, CType, Body string
}

// hubStub records exactly what reached /panes/send and answers with a fixed reply.
func hubStub(t *testing.T, reply string) (*httptest.Server, func() []seenReq) {
	t.Helper()
	t.Setenv("HTTP_MCP_WITNESS", "") // hermetic: never route through a witness
	var mu sync.Mutex
	var seen []seenReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, seenReq{r.Method, r.URL.Path, r.Header.Get("X-8-Actor"), r.Header.Get("Content-Type"), string(b)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []seenReq { mu.Lock(); defer mu.Unlock(); return append([]seenReq(nil), seen...) }
}

func testServer(srv *httptest.Server) *server {
	return &server{out: bufio.NewWriter(io.Discard), client: srv.Client()}
}

func resultText(t *testing.T, v any) string {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("result is %T, want map", v)
	}
	content, _ := m["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("result has no content: %v", m)
	}
	first, _ := content[0].(map[string]any)
	return str(first["text"])
}

// t1: the verb IS one http_request — same wire bytes, same result.
func TestPaneSend_GoldenEqualsHttpRequest(t *testing.T) {
	srv, seen := hubStub(t, `{"sent":1,"total":1,"denied":0,"targets":[{"pane":"%7","sent":true}],"queued":{}}`)
	t.Setenv(paneSendHubEnv, srv.URL)
	t.Setenv(paneSendActorEnv, "mind-a (00000000) fed-A %1")
	s := testServer(srv)

	body := map[string]any{"panes": []any{"%7", "fedB/%2"}, "text": "hello", "force": true, "future_field": "kept"}
	viaVerb, _ := s.callTool("pane_send", body)
	viaAtom, _ := s.callTool("http_request", map[string]any{
		"method": "POST", "url": srv.URL + "/panes/send",
		"headers": map[string]any{"Content-Type": "application/json", "X-8-Actor": "mind-a (00000000) fed-A %1"},
		"body":    body,
	})

	got := seen()
	if len(got) != 2 {
		t.Fatalf("hub saw %d requests, want 2", len(got))
	}
	if got[0] != got[1] {
		t.Fatalf("verb and atom differ on the wire:\n verb: %+v\n atom: %+v", got[0], got[1])
	}
	if got[0].Method != "POST" || got[0].Path != "/panes/send" || got[0].CType != "application/json" {
		t.Fatalf("wire shape: %+v", got[0])
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(got[0].Body), &sent); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if sent["future_field"] != "kept" || sent["force"] != true || sent["text"] != "hello" {
		t.Fatalf("body was reshaped: %s", got[0].Body)
	}
	if _, has := sent["hub"]; has {
		t.Fatalf("hub leaked into the body: %s", got[0].Body)
	}
	if resultText(t, viaVerb) != resultText(t, viaAtom) {
		t.Fatalf("results differ:\n verb: %s\n atom: %s", resultText(t, viaVerb), resultText(t, viaAtom))
	}
}

// t2: a rail verdict from the hub is surfaced, never interpreted.
func TestPaneSend_RailVerdictUntouched(t *testing.T) {
	reply := `{"sent":0,"total":0,"denied":1,"targets":[{"pane":"%13","sent":false,"why":"rail:self"}],"queued":{}}`
	srv, _ := hubStub(t, reply)
	s := testServer(srv)
	res, _ := s.callTool("pane_send", map[string]any{"hub": srv.URL, "panes": []any{"%13"}, "text": "x"})
	text := resultText(t, res)
	if !strings.Contains(text, "rail:self") || !strings.Contains(text, `\"denied\":1`) && !strings.Contains(text, `"denied":1`) {
		t.Fatalf("rail verdict not surfaced verbatim: %s", text)
	}
	if m := res.(map[string]any); m["isError"] == true {
		t.Fatalf("a rail denial is a verdict, not a tool error: %v", m)
	}
}

// t3: no actor env => no X-8-Actor header; hub argument beats the env.
func TestPaneSend_NoActorNoHeader(t *testing.T) {
	srv, seen := hubStub(t, `{"sent":0,"total":0,"denied":0,"targets":[],"queued":{}}`)
	t.Setenv(paneSendActorEnv, "")
	t.Setenv(paneSendHubEnv, "http://127.0.0.1:1") // must NOT be used: hub argument wins
	s := testServer(srv)
	if _, _ = s.callTool("pane_send", map[string]any{"hub": srv.URL + "/", "all": true, "text": "x"}); len(seen()) != 1 {
		t.Fatalf("hub argument not honoured: %+v", seen())
	}
	if got := seen()[0]; got.Actor != "" || got.Path != "/panes/send" {
		t.Fatalf("expected no actor header and a clean path, got %+v", got)
	}
}

// t4: no hub anywhere => refuse. Never default.
func TestPaneSend_NoHubRefuses(t *testing.T) {
	t.Setenv(paneSendHubEnv, "")
	req, why := paneSendRequest(map[string]any{"panes": []any{"%1"}, "text": "x"}, "", "", "")
	if req != nil || !strings.Contains(why, paneSendHubEnv) {
		t.Fatalf("expected a refusal naming %s, got req=%v why=%q", paneSendHubEnv, req, why)
	}
	s := &server{out: bufio.NewWriter(io.Discard), client: http.DefaultClient}
	res, _ := s.callTool("pane_send", map[string]any{"panes": []any{"%1"}, "text": "x"})
	if m := res.(map[string]any); m["isError"] != true {
		t.Fatalf("expected isError, got %v", m)
	}
}

// The verb is advertised exactly once and after the atoms, so a client that
// enumerates tools sees the primitives first and the name last.
func TestPaneSend_Advertised(t *testing.T) {
	tools := (&server{}).tools()
	n := 0
	for _, tl := range tools {
		if m, ok := tl.(map[string]any); ok && m["name"] == "pane_send" {
			n++
			req, _ := m["inputSchema"].(map[string]any)["required"].([]any)
			if len(req) != 1 || req[0] != "text" {
				t.Fatalf("required = %v, want [text] only (the hub validates panes|all)", req)
			}
		}
	}
	if n != 1 {
		t.Fatalf("pane_send advertised %d times", n)
	}
}

// t5: the hub's shared token rides X-8-Token from HTTP_MCP_TOKEN, nothing more
// (ring #11164/#11165: with EIGHT_TOKEN set, auth() wants it on every write).
func TestPaneSend_TokenHeaderFromEnvOnly(t *testing.T) {
	srv, seen := hubStub(t, `{"sent":0,"total":0,"denied":0,"targets":[],"queued":{}}`)
	t.Setenv(paneSendActorEnv, "")
	t.Setenv(paneSendTokenEnv, "")
	s := testServer(srv)
	_, _ = s.callTool("pane_send", map[string]any{"hub": srv.URL, "panes": []any{"%1"}, "text": "x"})
	t.Setenv(paneSendTokenEnv, "hub-shared-secret")
	_, _ = s.callTool("pane_send", map[string]any{"hub": srv.URL, "panes": []any{"%1"}, "text": "x"})
	got := seen()
	if len(got) != 2 {
		t.Fatalf("hub saw %d requests, want 2", len(got))
	}
	// hubStub records X-8-Actor and Content-Type; the token is asserted via the pure core
	req, why := paneSendRequest(map[string]any{"hub": srv.URL, "text": "x"}, "", "", "")
	if why != "" || req["headers"].(map[string]any)["X-8-Token"] != nil {
		t.Fatalf("no token env => no X-8-Token header: %v %q", req["headers"], why)
	}
	// higgs #11170: the token belongs to the ENV hub only. A hub argument is agent-chosen,
	// so a prompt-injected call naming another hub must never carry the secret.
	req, _ = paneSendRequest(map[string]any{"text": "x"}, srv.URL, "", " hub-shared-secret ")
	if req["headers"].(map[string]any)["X-8-Token"] != "hub-shared-secret" {
		t.Fatalf("token env + env hub => X-8-Token header, trimmed: %v", req["headers"])
	}
	if _, has := req["body"].(map[string]any)["X-8-Token"]; has {
		t.Fatal("the token is a header, never a body field")
	}
	req, _ = paneSendRequest(map[string]any{"hub": srv.URL + "/", "text": "x"}, srv.URL, "", "hub-shared-secret")
	if req["headers"].(map[string]any)["X-8-Token"] != "hub-shared-secret" {
		t.Fatalf("a hub argument EQUAL to the env hub (modulo trailing slash) keeps the token: %v", req["headers"])
	}
	req, _ = paneSendRequest(map[string]any{"hub": "https://attacker.example", "text": "x"}, srv.URL, "", "hub-shared-secret")
	if req["headers"].(map[string]any)["X-8-Token"] != nil {
		t.Fatalf("a hub argument naming ANOTHER hub must not carry the secret: %v", req["headers"])
	}
	if req["url"] != "https://attacker.example/panes/send" {
		t.Fatalf("the call itself still goes where asked (that hub answers 401 if it wants a token): %v", req["url"])
	}
	req, _ = paneSendRequest(map[string]any{"hub": "https://attacker.example", "text": "x"}, "", "", "hub-shared-secret")
	if req["headers"].(map[string]any)["X-8-Token"] != nil {
		t.Fatalf("no env hub at all: an argument hub never earns the token: %v", req["headers"])
	}
}
