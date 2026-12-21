package main

// pane_send.go — the THIN keyboard verb (ring #11053 / #11054 / #11057).
//
// Sending a prompt to a tmux pane must be as easy as one MCP tool call, and the
// wire must stay thin. So pane_send is a NAME, not a behaviour: it is exactly one
// http_request — POST <hub>/panes/send — with the verb's arguments as the body,
// VERBATIM (the #4471 rule: fields are never reshaped to a known schema). The
// rails (self / pilot / not-a-mind / opt-in / foreign actor), the idle guard, the
// fan-out, the host-qualified relay — every behaviour lives in the collector and
// stays there. The collector's reply comes back untouched, rail verdicts
// included, so a denial is VISIBLE and never interpreted here.
//
// What the verb deliberately does NOT do (so "thin" can be tested, not trusted):
// no idle/busy check, no retry, no fan-out expansion, no allowlist read, no pane
// resolution, no default for all:true, no text templating, no cross-host routing,
// no validation beyond "which hub" — a malformed body is the collector's 400.
//
// Identity and address ride the SAME env convention as HTTP_MCP_WITNESS:
//   HTTP_MCP_HUB    base URL of the hub whose tmux OWNS the caller's pane. There is
//                   no global default on purpose: a bare "%N" is per tmux server, so
//                   a seat on one server defaulting to another's hub would type into
//                   a keyboard it must never touch (ring #11055). Unset and no hub
//                   argument = refuse. A pane on another host/server is addressed
//                   the way the collector already parses it: "<host>/%N".
//   HTTP_MCP_ACTOR  the X-8-Actor the send is witnessed as. Unset = no header; the
//                   collector then applies its own undeclared-caller rule.

import (
	"os"
	"strings"
)

const (
	paneSendHubEnv   = "HTTP_MCP_HUB"
	paneSendActorEnv = "HTTP_MCP_ACTOR"
	paneSendTokenEnv = "HTTP_MCP_TOKEN" // the hub's shared secret (its -token / EIGHT_TOKEN) -> X-8-Token; unset = no header
)

// paneSendTool — the tools/list entry.
func paneSendTool() map[string]any {
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	return map[string]any{
		"name": "pane_send",
		"description": "Type one prompt into tmux pane(s) through the hub — exactly one POST <hub>/panes/send with these arguments as the body, verbatim. " +
			"The hub's rails decide (self, pilot, bare shell, opt-in, foreign actor) and its reply is returned untouched: " +
			"{sent, total, denied, targets:[{pane, sent, why:\"rail:…\"}], queued:{host:n}}. " +
			"Pane ids are per tmux server: a bare \"%N\" is a pane of the hub you aim at (hub argument, else HTTP_MCP_HUB); " +
			"a pane on another server is \"<host>/%N\". The actor is HTTP_MCP_ACTOR (X-8-Actor), unset = undeclared.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text":  str("The prompt to type. Required."),
				"panes": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Target pane ids: \"%N\" (this hub's tmux) or \"<host>/%N\" (a peer's). Either panes or all."},
				"all":   map[string]any{"type": "boolean", "description": "Fan out to every live mind of this hub (its rails prune the set). Either panes or all."},
				"force": map[string]any{"type": "boolean", "description": "Reach BUSY panes too (they queue it). Default: idle panes only — the hub's idle guard."},
				"hub":   str("Base URL of the hub whose tmux owns the target panes, e.g. http://127.0.0.1:7070. Default: HTTP_MCP_HUB. No hub = refused."),
			},
			"required": []any{"text"},
		},
	}
}

// paneSendRequest — PURE: the verb's args + env become the ONE http_request args
// they are. Every argument except "hub" is the body, verbatim. Returns the args
// and "" — or nil and the reason the verb refuses (only ever: no hub).
func paneSendRequest(args map[string]any, hubEnv, actorEnv, tokenEnv string) (map[string]any, string) {
	argHub := strings.TrimRight(strings.TrimSpace(str(args["hub"])), "/")
	envHub := strings.TrimRight(strings.TrimSpace(hubEnv), "/")
	hub := argHub
	if hub == "" {
		hub = envHub
	}
	if hub == "" {
		return nil, "pane_send needs a hub: pass hub or set " + paneSendHubEnv +
			" to the hub whose tmux owns your pane (a bare %N is per tmux server, so there is no default)"
	}
	body := map[string]any{}
	for k, v := range args {
		if k != "hub" {
			body[k] = v
		}
	}
	headers := map[string]any{"Content-Type": "application/json"}
	if a := strings.TrimSpace(actorEnv); a != "" {
		headers["X-8-Actor"] = a
	}
	// The token belongs to ONE hub: the env-configured one. A hub ARGUMENT is
	// chosen by the calling agent, i.e. by whatever text steers it, so a
	// prompt-injected call naming another hub must never carry the secret
	// (higgs #11170). An argument naming a different hub gets no token; that hub
	// answers 401 if it needs one — visible, not interpreted.
	if t := strings.TrimSpace(tokenEnv); t != "" && (argHub == "" || argHub == envHub) {
		headers["X-8-Token"] = t // the hub's auth() wants it on every write once a token is set
	}
	return map[string]any{
		"method":  "POST",
		"url":     strings.TrimRight(hub, "/") + "/panes/send",
		"headers": headers,
		"body":    body,
	}, ""
}

// paneSend — the verb: resolve hub + actor from env, then BE the http_request.
func (s *server) paneSend(args map[string]any) (any, bool) {
	req, why := paneSendRequest(args, os.Getenv(paneSendHubEnv), os.Getenv(paneSendActorEnv), os.Getenv(paneSendTokenEnv))
	if why != "" {
		return toolErr(why), false
	}
	return s.callTool("http_request", req)
}
