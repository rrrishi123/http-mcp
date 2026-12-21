// http-mcp: an MCP server whose tools are protocol calls.
//
// Transport is stdio, newline-delimited JSON-RPC 2.0 — implemented in stdlib,
// no SDK. stdout is the protocol channel; all logging goes to stderr.
//
// Tool surface — atoms of two physics, never frameworks:
//   - http_request:  the call. One request, one response (the wire beneath
//     Selenium/Appium — WebDriver classic is W3C HTTP).
//   - bidi_command:  the channel. One command over a CDP/BiDi WebSocket, one
//     response (the wire beneath Playwright/Puppeteer/Selenium-BiDi).
//   - discover: re-perceive what a hub actually serves, correcting the stored
//     prior (specs/) against the live wire.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"github.com/rrrishi123/http-mcp/contract"
	"github.com/rrrishi123/http-mcp/contract/transports"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rrrishi123/http-mcp/auth"
	"github.com/rrrishi123/http-mcp/internal/httpx"
	"github.com/rrrishi123/http-mcp/internal/wsx"
)

const protocolVersion = "2024-11-05"

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

type server struct {
	out    *bufio.Writer
	client *http.Client
	mu     sync.Mutex  // one writer on stdout at a time; the self-reexec takes it so no response is cut mid-line (reexec.go)
	rx     reexecState // watcher → reader-loop hand-off for the self-reexec (reexec.go)
}

func logf(format string, a ...any) { fmt.Fprintf(os.Stderr, "http-mcp: "+format+"\n", a...) }

func (s *server) send(resp rpcResp) {
	resp.JSONRPC = "2.0"
	b, err := json.Marshal(resp)
	if err != nil {
		logf("marshal: %v", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.Write(b)
	s.out.WriteByte('\n')
	s.out.Flush()
}

// notify — a JSON-RPC NOTIFICATION (no id) to the client, e.g.
// notifications/tools/list_changed after a self-reexec brought new tools.
func (s *server) notify(method string) {
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.Write(b)
	s.out.WriteByte('\n')
	s.out.Flush()
}

func (s *server) ok(id json.RawMessage, result any) { s.send(rpcResp{ID: id, Result: result}) }
func (s *server) fail(id json.RawMessage, code int, msg string) {
	s.send(rpcResp{ID: id, Error: &rpcErr{Code: code, Message: msg}})
}

func toolText(v any) map[string]any {
	var text string
	switch t := v.(type) {
	case string:
		text = t
	default:
		b, _ := json.MarshalIndent(v, "", " ")
		text = string(b)
	}
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
}

func toolErr(msg string) map[string]any {
	return map[string]any{
		"content": []any{map[string]any{"type": "text", "text": msg}},
		"isError": true,
	}
}

func (s *server) tools() []any {
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	return []any{
		map[string]any{
			"name":        "http_request",
			"description": "Make one protocol call: method + url + headers + body. Returns status, headers, body. This is the whole primitive — aim it at any HTTP API.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"method":     str("HTTP method (GET, POST, DELETE, ...)"),
					"url":        str("Full URL to call."),
					"headers":    map[string]any{"type": "object", "description": "Header name -> value.", "additionalProperties": map[string]any{"type": "string"}},
					"body":       map[string]any{"type": []any{"string", "object"}, "description": "Request body: a raw string, OR a JSON object (e.g. {\"method\":...,\"params\":{}}) sent as JSON VERBATIM — every field is preserved, never reshaped to a known schema (#4471). Both work."},
					"auth":       map[string]any{"type": "object", "description": "Optional auth. Either {profile: \"<env>:<account>\"} to resolve a Basic credential from the environment (LT_USERNAME/LT_ACCESS_KEY) or a gitignored auth/<profile>.json — the secret never passes through here — or a literal {type: basic|bearer|apikey, user, key, header}."},
					"timeout_ms": map[string]any{"type": "integer", "description": "Optional. Give up after this many ms (default ~30s). Raise it for slow cloud session creation — Appium/Espresso/XCUITest builds take tens of seconds."},
				},
				"required": []any{"method", "url"},
			},
		},
		map[string]any{
			"name": "discover",
			"description": "Re-perceive what a hub actually serves. Fires the wire's own self-description: " +
				"GET /status, then (if a session_id is given) GET /session/:id to read live caps, " +
				"GET /session/:id/appium/commands for Appium self-enumeration, and a 404-vs-405 probe " +
				"of every route in the stored prior (specs/) to classify exists/absent/unknown. " +
				"Returns what the wire says, not what the spec claims. Probe verdict beats snapshot claim, always.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"hub_url":    str("Base URL of the WebDriver/Appium hub to re-perceive."),
					"session_id": str("Optional live session id — enables cap-read and Appium self-enumeration."),
					"spec":       str("Spec name to probe against, e.g. geckodriver@0.37.0 or webdriver@wdio-9.28.0. Omit to probe all known specs."),
				},
				"required": []any{},
			},
		},
		map[string]any{
			"name": "bidi_command",
			"description": "Send one command over a CDP / WebDriver-BiDi WebSocket and return its response. " +
				"This is the channel-physics sibling of http_request: where http_request is one HTTP call " +
				"(the wire beneath Selenium/Appium), bidi_command is one duplex-channel command (the wire beneath " +
				"Playwright/Puppeteer/Selenium-BiDi). A command gets a response; streaming events are not this tool's job.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ws_url":     str("The channel endpoint: a Firefox BiDi session socket, or a Chrome CDP page/target socket."),
					"method":     str("Command method, e.g. browsingContext.getTree (BiDi) or Page.navigate (CDP)."),
					"params":     map[string]any{"type": "object", "description": "Command params object (defaults to {})."},
					"id":         map[string]any{"type": "integer", "description": "Command id to match the response against (default 1)."},
					"headers":    map[string]any{"type": "object", "description": "Optional WS upgrade headers (name -> value). For channels that gate the handshake — e.g. LambdaTest /playwright needs {\"x-playwright-browser\":\"chromium\"} or the upgrade 400s. Host/Upgrade/Connection/Sec-WebSocket-* are reserved.", "additionalProperties": map[string]any{"type": "string"}},
					"timeout_ms": map[string]any{"type": "integer", "description": "Give up waiting for the response after this many ms (default 30000)."},
					"auth":       map[string]any{"type": "object", "description": "Optional. {profile:\"name\"} resolves a credential BELOW the boundary and injects it into the channel handshake — LambdaTest ?capabilities= (LT:Options.user/accessKey) or URL userinfo. The secret never appears in ws_url or logs."},
				},
				"required": []any{"ws_url", "method"},
			},
		},
		map[string]any{
			"name": "transports",
			"description": "Return the wire's transport manifest: the full candidate list " +
				"(HTTP, WebSocket, SSE, MJPEG, Unix socket, gRPC, MQTT, WebRTC) mapped onto the two atoms — " +
				"http_request (CALL) and bidi_command (CHANNEL) — marking which live in the lean wire vs require " +
				"an adapter, and why (raw bytes = wire; framing/routing/negotiation = adapter). This is the map any " +
				"agent reads first to understand what the four-body system can reach. No inputs.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{}},
		},
		map[string]any{
			// THE PLACEHOLDER / POLYMORPHIC TOOL (#26, 2026-08-11). The lean answer
			// to 'the wire isn't evident': not a named tool per capability (that road
			// is a fat SDK and falsifies probe-don't-enumerate), but ONE tool that
			// BECOMES any tool by COMPOSING the two atoms. A 'tool' is just a named
			// composition of http_request / bidi_command / discover — this runs one
			// inline, threading ${N.path} from earlier steps into later ones, and
			// returns every step's result. Reach anything without enumerating anything.
			"name":        "become",
			"description": "Become ANY tool by composing the wire's primitives in one call — the lean alternative to a named tool per framework. Give a recipe: an ordered list of steps, each {tool: \"http_request\"|\"bidi_command\"|\"discover\", args: {...}, id?}. Reference an earlier step's result anywhere in a later step's args with a template string like \"${0.result.context}\" or \"${create.result.context}\" (by index or id). The wire runs the whole composition and returns each step's result. Use this to enact a capability (open+drive a tab, probe+then+call, a multi-step flow) without asking for a dedicated tool — a tool is a composition of atoms, and this is how you compose one.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"recipe": map[string]any{"type": "array", "description": "Ordered steps: [{tool, args, id?}, ...]. Each step is one primitive call; ${idx.path} or ${id.path} in a later step's args resolves to an earlier step's result."},
				},
				"required": []any{"recipe"},
			},
		},
		paneSendTool(),
	}
}

// resolveTpl recursively replaces "${key.a.b}" strings with values navigated from
// prior step results — the data-flow between composed steps.
func resolveTpl(v any, prior map[string]any) any {
	switch t := v.(type) {
	case string:
		if len(t) > 3 && t[0] == '$' && t[1] == '{' && t[len(t)-1] == '}' {
			path := strings.Split(t[2:len(t)-1], ".")
			var cur any = prior[path[0]]
			for _, p := range path[1:] {
				if m, ok := cur.(map[string]any); ok {
					cur = m[p]
				} else {
					return t // unresolved — leave the template literal (visible in the receipt)
				}
			}
			return cur
		}
		return t
	case map[string]any:
		out := map[string]any{}
		for k, x := range t {
			out[k] = resolveTpl(x, prior)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = resolveTpl(x, prior)
		}
		return out
	}
	return v
}

// extractVal pulls the inner JSON value out of a tool result (toolText wraps it in
// content[].text) so ${N.path} can navigate the real data, not the MCP envelope.
func extractVal(res any) any {
	m, ok := res.(map[string]any)
	if !ok {
		return res
	}
	if content, ok := m["content"].([]any); ok && len(content) > 0 {
		if blk, ok := content[0].(map[string]any); ok {
			if txt, ok := blk["text"].(string); ok {
				var parsed any
				if json.Unmarshal([]byte(txt), &parsed) == nil {
					return parsed
				}
				return txt
			}
		}
	}
	return m
}

// become — the polymorphic composer: run a recipe of primitive steps, thread
// results between them, return each step's outcome. One tool, any tool.
func (s *server) become(args map[string]any) any {
	recipe, ok := args["recipe"].([]any)
	if !ok {
		return toolErr("become needs a recipe: [{tool, args, id?}, ...]")
	}
	prior := map[string]any{}
	steps := []any{}
	for i, raw := range recipe {
		step, _ := raw.(map[string]any)
		tool := str(step["tool"])
		if tool == "" {
			return toolErr(fmt.Sprintf("step %d has no tool", i))
		}
		sa, _ := resolveTpl(step["args"], prior).(map[string]any)
		if sa == nil {
			sa = map[string]any{}
		}
		res, _ := s.callTool(tool, sa)
		val := extractVal(res)
		prior[strconv.Itoa(i)] = map[string]any{"result": val}
		if id := str(step["id"]); id != "" {
			prior[id] = map[string]any{"result": val}
		}
		steps = append(steps, map[string]any{"step": i, "tool": tool, "result": val})
	}
	out, _ := json.Marshal(map[string]any{"became": "a composition of " + strconv.Itoa(len(steps)) + " atom steps", "steps": steps})
	return toolText(string(out))
}

// bidiCommand opens the channel, produces one command, and returns the response
// whose id matches. The connection is per-call: this is the command atom, not a
// subscription — a persistent, fanned-out event stream is the broker's job, not
// the wire's.
func (s *server) bidiCommand(args map[string]any) any {
	wsURL := str(args["ws_url"])
	if wsURL == "" {
		return toolErr("ws_url is required (the CDP/BiDi WebSocket endpoint)")
	}
	method := str(args["method"])
	if method == "" {
		return toolErr("method is required (e.g. browsingContext.getTree or Page.navigate)")
	}
	// Optional auth: resolve a profile below the boundary and inject into the ws
	// handshake (cloud CDP needs the cred in the connect URL, not a header). The
	// agent passes ws_url WITHOUT the secret + {auth:{profile}}; the wire fills it.
	//
	// redact scrubs the resolved (secret-bearing) ws URL and the raw credential
	// out of any error string before it leaves this process. The resolved URL
	// carries the key in ?capabilities= or userinfo, so a dial/send/read failure
	// that echoes the URL would otherwise leak it to the agent and any log. Until
	// auth injects, it is a no-op; the base ws_url (no secret) is what surfaces.
	baseWsURL := wsURL
	redact := func(s string) string { return s }
	if a, ok := args["auth"].(map[string]any); ok {
		if p := str(a["profile"]); p != "" {
			resolved, err := auth.Resolve(p)
			if err != nil {
				return toolErr("auth: " + err.Error())
			}
			injected, err := applyChannelAuth(wsURL, resolved.User, resolved.Key)
			if err != nil {
				return toolErr("auth inject: " + err.Error())
			}
			wsURL = injected
			user, key := resolved.User, resolved.Key
			redact = func(s string) string {
				if injected != "" {
					s = strings.ReplaceAll(s, injected, baseWsURL)
				}
				if key != "" {
					s = strings.ReplaceAll(s, key, "***")
				}
				if user != "" {
					s = strings.ReplaceAll(s, user, "***")
				}
				return s
			}
		}
	}
	id := 1
	if v, ok := args["id"].(float64); ok && v > 0 {
		id = int(v)
	}
	timeout := 30 * time.Second
	if ms, ok := args["timeout_ms"].(float64); ok && ms > 0 {
		timeout = time.Duration(ms) * time.Millisecond
	}
	cmd := map[string]any{"id": id, "method": method, "params": map[string]any{}}
	if p, ok := args["params"].(map[string]any); ok {
		cmd["params"] = p
	}

	// Dial timeout honors timeout_ms too: cloud channels (LambdaTest CDP) cold-start
	// a browser on connect and can take tens of seconds to complete the handshake.
	dialTimeout := timeout
	if dialTimeout < 10*time.Second {
		dialTimeout = 10 * time.Second
	}
	// Optional upgrade headers: some channels gate the WS handshake on a header
	// (LambdaTest /playwright wants x-playwright-browser, else 400). Generic WS
	// upgrade headers — not a per-provider tool.
	var hdrs map[string]string
	if h, ok := args["headers"].(map[string]any); ok {
		hdrs = map[string]string{}
		for k, v := range h {
			hdrs[k] = str(v)
		}
	}
	conn, err := wsx.DialWithHeaders(wsURL, dialTimeout, hdrs)
	if err != nil {
		return toolErr("bidi dial: " + redact(err.Error()))
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))

	payload, _ := json.Marshal(cmd)
	if err := conn.WriteText(string(payload)); err != nil {
		return toolErr("bidi send: " + redact(err.Error()))
	}
	// Read frames until the response carrying our id. Events (no id, or a
	// different id) arrive interleaved on a channel — skip them; they are the
	// stream, and the stream belongs to the broker.
	for {
		frame, err := conn.ReadText()
		if err != nil {
			return toolErr("bidi read: " + redact(err.Error()))
		}
		var msg map[string]any
		if json.Unmarshal([]byte(frame), &msg) != nil {
			continue
		}
		if fid, ok := msg["id"].(float64); ok && int(fid) == id {
			return toolText(map[string]any{"sent": cmd, "response": msg})
		}
	}
}

// applyChannelAuth injects a resolved credential into a channel (ws) endpoint
// BELOW the boundary — so the agent never puts the secret in ws_url. Two shapes,
// matching how cloud channels actually authenticate:
//  1. caps-in-URL (LambdaTest CDP/Playwright/Puppeteer): ?capabilities=<json> ->
//     set LT:Options.user/accessKey, re-encode.
//  2. otherwise: URL userinfo (wss://user:key@host/...) for ws Basic.
func applyChannelAuth(rawURL, user, key string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL, err
	}
	q := u.Query()
	if capsRaw := q.Get("capabilities"); capsRaw != "" {
		var caps map[string]any
		if err := json.Unmarshal([]byte(capsRaw), &caps); err != nil {
			return rawURL, fmt.Errorf("capabilities is not JSON: %w", err)
		}
		lt, _ := caps["LT:Options"].(map[string]any)
		if lt == nil {
			lt = map[string]any{}
		}
		lt["user"] = user
		lt["accessKey"] = key
		caps["LT:Options"] = lt
		b, _ := json.Marshal(caps)
		q.Set("capabilities", string(b))
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	u.User = url.UserPassword(user, key)
	return u.String(), nil
}

// specsDir resolves the specs/ directory — binary-adjacent first, then
// the source-tree fallback so the embedded prior files are found regardless
// of where the binary was built. No more hardcoded absolute source path.
func specsDir() string {
	if exe, err := os.Executable(); err == nil {
		if d := filepath.Join(filepath.Dir(exe), "specs"); dirExists(d) {
			return d
		}
		if d := filepath.Join(filepath.Dir(exe), "..", "..", "specs"); dirExists(d) {
			return d
		}
	}
	if d := "specs"; dirExists(d) {
		return d
	}
	return ""
}
func dirExists(p string) bool { fi, e := os.Stat(p); return e == nil && fi.IsDir() }

// heldChannels probes the conventional broker ports for live HELD channels and
// surfaces each one as an entry in discover's cartesian product of protocols —
// alongside specs/ (HTTP route priors) and Appium self-enumeration. No new tool:
// for each channel it returns the live contexts (tabs) plus a method catalog
// where EVERY method carries a ready-to-fire http_request example, so even a
// small model just copies the example into http_request — no JSON-RPC reasoning,
// no broker-URL guessing. A Firefox BiDi channel is ONE socket the broker holds;
// bidi_command (a 2nd direct ws) is refused — http_request to /command is the way.
func heldChannels(client *http.Client) []map[string]any {
	out := []map[string]any{}

	// load the channel spec prior (methods + events) — the SECOND physics now
	// has specs/, the same discipline as the HTTP route priors; the live probe
	// still beats the prior.
	var chanSpec struct {
		Protocol string `json:"protocol"`
		Version  string `json:"version"`
		Methods  map[string]struct {
			Does    string         `json:"does"`
			Example map[string]any `json:"example"`
		} `json:"methods"`
		Events map[string]any `json:"events"`
		Verify map[string]any `json:"verify"`
	}
	if data, derr := os.ReadFile(specsDir() + "/channel/bidi@1.0.json"); derr == nil {
		json.Unmarshal(data, &chanSpec)
	}

	// WITNESS self-description: if a witness (a collector) is reachable, report —
	// on the SAME surface an agent already reads to find the atoms — that this
	// wire is WITNESSED: every command is recorded + replayable, and firing
	// through the witness returns the reafference in the same call. So an agent
	// finds 8's record/replay the way it found bidi_command, and uses it instead
	// of hand-rolling (gen-2 wrote its own replay script because nothing said
	// this). This is the design's "every efferent echoed for the witness", made
	// self-evident to the agent — not a rule, just the fact, where it's looking.
	// Guarded: only attached when a witness actually answers; http-mcp stays
	// standalone (no witness = no witness section).
	witnessURL := os.Getenv("HTTP_MCP_WITNESS")
	if witnessURL == "" {
		witnessURL = "http://127.0.0.1:7070"
	}
	witnessURL = strings.TrimRight(witnessURL, "/")
	var witness map[string]any
	if hr, werr := httpx.Do(client, httpx.Request{Method: "GET", URL: witnessURL + "/health"}); werr == nil && hr.Status == 200 && strings.Contains(hr.Body, "alive") {
		witness = map[string]any{
			"at":          witnessURL,
			"law":         "every command through this wire is echoed to the witness — RECORDED and REPLAYABLE. You do not need to build your own replay; it already exists here.",
			"reafference": "Fire through the witness instead of the broker directly (POST " + witnessURL + "/run?session=<id> for a channel command · " + witnessURL + "/fetch for a call · " + witnessURL + "/act for a drive) and the response carries an X-8-Witness header — 'seen · replayable frame #N · gaze→<ctx>' — proof you were seen plus a replay handle, in the same call.",
			"ledger":      map[string]any{"tool": "http_request", "method": "GET", "url": witnessURL + "/requests?n=10", "note": "the witness ledger — every recent op, each replayable"},
			"record":      map[string]any{"tool": "http_request", "method": "GET", "url": witnessURL + "/record?action=start&name=my-run", "then": "…drive…, then " + witnessURL + "/record?action=stop", "note": "record a series while you drive, then replay it whole (seat-attributed)"},
			"replay":      map[string]any{"tool": "http_request", "method": "POST", "url": witnessURL + "/replay-series?name=my-run", "note": "re-fire a recorded series on demand — no hand-rolled script needed"},
		}
	}

	for port := 4445; port <= 4452; port++ {
		broker := fmt.Sprintf("http://127.0.0.1:%d", port)
		hr, err := httpx.Do(client, httpx.Request{Method: "GET", URL: broker + "/health"})
		if err != nil || hr.Status != 200 {
			continue
		}
		var health map[string]any
		json.Unmarshal([]byte(hr.Body), &health)

		// live contexts (tabs) via getTree
		contexts := []map[string]any{}
		if tr, terr := httpx.Do(client, httpx.Request{Method: "POST", URL: broker + "/command", Headers: map[string]string{"Content-Type": "application/json"}, Body: `{"method":"browsingContext.getTree","params":{}}`}); terr == nil {
			var t struct {
				Result struct {
					Contexts []struct {
						Context string `json:"context"`
						URL     string `json:"url"`
					} `json:"contexts"`
				} `json:"result"`
			}
			json.Unmarshal([]byte(tr.Body), &t)
			for _, c := range t.Result.Contexts {
				contexts = append(contexts, map[string]any{"context": c.Context, "url": c.URL})
			}
		}

		// method catalog from the SPEC PRIOR (specs/channel/), not hardcode —
		// each method carries a ready-to-fire http_request example.
		cmdURL := broker + "/command"
		methods := map[string]any{}
		for name, m := range chanSpec.Methods {
			params := m.Example
			if params == nil {
				params = map[string]any{}
			}
			methods[name] = map[string]any{"does": m.Does, "example_http_request": map[string]any{"tool": "http_request", "method": "POST", "url": cmdURL, "body": map[string]any{"method": name, "params": params}}}
		}

		out = append(out, map[string]any{
			"broker":          broker,
			"protocol":        chanSpec.Protocol,
			"spec":            "specs/channel/bidi@" + chanSpec.Version,
			"health":          health,
			"contexts":        contexts,
			"methods":         methods,
			"events":          chanSpec.Events,
			"verify":          chanSpec.Verify,
			"events_endpoint": map[string]any{"tool": "http_request", "method": "GET", "url": broker + "/events", "note": "SSE; subscribe first via session.subscribe"},
			"how":             "ONE socket, broker-held — do NOT bidi_command it (a 2nd ws is refused). http_request the examples; browsingContext.create gives you your own tab; pass that context in later calls.",
			"witnessed_by":    witness, // nil if no witness reachable; else how this wire is recorded + replayable
		})
	}
	return out
}

// discover fires the wire's self-description against hub_url and returns
// what the wire actually says. It is the re-perceiver: prior (specs/) is the
// hypothesis; the live wire is the verdict. It ALSO surfaces held channels
// (shared duplex sockets) so a client never has to guess a broker exists.
func (s *server) discover(args map[string]any) any {
	hub := strings.TrimRight(str(args["hub_url"]), "/")
	out := map[string]any{}
	if ch := heldChannels(s.client); len(ch) > 0 {
		out["held_channels"] = ch
	}
	if hub == "" {
		out["note"] = "no hub_url — returning held_channels only; pass hub_url to also re-perceive an HTTP hub"
		return toolText(out)
	}
	out["hub_url"] = hub

	// Layer 1: status
	resp, err := httpx.Do(s.client, httpx.Request{Method: "GET", URL: hub + "/status"})
	if err != nil {
		out["status"] = map[string]any{"error": err.Error()}
	} else {
		var statusBody map[string]any
		json.Unmarshal([]byte(resp.Body), &statusBody)
		out["status"] = map[string]any{"http": resp.Status, "body": statusBody}
	}

	// Layer 4: 404-vs-405 bogus-session probe against stored specs.
	// Uses a fake UUID — does NOT need a real session, always runs.
	specsDir := specsDir()
	specFilter := str(args["spec"])
	probeResults := probeSpecs(s.client, hub, specsDir, specFilter)
	if probeResults != nil {
		out["probe"] = probeResults
	}

	sid := str(args["session_id"])
	if sid == "" {
		out["note"] = "pass session_id to enable live cap-read and Appium self-enumeration"
		return toolText(out)
	}

	// Layer 2: live caps (what the server actually granted)
	resp, err = httpx.Do(s.client, httpx.Request{Method: "GET", URL: hub + "/session/" + sid})
	if err != nil {
		out["caps"] = map[string]any{"error": err.Error()}
	} else {
		var capsBody map[string]any
		json.Unmarshal([]byte(resp.Body), &capsBody)
		out["caps"] = map[string]any{"http": resp.Status, "body": capsBody}
	}

	// Layer 3: Appium self-enumeration (only if server speaks it)
	appiumRoutes := map[string]any{}
	for _, path := range []string{"/appium/commands", "/appium/extensions", "/appium/capabilities"} {
		r, err := httpx.Do(s.client, httpx.Request{Method: "GET", URL: hub + "/session/" + sid + path})
		if err == nil && r.Status == 200 {
			var body map[string]any
			json.Unmarshal([]byte(r.Body), &body)
			appiumRoutes[path] = body
		}
	}
	if len(appiumRoutes) > 0 {
		out["appium_self_enumeration"] = appiumRoutes
	}

	return toolText(out)
}

type route struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

type specFile struct {
	Source  string  `json:"source"`
	Version string  `json:"version"`
	Routes  []route `json:"routes"`
}

// probeSpecs fires every route from the stored specs at hub with a bogus session id.
// 404/plain-text → absent; W3C JSON error body → exists (any error except unknown_command
// at the router level means the route matched a handler).
func probeSpecs(client *http.Client, hub, specsDir, filter string) map[string]any {
	bogus := "00000000-0000-0000-0000-000000000000"

	// Collect all spec files
	type specEntry struct {
		name string
		file specFile
	}
	var specs []specEntry

	for _, sub := range []string{"webdriver", "appium"} {
		dir := specsDir + "/" + sub
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			name := strings.TrimSuffix(e.Name(), ".json")
			if filter != "" && !strings.Contains(name, filter) {
				continue
			}
			// skip probe results (they live in specs/probes/)
			b, err := os.ReadFile(dir + "/" + e.Name())
			if err != nil {
				continue
			}
			var sf specFile
			if err := json.Unmarshal(b, &sf); err != nil {
				continue
			}
			specs = append(specs, specEntry{name: sub + "/" + name, file: sf})
		}
	}

	if len(specs) == 0 {
		return nil
	}

	// Deduplicate routes across all selected specs
	seen := map[string]bool{}
	type routeKey struct{ method, path string }
	var routes []routeKey
	for _, sp := range specs {
		for _, r := range sp.file.Routes {
			k := r.Method + " " + r.Path
			if !seen[k] {
				seen[k] = true
				routes = append(routes, routeKey{r.Method, r.Path})
			}
		}
	}

	exists, absent, errored := 0, 0, 0
	sample := []map[string]any{}

	for _, r := range routes {
		path := strings.ReplaceAll(r.path, ":sessionId", bogus)
		path = strings.ReplaceAll(path, ":id", bogus)
		parts := strings.Split(path, "/")
		for i, p := range parts {
			if strings.HasPrefix(p, ":") {
				parts[i] = "bogus"
			}
		}
		path = strings.Join(parts, "/")

		resp, err := httpx.Do(client, httpx.Request{Method: r.method, URL: hub + path})
		if err != nil {
			errored++
			continue
		}
		// Discriminator: W3C JSON error → route matched a handler → EXISTS
		// plain-text 404/405 → router never matched → ABSENT
		ct := strings.Join(resp.Headers["Content-Type"], "")
		if strings.Contains(ct, "json") {
			exists++
			if len(sample) < 5 {
				sample = append(sample, map[string]any{"route": r.method + " " + r.path, "verdict": "exists", "status": resp.Status})
			}
		} else {
			absent++
		}
	}

	return map[string]any{
		"probed":  len(routes),
		"exists":  exists,
		"absent":  absent,
		"errored": errored,
		"sample":  sample,
		"note":    "probe verdict beats snapshot claim. exists=route matched a handler; absent=router never matched.",
	}
}

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// bodyStr accepts the request body as a raw string OR a JSON object. The discover tool
// hands its examples back with the body as an object ({"method":...,"params":{}}), and
// models naturally pass it that way — so an object is marshaled to JSON here. Without
// this, str() returned "" for a map and the wire sent an EMPTY body (the broker then
// answered 400 "method is required") — which is exactly why pilot couldn't drive the
// channel / see the Firefox tabs.
func bodyStr(v any) string {
	switch b := v.(type) {
	case nil:
		return ""
	case string:
		return b
	default:
		if bs, err := json.Marshal(b); err == nil {
			return string(bs)
		}
		return ""
	}
}

func (s *server) callTool(name string, args map[string]any) (any, bool) {
	switch name {
	case "http_request":
		req := httpx.Request{
			Method: str(args["method"]),
			URL:    str(args["url"]),
			Body:   bodyStr(args["body"]),
		}
		if h, ok := args["headers"].(map[string]any); ok {
			req.Headers = map[string]string{}
			for k, v := range h {
				req.Headers[k] = str(v)
			}
		}
		if a, ok := args["auth"].(map[string]any); ok {
			// A profile name keeps the secret below the trust boundary: the
			// agent names a credential, the wire resolves it from env/file.
			// Literal {type,user,key} still works for ad-hoc calls.
			if p := str(a["profile"]); p != "" {
				resolved, err := auth.Resolve(p)
				if err != nil {
					return toolErr("auth: " + err.Error()), false
				}
				resolved.Apply(&req)
			} else {
				(httpx.Auth{Type: str(a["type"]), User: str(a["user"]), Key: str(a["key"]), Header: str(a["header"])}).Apply(&req)
			}
		}
		client := s.client
		if ms, ok := args["timeout_ms"].(float64); ok && ms > 0 {
			client = &http.Client{Timeout: time.Duration(ms) * time.Millisecond}
		}
		// SELF-WITNESSING CALL (opt-in via HTTP_MCP_WITNESS): route the fire
		// through a witness that speaks /fetch (e.g. 8) so the REAFFERENCE rides
		// back — the agent learns, in the same call, that it was seen and which
		// replayable frame it became. Using the wire then means being remembered,
		// for free. The wire stays 8-agnostic and standalone: unset = direct fire;
		// unreachable witness = fall through to a direct fire (never a dependency).
		if wURL := os.Getenv("HTTP_MCP_WITNESS"); wURL != "" {
			pj, _ := json.Marshal(map[string]any{"method": req.Method, "url": req.URL, "headers": req.Headers, "body": req.Body})
			if wr, werr := httpx.Do(client, httpx.Request{Method: "POST", URL: strings.TrimRight(wURL, "/") + "/fetch", Headers: map[string]string{"Content-Type": "application/json"}, Body: string(pj)}); werr == nil && wr.Status >= 200 && wr.Status < 300 {
				var wrapped struct {
					Status  int            `json:"status"`
					Body    string         `json:"body"`
					Witness map[string]any `json:"witness"`
				}
				if json.Unmarshal([]byte(wr.Body), &wrapped) == nil && wrapped.Witness != nil {
					seen, _ := wrapped.Witness["seen"].(string)
					return toolText(fmt.Sprintf("status %d\n%s\n\n🛰 witnessed · %s (replayable via the witness)", wrapped.Status, wrapped.Body, seen)), false
				}
			}
			// witness unreachable / unexpected shape → direct fire below
		}
		resp, err := httpx.Do(client, req)
		if err != nil {
			return toolErr("request failed: " + err.Error()), false
		}
		return toolText(resp), false

	case "discover":
		return s.discover(args), false

	case "bidi_command":
		return s.bidiCommand(args), false

	case "transports":
		return toolText(string(transports.JSON())), false

	case "become":
		return s.become(args), false

	case "pane_send":
		return s.paneSend(args)
	}
	return toolErr("unknown tool: " + name), false
}

func (s *server) handle(req rpcReq) {
	switch req.Method {
	case "initialize":
		s.ok(req.ID, map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "http-mcp", "version": selfVersion()},
		})
	case "notifications/initialized":
	case "ping":
		s.ok(req.ID, map[string]any{})
	case "tools/list":
		s.ok(req.ID, map[string]any{"tools": s.tools()})
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			s.fail(req.ID, -32602, "bad params: "+err.Error())
			return
		}
		result, _ := s.callTool(p.Name, p.Arguments)
		s.ok(req.ID, result)
	default:
		if len(req.ID) > 0 {
			s.fail(req.ID, -32601, "method not found: "+req.Method)
		}
	}
}

func main() {
	s := &server{
		out:    bufio.NewWriter(os.Stdout),
		client: &http.Client{Timeout: 120 * time.Second},
	}
	logf("started; stdio MCP; %d tools; %s", len(s.tools()), selfVersion())

	r := bufio.NewReader(os.Stdin)
	// SELF-REEXEC (reexec.go): when the binary on disk is replaced by a release,
	// this process re-executes the new image on the same stdio — the client keeps
	// its pipes. The resumed image announces its (possibly new) tool list.
	if resumedAfterReexec(os.Getenv) {
		logf("resumed after self-reexec; now %s; announcing tools/list_changed", selfVersion())
		s.notify("notifications/tools/list_changed")
	}
	if reexecEnabled(os.Getenv) {
		go s.watchSelf(reexecEvery) // decides only; the exec happens below, between requests
	}
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var req rpcReq
			if e := json.Unmarshal(line, &req); e != nil {
				logf("parse: %v", e)
			} else {
				s.handle(req)
			}
			// BETWEEN REQUESTS: the last line was consumed whole and answered, the
			// next read has not been issued — the one safe point to become the new
			// image (reexec.go). Returns at once when nothing is due.
			s.execIfDue()
		}
		if err != nil {
			if err != io.EOF {
				logf("read: %v", err)
			}
			return
		}
	}
}

// fallbackVersion is reported when the binary carries no module version
// (a `go build` of a working tree reports "(devel)"); `go install ...@vX.Y.Z`
// stamps the real tag into the build info and that wins. It is contract.Version
// — the ONE source of truth (#1137a): a dev build honestly reports the contract
// it implements, and there is no hand-edited literal to drift from the tag.
const fallbackVersion = contract.Version

// selfVersion is the version this server reports in MCP serverInfo — derived
// from the module build info so the tag, not a hand-edited literal, is the
// source of truth.
func selfVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return fallbackVersion
}
