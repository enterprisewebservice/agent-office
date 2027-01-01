package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
)

// Re-authenticate for gateways that keep their own sign-ins (2027-01-01).
//
// Up to OpenClaw 2026.9.4 a new ChatGPT sign-in reaches a gateway through
// Vault -> ExternalSecret -> Secret -> a file in the pod -> the
// codex-auth-sync sidecar -> the agents' stores. From 2026.9.5 the running
// gateway owns its sign-ins (state/openclaw.sqlite, plus one store per agent)
// and nothing opens that file any more. The Re-authenticate button kept
// writing to Vault and reported success while the agent stayed signed out.
//
// For such a gateway the button now runs the gateway's own sign-in,
// `openclaw models auth login --device-code`, in its pod: this server hands
// the one-time code to the browser and reports the outcome. The gateway talks
// to OpenAI and saves the tokens itself, so they pass through neither this
// server nor the browser, and nothing restarts. A code that is never entered
// changes nothing.
//
// A sign-in belongs to one agent. Agents without their own read the gateway's
// shared store, which no command can replace while the gateway runs, so a
// gateway with two agents takes two codes, one per agent.

// GatewaySignIn says that a gateway keeps its own sign-ins, and for which
// agents the button should ask. Absent for gateways fed through Vault.
type GatewaySignIn struct {
	OwnStore bool     `json:"ownStore"`
	Agents   []string `json:"agents"`
}

// signInFresh is how long an agent that was signed in and then answered is
// left out when the button is pressed again.
const signInFresh = 30 * time.Minute

// signInOK remembers when an agent ("gateway/agent") was last signed in and
// answered.
var signInOK = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

// stillToSignIn is the list for the button: when a gateway's first agent went
// through and its second did not, pressing again asks for the second only.
// With every agent fresh, or none, it is the whole list.
func stillToSignIn(gateway string, own *GatewaySignIn, now time.Time) *GatewaySignIn {
	if own == nil {
		return nil
	}
	signInOK.Lock()
	defer signInOK.Unlock()
	var left []string
	for _, a := range own.Agents {
		if at, ok := signInOK.m[gateway+"/"+a]; !ok || now.Sub(at) > signInFresh {
			left = append(left, a)
		}
	}
	if len(left) == 0 {
		left = own.Agents
	}
	return &GatewaySignIn{OwnStore: own.OwnStore, Agents: left}
}

// SignInStart is what the browser needs to show: the one-time code.
type SignInStart struct {
	ID              string `json:"id"`
	Agent           string `json:"agent"`
	UserCode        string `json:"userCode"`
	VerificationURL string `json:"verificationUrl"`
}

// SignInState is the progress of one sign-in: waiting (for the code), testing
// (saved, the agent is answering a test turn), done, or failed.
type SignInState struct {
	State   string      `json:"state"`
	Message string      `json:"message,omitempty"`
	Turn    *TurnHealth `json:"turn,omitempty"`
}

const openAIDevicePage = "https://auth.openai.com/codex/device"

// signInStartSh starts one sign-in for agent $1 and returns as soon as its
// code is on the screen. The sign-in itself keeps waiting in the pod, with its
// output in a folder only the gateway's user can read. An earlier one for the
// same agent that still waits is ended first: two would compete for the
// gateway's single sign-in slot.
const signInStartSh = `umask 077
if pkill -f "models auth login --provider openai --device-code --agent $1\$" 2>/dev/null; then sleep 2; fi
d=$(mktemp -d /tmp/signin-XXXXXXXXXX) || exit 1
(openclaw models auth login --provider openai --device-code --agent "$1" >"$d/out" 2>&1 </dev/null; echo $? >"$d/exit") >/dev/null 2>&1 &
i=0
while [ $i -lt 45 ] && [ ! -f "$d/exit" ] && ! grep -qE '[A-Z0-9]{4}-[A-Z0-9]{4,6}' "$d/out" 2>/dev/null; do sleep 1; i=$((i+1)); done
echo "id=${d##*/}"
cat "$d/out"`

// signInPollSh reports on the sign-in with id $1.
const signInPollSh = `d=/tmp/$1
if [ ! -d "$d" ]; then echo state=gone; exit 0; fi
if [ -f "$d/exit" ]; then echo "state=ended $(cat "$d/exit")"; else echo state=waiting; fi
cat "$d/out"`

// agentTurnSh gives agent $1 one test turn with message $2, like turnProbeSh.
const agentTurnSh = `printf 'agent=%s\n' "$1"; openclaw agent --agent "$1" --session-id "platform-healthcheck-$(date -u +%Y%m%d%H%M%S)" --message "$2" --json 2>&1`

var (
	signInIDRE   = regexp.MustCompile(`^signin-[A-Za-z0-9]{10}$`)
	signInCodeRE = regexp.MustCompile(`\b[A-Z0-9]{4}-[A-Z0-9]{4,6}\b`)
	signInURLRE  = regexp.MustCompile(`https://auth\.openai\.com/[A-Za-z0-9/_-]+`)
	anyEscapeRE  = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")
)

// signInTurns remembers the test turn that follows a saved sign-in, by id. A
// nil entry means it is running. Lost on a restart, and then simply run again.
var signInTurns = struct {
	sync.Mutex
	m map[string]*TurnHealth
}{m: map[string]*TurnHealth{}}

// cleanSignInLines strips the terminal decoration (colours, box drawing) from
// what the command printed and returns the non-empty lines.
func cleanSignInLines(out string) []string {
	out = anyEscapeRE.ReplaceAllString(out, "")
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.Map(func(r rune) rune {
			if r >= 0x2500 && r <= 0x25FF { // box drawing, blocks, shapes
				return ' '
			}
			return r
		}, l)
		l = strings.Join(strings.Fields(l), " ")
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// signInError turns the command's last words into one sentence for a person.
func signInError(lines []string) string {
	all := strings.Join(lines, " ")
	switch {
	case strings.Contains(all, "timed out after"):
		return "The code was not entered within 15 minutes, so nothing changed. Start again for a new code."
	case len(lines) == 0:
		return "The gateway ended the sign-in without saying why."
	}
	last := lines[len(lines)-1]
	if len(last) > 300 {
		last = last[:300] + "…"
	}
	return last
}

// parseSignInStart reads what signInStartSh printed.
func parseSignInStart(out string) (s SignInStart, errText string) {
	lines := cleanSignInLines(out)
	if len(lines) > 0 && strings.HasPrefix(lines[0], "id=") {
		s.ID = strings.TrimPrefix(lines[0], "id=")
		lines = lines[1:]
	}
	if !signInIDRE.MatchString(s.ID) {
		return SignInStart{}, "The gateway could not start a sign-in."
	}
	text := strings.Join(lines, " ")
	s.UserCode = signInCodeRE.FindString(text)
	if s.UserCode == "" {
		return SignInStart{}, signInError(lines)
	}
	s.VerificationURL = signInURLRE.FindString(text)
	if s.VerificationURL == "" {
		s.VerificationURL = openAIDevicePage
	}
	return s, ""
}

// parseSignInPoll reads what signInPollSh printed: waiting, saved or failed.
func parseSignInPoll(out string) (state, errText string) {
	lines := cleanSignInLines(out)
	if len(lines) == 0 {
		return "failed", "The gateway did not answer."
	}
	head, rest := lines[0], lines[1:]
	switch {
	case head == "state=waiting":
		return "waiting", ""
	case head == "state=ended 0":
		return "saved", ""
	case head == "state=ended 143": // ended by a later start for the same agent
		return "failed", "A newer sign-in for this agent was started, so this one ended."
	case strings.HasPrefix(head, "state=ended"):
		return "failed", signInError(rest)
	}
	return "failed", "This sign-in is no longer known to the gateway. Start again for a new code."
}

// execInGateway runs a command in the gateway's running openclaw container.
func (h *CodexHandler) execInGateway(ctx context.Context, gateway string, limit time.Duration, command ...string) (string, error) {
	pods, err := h.clients.Clientset.CoreV1().Pods(h.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: gatewayNameLabel + "=" + gateway,
	})
	if err != nil {
		return "", fmt.Errorf("listing gateway pods: %w", err)
	}
	podName := ""
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil {
			podName = p.Name
			break
		}
	}
	if podName == "" {
		return "", fmt.Errorf("no running gateway pod")
	}
	execCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req := h.clients.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").Name(podName).Namespace(h.namespace).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: openclawContainer,
			Command:   command,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(h.clients.Config, http.MethodPost, req.URL())
	if err != nil {
		return "", fmt.Errorf("building executor: %w", err)
	}
	var stdout, stderr bytes.Buffer
	if err := exec.StreamWithContext(execCtx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr}); err != nil {
		return stdout.String(), fmt.Errorf("exec in %s: %w (%s)", podName, err, firstLine(stderr.String()))
	}
	return stdout.String(), nil
}

// ownSignInGateway answers whether `gateway` is a Codex gateway here that
// keeps its own sign-ins, and for which agents. Nothing from the request
// reaches a pod unless it matches a name found this way.
func (h *CodexHandler) ownSignInGateway(ctx context.Context, gateway string) (*GatewaySignIn, int, string) {
	gateways, err := h.discoverGateways(ctx)
	if err != nil {
		return nil, http.StatusInternalServerError, "could not list the gateways"
	}
	for _, g := range gateways {
		if g.name != gateway {
			continue
		}
		probe := h.probeGatewayAgents(ctx, gateway)
		if probe.signIn == nil || !probe.signIn.OwnStore {
			if probe.err != "" {
				return nil, http.StatusBadGateway, "could not read the gateway: " + probe.err
			}
			return nil, http.StatusConflict, "this gateway takes its sign-in from Vault"
		}
		return probe.signIn, http.StatusOK, ""
	}
	return nil, http.StatusNotFound, "no such gateway"
}

// StartGatewaySignIn handles POST /codex-auth/gateways/{gateway}/signin with
// {"agent": "<id>"}.
func (h *CodexHandler) StartGatewaySignIn(w http.ResponseWriter, r *http.Request) {
	gateway := r.PathValue("gateway")
	var body struct {
		Agent string `json:"agent"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		sendJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 80*time.Second)
	defer cancel()
	own, status, problem := h.ownSignInGateway(ctx, gateway)
	if problem != "" {
		sendJSON(w, status, map[string]string{"error": problem})
		return
	}
	if !containsString(own.Agents, body.Agent) {
		sendJSON(w, http.StatusBadRequest, map[string]string{"error": "no such agent on this gateway"})
		return
	}
	out, err := h.execInGateway(ctx, gateway, 60*time.Second, "sh", "-c", signInStartSh, "signin-start", body.Agent)
	if err != nil {
		log.Printf("codex sign-in %s/%s: %v", gateway, body.Agent, err)
		sendJSON(w, http.StatusBadGateway, map[string]string{"error": "The gateway could not start a sign-in."})
		return
	}
	start, problem := parseSignInStart(out)
	if problem != "" {
		log.Printf("codex sign-in %s/%s: no code: %s", gateway, body.Agent, problem)
		sendJSON(w, http.StatusBadGateway, map[string]string{"error": problem})
		return
	}
	start.Agent = body.Agent
	log.Printf("codex sign-in %s/%s: started, waiting for the code", gateway, body.Agent)
	sendJSON(w, http.StatusOK, start)
}

// GatewaySignInState handles GET /codex-auth/gateways/{gateway}/signin/{id}
// with ?agent=<id>. A saved sign-in is only "done" once the agent answered.
func (h *CodexHandler) GatewaySignInState(w http.ResponseWriter, r *http.Request) {
	gateway, id, agent := r.PathValue("gateway"), r.PathValue("id"), r.URL.Query().Get("agent")
	if !signInIDRE.MatchString(id) {
		sendJSON(w, http.StatusBadRequest, map[string]string{"error": "no such sign-in"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	own, status, problem := h.ownSignInGateway(ctx, gateway)
	if problem != "" {
		sendJSON(w, status, map[string]string{"error": problem})
		return
	}
	if !containsString(own.Agents, agent) {
		sendJSON(w, http.StatusBadRequest, map[string]string{"error": "no such agent on this gateway"})
		return
	}

	signInTurns.Lock()
	turn, known := signInTurns.m[id]
	signInTurns.Unlock()
	if known {
		sendJSON(w, http.StatusOK, turnState(turn))
		return
	}

	out, err := h.execInGateway(ctx, gateway, 20*time.Second, "sh", "-c", signInPollSh, "signin-poll", id)
	if err != nil {
		log.Printf("codex sign-in %s/%s: %v", gateway, agent, err)
		sendJSON(w, http.StatusBadGateway, map[string]string{"error": "The gateway did not answer."})
		return
	}
	state, problem := parseSignInPoll(out)
	if state != "saved" {
		sendJSON(w, http.StatusOK, SignInState{State: state, Message: problem})
		return
	}

	// Saved. Prove it: OpenAI has to answer the agent once.
	signInTurns.Lock()
	_, known = signInTurns.m[id]
	if !known {
		signInTurns.m[id] = nil
	}
	signInTurns.Unlock()
	if !known {
		log.Printf("codex sign-in %s/%s: saved, testing", gateway, agent)
		first := len(own.Agents) > 0 && own.Agents[0] == agent
		go h.testAfterSignIn(gateway, agent, id, first)
	}
	sendJSON(w, http.StatusOK, turnState(nil))
}

// turnState words the test turn after a saved sign-in; nil = still running.
func turnState(turn *TurnHealth) SignInState {
	switch {
	case turn == nil:
		return SignInState{State: "testing"}
	case turn.OK:
		return SignInState{State: "done", Turn: turn}
	}
	return SignInState{
		State:   "failed",
		Message: "The sign-in was saved, but the agent did not answer: " + turn.Error,
		Turn:    turn,
	}
}

// testAfterSignIn runs the test turn and drops the cached reading of the
// gateway. The daily probe asks the gateway's first agent, so its result also
// replaces that gateway's daily one: the card and the alert follow at once.
func (h *CodexHandler) testAfterSignIn(gateway, agent, id string, first bool) {
	t0 := time.Now()
	th := TurnHealth{CheckedAt: t0.UTC().Format(time.RFC3339), Agent: agent}
	out, err := h.execInGateway(context.Background(), gateway, 150*time.Second, "sh", "-c", agentTurnSh, "signin-test", agent, turnProbeMessage)
	if err != nil {
		_, th.Error = failedTurn(out, err.Error())
	} else {
		_, th.OK, th.Error = parseTurnOutput(out)
	}
	th.Seconds = float64(time.Since(t0).Milliseconds()) / 1000
	log.Printf("codex sign-in %s/%s: test turn ok=%v in %.1fs %s", gateway, agent, th.OK, th.Seconds, th.Error)

	if th.OK {
		signInOK.Lock()
		signInOK.m[gateway+"/"+agent] = time.Now()
		signInOK.Unlock()
	}
	if first {
		recordTurn(gateway, th)
	}
	h.probeMu.Lock()
	delete(h.agentCacheByGW, gateway)
	h.probeMu.Unlock()
	signInTurns.Lock()
	signInTurns.m[id] = &th
	signInTurns.Unlock()
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
