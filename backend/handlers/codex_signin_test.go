package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What `openclaw models auth login --device-code` (2026.10.33) prints.
const signInScreen = "id=signin-aB3dE6gH9k\n" +
	"│\n◇  OpenAI Codex device code ────────╮\n│                                   │\n" +
	"│  Enter this one-time code on the sign-in page.\\nCode: AB12-CD34E\\nCode  │\n" +
	"│  expires in 15 minutes.\\n  │\n├───────────────────────────────────╯\n│\n" +
	"\x1b[32m◇\x1b[39m  Open this URL to continue ────────────╮\n│                                        │\n" +
	"│  https://auth.openai.com/codex/device  │\n│                                        │\n├────────────────────────────────────────╯\n"

func TestParseSignInStart(t *testing.T) {
	s, problem := parseSignInStart(signInScreen)
	if problem != "" {
		t.Fatal(problem)
	}
	if s.ID != "signin-aB3dE6gH9k" || s.UserCode != "AB12-CD34E" || s.VerificationURL != openAIDevicePage {
		t.Fatalf("got %+v", s)
	}
}

func TestParseSignInStartWithoutCode(t *testing.T) {
	_, problem := parseSignInStart("id=signin-aB3dE6gH9k\n│\nAnother setup session is running.\n")
	if problem != "Another setup session is running." {
		t.Fatalf("got %q", problem)
	}
	for _, out := range []string{"", "mktemp: failed\n", "id=../../etc\nCode: AB12-CD34E\n"} {
		if s, problem := parseSignInStart(out); problem == "" || s.UserCode != "" {
			t.Fatalf("%q: accepted %+v", out, s)
		}
	}
}

func TestParseSignInPoll(t *testing.T) {
	cases := []struct{ out, state, message string }{
		{"state=waiting\n│ Code: AB12-CD34E\n", "waiting", ""},
		{"state=ended 0\n│\n└  Provider sign-in saved and connection update confirmed by the Gateway.\n", "saved", ""},
		{"state=ended 1\n│\nGateway owning /home/node/.openclaw could not complete models.authLogin: OpenAI device authorization timed out after 15 minutes..\n", "failed",
			"The code was not entered within 15 minutes, so nothing changed. Start again for a new code."},
		{"state=ended 1\n│\n\x1b[31mmodel access denied\x1b[39m\n", "failed", "model access denied"},
		{"state=ended 143\nWaiting for device authorization…\n", "failed", "A newer sign-in for this agent was started, so this one ended."},
		{"state=gone\n", "failed", "This sign-in is no longer known to the gateway. Start again for a new code."},
		{"", "failed", "The gateway did not answer."},
	}
	for _, c := range cases {
		if state, message := parseSignInPoll(c.out); state != c.state || message != c.message {
			t.Errorf("%q: got %q %q", c.out, state, message)
		}
	}
}

// A saved sign-in counts as done only after the agent answered.
func TestTurnState(t *testing.T) {
	if s := turnState(nil); s.State != "testing" {
		t.Fatalf("running: %+v", s)
	}
	if s := turnState(&TurnHealth{OK: true}); s.State != "done" {
		t.Fatalf("answered: %+v", s)
	}
	if s := turnState(&TurnHealth{Error: "401 token_revoked"}); s.State != "failed" || !strings.Contains(s.Message, "401 token_revoked") {
		t.Fatalf("refused: %+v", s)
	}
}

// An id that is not one of ours never reaches a pod.
func TestGatewaySignInStateRefusesForeignIDs(t *testing.T) {
	h := &CodexHandler{}
	for _, id := range []string{"x", "signin-short", "signin-aB3dE6gH9k;id", "signin-aB3dE6gH9k%2F.."} {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /codex-auth/gateways/{gateway}/signin/{id}", h.GatewaySignInState)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/codex-auth/gateways/g/signin/"+id+"?agent=a", nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%q: answer %d", id, w.Code)
		}
	}
}

// probeIn runs agentProbeJS against a made-up gateway home.
func probeIn(t *testing.T, build string) (agents map[string]AgentAuthHealth, signIn *GatewaySignIn) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node here")
	}
	if exec.Command(node, "-e", "require('node:sqlite')").Run() != nil {
		t.Skip("this node has no node:sqlite")
	}
	home := filepath.Join(t.TempDir(), ".openclaw")
	if err := os.MkdirAll(filepath.Join(home, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	setup := exec.Command(node, "-e", `
const fs=require('fs'),path=require('path');const {DatabaseSync}=require('node:sqlite');const home=process.argv[1];
const profile=(r,e)=>({provider:'openai',type:'oauth',refresh:r,expires:e});
function own(id,profiles,usage){const d=path.join(home,'agents',id,'agent');fs.mkdirSync(d,{recursive:true});const db=new DatabaseSync(path.join(d,'openclaw-agent.sqlite'));
 db.exec('create table auth_profile_store(store_key text,store_json text);create table auth_profile_state(state_key text,state_json text)');
 db.prepare('insert into auth_profile_store values(?,?)').run('primary',JSON.stringify({profiles}));db.prepare('insert into auth_profile_state values(?,?)').run('primary',JSON.stringify({usageStats:usage||{}}));db.close();}
function shared(profiles,usage){const db=new DatabaseSync(path.join(home,'state','openclaw.sqlite'));db.exec('create table config_machine_state(state_key text primary key,value_json text not null,updated_at_ms integer not null)');
 if(profiles){const i=db.prepare('insert into config_machine_state values(?,?,0)');i.run('authProfiles.store',JSON.stringify({profiles}));i.run('authProfiles.state',JSON.stringify({usageStats:usage||{}}));}db.close();}
function config(c){fs.writeFileSync(path.join(home,'openclaw.json'),JSON.stringify(c));}
`+build, home)
	if out, err := setup.CombinedOutput(); err != nil {
		t.Fatalf("setup: %v %s", err, out)
	}
	out, err := exec.Command(node, "-e", strings.ReplaceAll(agentProbeJS, "/home/node/.openclaw", home)).Output()
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	var parsed struct {
		Agents []AgentAuthHealth `json:"agents"`
		SignIn *GatewaySignIn    `json:"signIn"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("%v in %s", err, out)
	}
	agents = map[string]AgentAuthHealth{}
	for _, a := range parsed.Agents {
		agents[a.Name] = a
	}
	return agents, parsed.SignIn
}

// Up to 2026.9.4: every folder is an agent, and nothing says "own sign-ins",
// even when the state database is there already.
func TestProbeOfAGatewayFedThroughVault(t *testing.T) {
	agents, signIn := probeIn(t, `
own('main',{'openai:a':profile('r1',1800000000000)},{'openai:a':{lastUsed:1700000000000,errorCount:2}});own('wire',{});shared(null);
config({agents:{list:[{id:'main'},{id:'wire'}]}});`)
	if signIn != nil {
		t.Fatalf("signIn %+v", signIn)
	}
	m := agents["main"]
	if len(agents) != 2 || !m.ProfilePresent || m.Inherited || m.ErrorCount != 2 || m.LastUsed == "" || len(m.Lineages) != 1 || agents["wire"].ProfilePresent {
		t.Fatalf("agents %+v", agents)
	}
}

// From 2026.9.5: the roster comes from the configuration, an agent without a
// sign-in of its own reads the shared one, and its own one wins.
func TestProbeOfAGatewayWithItsOwnSignIns(t *testing.T) {
	agents, signIn := probeIn(t, `
own('main',{});own('help',{'openai:a':profile('new',1900000000000)},{'openai:a':{lastUsed:1700000000000}});own('community',{});
shared({'openai:a':profile('old',1800000000000)},{'openai:a':{errorCount:3}});
config({agents:{entries:{help:{},community:{},fresh:{}}}});`)
	if signIn == nil || !signIn.OwnStore || strings.Join(signIn.Agents, ",") != "help,community,fresh" {
		t.Fatalf("signIn %+v", signIn)
	}
	help, community, fresh := agents["help"], agents["community"], agents["fresh"]
	if len(agents) != 3 {
		t.Fatalf("agents %+v", agents)
	}
	if !help.ProfilePresent || help.Inherited || help.Lineages[0] != lineageFingerprint("new") || help.ErrorCount != 0 {
		t.Errorf("own sign-in: %+v", help)
	}
	for _, a := range []AgentAuthHealth{community, fresh} {
		if !a.ProfilePresent || !a.Inherited || a.Lineages[0] != lineageFingerprint("old") || a.ErrorCount != 3 || a.Error != "" {
			t.Errorf("shared sign-in: %+v", a)
		}
	}
}

// Pressed again after one of two agents went through, the button asks for the
// other one only.
func TestStillToSignIn(t *testing.T) {
	now := time.Now()
	own := &GatewaySignIn{OwnStore: true, Agents: []string{"site", "chat"}}
	set := func(m map[string]time.Time) { signInOK.Lock(); signInOK.m = m; signInOK.Unlock() }
	defer set(map[string]time.Time{})
	for _, c := range []struct {
		name string
		ok   map[string]time.Time
		want string
	}{
		{"nobody yet", nil, "site,chat"},
		{"first went through", map[string]time.Time{"g/site": now.Add(-time.Minute)}, "chat"},
		{"another gateway's agent", map[string]time.Time{"x/site": now}, "site,chat"},
		{"long ago", map[string]time.Time{"g/site": now.Add(-time.Hour)}, "site,chat"},
		{"both just now", map[string]time.Time{"g/site": now, "g/chat": now}, "site,chat"},
	} {
		if c.ok == nil {
			c.ok = map[string]time.Time{}
		}
		set(c.ok)
		if got := stillToSignIn("g", own, now); !got.OwnStore || strings.Join(got.Agents, ",") != c.want {
			t.Errorf("%s: %+v, want %s", c.name, got, c.want)
		}
	}
	if stillToSignIn("g", nil, now) != nil {
		t.Error("a gateway fed through Vault got a list")
	}
	if strings.Join(own.Agents, ",") != "site,chat" {
		t.Error("the gateway's own list was changed")
	}
}

// Every test is a conversation of its own: a fixed one ends up in the archive
// of newer OpenClaw versions, which then refuse the test.
func TestTurnsDoNotReuseAConversation(t *testing.T) {
	for name, sh := range map[string]string{"daily": turnProbeSh, "after sign-in": agentTurnSh} {
		if !strings.Contains(sh, `--session-id "platform-healthcheck-$(date -u +%Y%m%d%H%M%S)"`) {
			t.Errorf("%s: %s", name, sh)
		}
	}
}
