package handlers

import (
	"strings"
	"testing"
)

func TestParseTurnOutputOK(t *testing.T) {
	out := "agent=monday-ops-reporter\n\x1b[32m[state-migrations]\x1b[39m Legacy state migration warnings:\n- Left legacy update-check state in place\n{\n  \"runId\": \"r1\",\n  \"status\": \"ok\",\n  \"summary\": \"completed\",\n  \"result\": {\n    \"payloads\": [\n      {\n        \"text\": \"OK\",\n        \"mediaUrl\": null\n      }\n    ]\n  }\n}\n"
	agent, ok, errText := parseTurnOutput(out)
	if agent != "monday-ops-reporter" || !ok || errText != "" {
		t.Fatalf("got agent=%q ok=%v err=%q", agent, ok, errText)
	}
}

func TestParseTurnOutputDeadSignIn(t *testing.T) {
	// The CLI's failure on 2026-10-28: an error line whose JSON body starts
	// mid-line, so it must be reported, not decoded.
	out := "agent=handsonmode-help\nGatewayClientRequestError: FailoverError: OAuth token refresh failed for openai: OpenAI Codex token refresh failed (401): {\n  \"error\": {\n    \"message\": \"Invalid refresh token.\",\n    \"code\": \"invalid_refresh_token\"\n  }\n}. Please try again or re-authenticate.\n"
	agent, ok, errText := parseTurnOutput(out)
	if agent != "handsonmode-help" || ok {
		t.Fatalf("got agent=%q ok=%v", agent, ok)
	}
	if !strings.HasPrefix(errText, "GatewayClientRequestError: FailoverError: OAuth token refresh failed") {
		t.Fatalf("error not reported: %q", errText)
	}
}

func TestParseTurnOutputNoReply(t *testing.T) {
	out := "agent=main\n{\"runId\":\"r2\",\"status\":\"error\",\"result\":{\"payloads\":[]}}\n"
	if _, ok, errText := parseTurnOutput(out); ok || !strings.Contains(errText, `"error"`) {
		t.Fatalf("ok=%v err=%q", ok, errText)
	}
}

func TestTurnMetrics(t *testing.T) {
	turnStore.Lock()
	saved := turnStore.m
	turnStore.m = map[string]TurnHealth{
		"runtab-help":      {OK: true, CheckedAt: "2026-10-28T22:40:00Z"},
		"handsonmode-help": {OK: false, CheckedAt: "2026-10-28T22:41:00Z", Error: "dead"},
	}
	turnStore.Unlock()
	defer func() { turnStore.Lock(); turnStore.m = saved; turnStore.Unlock() }()

	m := renderTurnMetrics()
	for _, want := range []string{
		`agentoffice_codex_gateway_turn_ok{gateway="handsonmode-help"} 0`,
		`agentoffice_codex_gateway_turn_ok{gateway="runtab-help"} 1`,
		`agentoffice_codex_gateway_turn_checked_timestamp_seconds{gateway="runtab-help"} 1793227200`,
		"# TYPE agentoffice_codex_gateway_turn_ok gauge",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics lack %q:\n%s", want, m)
		}
	}
}

// A failed turn ends the CLI with an error, and its own words are on the
// standard output: the card and the alert need those, not "exit code 1".
func TestFailedTurnKeepsTheReason(t *testing.T) {
	out := "agent=practice-scout\n[state] warming up\nFailoverError: HTTP 401: Encountered invalidated oauth token for user, failing request\n"
	agent, reason := failedTurn(out, "exec in pod: command terminated with exit code 1 ()")
	if agent != "practice-scout" || reason != "FailoverError: HTTP 401: Encountered invalidated oauth token for user, failing request" {
		t.Fatalf("got %q %q", agent, reason)
	}
	if _, reason := failedTurn("", "exec in pod: timed out"); reason != "exec in pod: timed out" {
		t.Fatalf("silent turn: %q", reason)
	}
}

// A paused or deleted gateway must not keep an old failure, or its alert would
// go on for good.
func TestForgetTurnsExcept(t *testing.T) {
	turnStore.Lock()
	saved := turnStore.m
	turnStore.m = map[string]TurnHealth{}
	turnStore.Unlock()
	defer func() { turnStore.Lock(); turnStore.m = saved; turnStore.Unlock() }()

	recordTurn("here", TurnHealth{Error: "x"})
	recordTurn("paused", TurnHealth{Error: "y"})
	forgetTurnsExcept([]gatewayInfo{{name: "here"}})
	if lastTurn("here") == nil || lastTurn("paused") != nil {
		t.Fatalf("left: %+v", turnStore.m)
	}
}

func TestPaused(t *testing.T) {
	zero, one := int32(0), int32(1)
	if !paused(&zero) || paused(&one) || paused(nil) {
		t.Fatal("only zero copies means paused")
	}
}
