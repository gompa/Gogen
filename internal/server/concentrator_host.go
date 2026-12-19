package server

import (
	"bufio"
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	mathrand "math/rand/v2"
	"net"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"gogen/internal/agent"
	"gogen/internal/config"
	"gogen/internal/tunnel"
)

// The web host's hub tunnel (CONCENTRATOR_PLAN.md §1.1, §2, §3): the GoGen
// side of the tunnel wire contract. The instance is always the initiator —
// one outbound wss:// tunnel to the hub, over which the hub proxies HTTP/1.1
// connections to this machine's web UI. The hub endpoint is built in
// (config.DefaultHubURL); only the API key is configuration.
//
// The host follows the automationHost pattern (automation_sched.go): it is
// started with the server and started/stopped live by the settings toggle, so
// enabling, disabling and pasting a key never needs a restart.

// Concentrator tunnel status states (ConcentratorStatus.State).
const (
	// ConcentratorStateOff: the tunnel is not enabled.
	ConcentratorStateOff = "off"
	// ConcentratorStateConnecting: a dial/handshake is in flight.
	ConcentratorStateConnecting = "connecting"
	// ConcentratorStateConnected: the tunnel is up and serving the web UI.
	ConcentratorStateConnected = "connected"
	// ConcentratorStateRetrying: waiting out a backoff before the next dial.
	ConcentratorStateRetrying = "retrying"
	// ConcentratorStateError: a terminal failure (revoked key, protocol
	// mismatch) — the tunnel stopped retrying.
	ConcentratorStateError = "error"
	// ConcentratorStateDisconnected: the kill switch closed the tunnel; it
	// stays down until it is re-enabled.
	ConcentratorStateDisconnected = "disconnected"
)

// Backoff bounds for the dial loop (CONCENTRATOR_PLAN.md §3.6): 1 s → 60 s
// with jitter, reset on hello_ok.
const (
	concentratorMinBackoff = time.Second
	concentratorMaxBackoff = 60 * time.Second
	// concentratorKickedBackoff is the floor after a `bye{reason:"kicked"}`:
	// two instances fighting for one slot would evict each other forever.
	concentratorKickedBackoff = 60 * time.Second
	// concentratorDefaultRetryAfter is the wait used for a quota/429 answer
	// whose Retry-After is not legible from the dial error.
	concentratorDefaultRetryAfter = 60 * time.Second
	// concentratorDialTimeout bounds one dial + hello handshake.
	concentratorDialTimeout = 20 * time.Second
	// concentratorControlQueue is the per-session control queue depth; the
	// event tap drops the oldest entry rather than blocking a turn.
	concentratorControlQueue = 32
	// concentratorControlMaxFrame bounds one newline-delimited JSON line read
	// from the control stream: the homebase's `bye` and `chat` frames are a
	// few KB (a chat message is clipped to 8000 runes), so this only ever
	// trips on a corrupt or hostile line.
	concentratorControlMaxFrame = 1 << 20
	// concentratorDefaultHeartbeatSecs is the control-stream stats cadence
	// when hello_ok does not carry one.
	concentratorDefaultHeartbeatSecs = 20
	// concentratorLabelLimit caps the session label an event may carry.
	concentratorLabelLimit = 80
	// concentratorControlWriteTimeout bounds one control-stream write, so a
	// wedged peer can never park the sender goroutine.
	concentratorControlWriteTimeout = 10 * time.Second
)

// ConcentratorStatus is the read-only hub-tunnel state the Hub settings tab
// and the status badge render. It is a plain snapshot: the client never
// polls, every config push carries the current one (CONCENTRATOR_PLAN.md
// §1.2, §1.3).
//
// It never carries the API key, the web token or anything from the
// conversation — only the state, the client label the hub assigned and the
// hub host.
type ConcentratorStatus struct {
	// State is one of the ConcentratorState* values.
	State string `json:"state"`
	// Enabled reports whether the tunnel is enabled at all.
	Enabled bool `json:"enabled"`
	// Locked reports that --hub / GOGEN_HUB owns the enable switch for this
	// run, so the settings toggle is greyed out.
	Locked bool `json:"locked,omitempty"`
	// Text is the one-line human status ("connected as work laptop",
	// "retrying in 30s", "off", …). The badge tooltip and the tab show it.
	Text string `json:"text,omitempty"`
	// ClientName is the user-assigned label from hello_ok (never derived from
	// the hello frame).
	ClientName string `json:"clientName,omitempty"`
	// AccountEmail is the hub account hello_ok echoed.
	AccountEmail string `json:"accountEmail,omitempty"`
	// Host is the hub host the tunnel dials (built-in endpoint, or
	// GOGEN_HUB_URL for a developer run).
	Host string `json:"host,omitempty"`
	// RetryInSecs counts down to the next dial while retrying.
	RetryInSecs int `json:"retryInSecs,omitempty"`
	// Detail is the retry reason ("unauthorized") or the error text.
	Detail string `json:"detail,omitempty"`
	// KeySet reports whether an API key is stored. The key itself is never
	// pushed to a browser.
	KeySet bool `json:"keySet,omitempty"`
	// ConnectedAt is when the current tunnel came up (RFC3339), empty while
	// offline.
	ConnectedAt string `json:"connectedAt,omitempty"`
}

// ConcentratorOpRequest is one Hub-tab operation sent client→server as a
// "hub_op" message: "test" runs the TLS + auth handshake and closes without
// enabling the tunnel, "disconnect" is the kill switch.
type ConcentratorOpRequest struct {
	Action string `json:"action"`
}

// concentratorHost owns the tunnel client lifecycle for the web host: the
// running loop's cancel func and generation, the live session and control
// stream, and the last status snapshot. It is the automationHost pattern
// (automation_sched.go): started with the server, started/stopped live by the
// settings toggle and the URL/key apply, stopped on shutdown.
type concentratorHost struct {
	// mu is a leaf lock: it guards the fields below and nothing else is taken
	// while holding it (no workspace lock, no registry lock, no tunnel call).
	mu      sync.Mutex
	gen     uint64
	cancel  context.CancelFunc
	session *tunnel.Session
	// control is the live control stream (nil while offline).
	control *concentratorControl
	// eventCh is the live control stream's queue, nil while offline: the
	// broadcast tap pushes here and drops when there is nowhere to send.
	eventCh chan concentratorEvent
	status  ConcentratorStatus
	// killed latches the kill switch: the loop stopped and nothing re-dials
	// until the tunnel is re-enabled or its configuration changes.
	killed bool
	// chat is the inbound hub chat ring buffer (concentrator_chat.go). It has
	// its own leaf lock and outlives a single tunnel: the control reader
	// appends to it and any session's hub_chat tool call reads it, so it is
	// deliberately NOT behind mu.
	chat hubChatRing
	// lastLog is the last lifecycle line written to the log, so a state is
	// logged once per transition instead of on every retry.
	lastLog string
	// trustWarned latches the one-time trust warning (CONCENTRATOR_PLAN.md
	// §1.4): the first time a tunnel comes up, the log says who can read the
	// traffic that now flows through the homebase.
	trustWarned bool
	// push, when set, fans a fresh config frame out to every attached client
	// after a status change so the settings tab and the badge converge
	// (CONCENTRATOR_PLAN.md §1.2). It is a function value installed by
	// NewServer instead of a direct broadcastConfigAll call because the
	// runtime-config registry calls into this host (applyConcentratorLive),
	// and a direct reference would form a package-initialization cycle with
	// decorateConfig, which reads the registry.
	push func()
	// storeKey, when set, persists a replacement key delivered by a rekeyed
	// answer the way the current key is stored (the config file, secret
	// forced). Same function-value reason as push.
	storeKey func(key string)
}

// concentratorEvent is one turn/approval notification for the control stream
// (CONCENTRATOR_PLAN.md §3.4). Only ids, a short label and a boolean: never
// prompt text, file contents, the web token or the API key.
type concentratorEvent struct {
	Kind    string
	Session string
	Label   string
	Error   bool
}

// statLine is the control stream's periodic stats frame.
type statLine struct {
	Type       string `json:"type"`
	TS         string `json:"ts"`
	Gogen      string `json:"gogen"`
	InstallID  string `json:"installId"`
	Workspace  string `json:"workspace"`
	Model      string `json:"model"`
	Sessions   int    `json:"sessions"`
	TurnActive int    `json:"turnActive"`
	Approvals  int    `json:"approvals"`
	WebPort    int    `json:"webPort"`
}

// eventLine is the control stream's event frame: concentratorEvent plus the
// envelope the contract pins.
type eventLine struct {
	Type    string `json:"type"`
	Kind    string `json:"kind"`
	Session string `json:"session"`
	Label   string `json:"label"`
	Error   bool   `json:"error"`
}

// installID is the per-process installation id the hello and stats frames
// carry (CONCENTRATOR_PLAN.md decision 19). P3 moves it beside the stored key;
// until then it is generated once per process, which still distinguishes a
// restart from a copied key file within one run.
var installID = newInstallID()

// newInstallID returns 16 random bytes as hex.
func newInstallID() string {
	var b [16]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return "unknown"
	}
	return hex.EncodeToString(b[:])
}

// gogenVersionString returns the "gogen/<rev>" identifier the hello frame and
// the stats line carry.
func gogenVersionString() string {
	rev := ""
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, st := range bi.Settings {
			if st.Key == "vcs.revision" && len(st.Value) >= 7 {
				rev = st.Value[:7]
				break
			}
		}
	}
	if rev == "" {
		rev = "dev"
	}
	return "gogen/" + rev
}

// ConcentratorStatusSnapshot returns the current tunnel status: the settings
// tab and the status badge render it, and every config push carries it.
func (s *Server) ConcentratorStatusSnapshot() ConcentratorStatus {
	if s == nil {
		return ConcentratorStatus{State: ConcentratorStateOff}
	}
	s.concentrator.mu.Lock()
	st := s.concentrator.status
	s.concentrator.mu.Unlock()
	// The enable switch and the stored-key flag are derived from the live
	// runtime overlay on every read, so a status pushed after a settings save
	// can never disagree with the values the tab just showed.
	cfg := s.ws.GetRuntimeConfig()
	st.Enabled = cfg.HubActive()
	st.Locked = cfg.HubLocked()
	st.KeySet = strings.TrimSpace(cfg.HubKey) != ""
	return st
}

// warnConcentratorTrust logs the trust warning once per process, the first
// time a tunnel actually comes up (CONCENTRATOR_PLAN.md §1.4): the traffic
// that now flows through the homebase is readable by its operator. TLS is on
// every hop, but the homebase is where TLS terminates, so this is stated
// rather than implied.
func (s *Server) warnConcentratorTrust(host string) {
	h := &s.concentrator
	h.mu.Lock()
	warn := !h.trustWarned
	h.trustWarned = true
	h.mu.Unlock()
	if warn {
		log.Printf("hub: traffic from this instance is relayed through %s; its operator can read everything the agent sees and can send commands to it", host)
	}
}

// setConcentratorStatus replaces the host's status snapshot and logs one
// lifecycle line per state transition. The log line is written in every mode
// (CONCENTRATOR_PLAN.md §1.3): "hub: connected as <name> to <host>",
// "hub: disabled", "hub: retrying in 30s (unauthorized)".
func (s *Server) setConcentratorStatus(st ConcentratorStatus, logLine string) {
	h := &s.concentrator
	h.mu.Lock()
	h.status = st
	changed := logLine != "" && logLine != h.lastLog
	if changed {
		h.lastLog = logLine
	}
	h.mu.Unlock()
	if changed {
		log.Print(logLine)
	}
	if h.push != nil {
		h.push()
	}
}

// startConcentrator starts the tunnel host when the enable rule says it is on
// (idempotent). It is the automationHost pattern: called from Server.Serve,
// from the settings toggle and from the key apply, so it runs with the server
// and follows a live configuration change without a restart.
func (s *Server) startConcentrator() {
	if s == nil || s.ws == nil {
		return
	}
	cfg := s.ws.GetRuntimeConfig()
	if !cfg.HubActive() {
		s.concentrator.mu.Lock()
		s.concentrator.killed = false
		s.concentrator.mu.Unlock()
		s.setConcentratorStatus(ConcentratorStatus{
			State: ConcentratorStateOff, Enabled: false, Text: "off",
		}, "hub: disabled")
		return
	}
	// Enabled without a key is a loud error, never a silent no-op: with the
	// endpoint built in, a missing key is the only thing that can be missing.
	if strings.TrimSpace(cfg.HubKey) == "" {
		s.setConcentratorError(concentratorNoKeyProblem, concentratorHostOf(hubBaseURL()))
		return
	}
	baseURL := hubBaseURL()
	if problem := concentratorEndpointProblem(baseURL); problem != "" {
		s.setConcentratorError(problem, concentratorHostOf(baseURL))
		return
	}
	h := &s.concentrator
	h.mu.Lock()
	if h.cancel != nil {
		h.mu.Unlock()
		return // already running
	}
	h.gen++
	gen := h.gen
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.killed = false
	h.mu.Unlock()

	s.setConcentratorStatus(ConcentratorStatus{
		State: ConcentratorStateConnecting, Enabled: true,
		Text: "connecting", Host: concentratorHostOf(baseURL),
	}, "")

	go s.concentratorLoop(ctx, cancel, gen)
}

// concentratorNoKeyProblem is the loud "enabled but nothing to authenticate
// with" message: the hub endpoint is built in, so a missing key is the only
// configuration error the tunnel can have.
const concentratorNoKeyProblem = "no hub API key is stored — run gogen --hub <api-key> or paste one in Settings → Hub"

// concentratorNoWebServerProblem is the terminal "nothing to tunnel" message:
// the tunnel proxies the local web UI, so a host with no listening web server
// has nothing to serve and must not keep dialing the hub.
const concentratorNoWebServerProblem = "the web server is not listening"

// hubBaseURL is the hub endpoint the tunnel dials and Test connection probes:
// the built-in default, or GOGEN_HUB_URL for a developer run.
func hubBaseURL() string { return config.HubURL() }

// setConcentratorError publishes a terminal configuration/handshake error
// (state error, detail named), logging it once per transition.
func (s *Server) setConcentratorError(detail, host string) {
	s.setConcentratorStatus(ConcentratorStatus{
		State: ConcentratorStateError, Enabled: true,
		Text: "error: " + detail, Detail: detail, Host: host,
	}, "hub: "+detail)
}

// stopConcentrator stops the tunnel host and closes the live tunnel at once
// (the settings toggle-off, a configuration change and server shutdown). The
// `bye` frame is advisory: the socket is closed immediately, so a wedged
// network can never keep the tunnel up (CONCENTRATOR_PLAN.md §3.10).
func (s *Server) stopConcentrator(byeReason string) {
	if s == nil {
		return
	}
	h := &s.concentrator
	h.mu.Lock()
	cancel := h.cancel
	session := h.session
	ctrl := h.control
	h.cancel = nil
	h.session = nil
	h.control = nil
	h.eventCh = nil
	h.gen++
	h.mu.Unlock()
	// The bye frame is advisory and bounded: one short write, no
	// acknowledgement, then the hard close that is the actual contract.
	if ctrl != nil && byeReason != "" {
		_ = ctrl.writeBye(byeReason)
	}
	if session != nil {
		_ = session.Close()
	}
	if ctrl != nil {
		ctrl.close()
	}
	if cancel != nil {
		cancel()
	}
}

// restartConcentrator stops and re-starts the tunnel host: the live apply for
// a key or enable change (CONCENTRATOR_PLAN.md §1.1: these apply immediately,
// unlike the restart-staged web_bind).
func (s *Server) restartConcentrator() {
	s.stopConcentrator("reconfiguring")
	s.concentrator.mu.Lock()
	s.concentrator.killed = false
	s.concentrator.lastLog = ""
	s.concentrator.mu.Unlock()
	s.startConcentrator()
}

// disconnectConcentrator is the kill switch (CONCENTRATOR_PLAN.md decision 26):
// it closes the tunnel immediately without waiting for a network round trip,
// and latches the tunnel down so the backoff loop does not re-dial it straight
// away. The latch clears on the next hub setting change — the Enable toggle
// switched off and on again, or a new API key (restartConcentrator, which
// applyConcentratorLive runs for both) — since there is no separate Connect
// control in the Hub tab.
func (s *Server) disconnectConcentrator() {
	if s == nil {
		return
	}
	h := &s.concentrator
	h.mu.Lock()
	cancel := h.cancel
	session := h.session
	ctrl := h.control
	h.cancel = nil
	h.session = nil
	h.control = nil
	h.eventCh = nil
	h.killed = true
	h.gen++
	h.mu.Unlock()
	// The kill switch writes nothing and waits for nothing: no bye round
	// trip, no flush — closing the socket is the whole action, which is what
	// makes it work when the network is wedged.
	if session != nil {
		_ = session.Close()
	}
	if ctrl != nil {
		ctrl.close()
	}
	if cancel != nil {
		cancel()
	}
	s.setConcentratorStatus(ConcentratorStatus{
		State: ConcentratorStateDisconnected, Enabled: true,
		Text:   "disconnected (kill switch)",
		Detail: "disconnected by user — toggle Enable off and on to reconnect",
		Host:   concentratorHostOf(hubBaseURL()),
	}, "hub: disconnected")
}

// concentratorKilled reports whether the kill switch is latched.
func (s *Server) concentratorKilled() bool {
	s.concentrator.mu.Lock()
	defer s.concentrator.mu.Unlock()
	return s.concentrator.killed
}

// concentratorLoop is the dial/backoff/serve loop. It runs until the tunnel is
// disabled, the homebase answers with a reason that forbids retrying, the
// kill switch fires, or the server shuts down.
//
// cancel belongs to ctx. The loop owns the context's lifetime: stopConcentrator
// cancels it through h.cancel when IT stops the loop, and a loop that returns on
// its own (a terminal hub answer, a missing key) must cancel it too — the event
// pump blocks on ctx.Done(), so an uncancelled ctx leaks that goroutine for the
// life of the process and every later re-enable adds another one draining the
// registry tap.
func (s *Server) concentratorLoop(ctx context.Context, cancel context.CancelFunc, gen uint64) {
	// The dial loop is one of the goroutines outside net/http, so a panic in
	// it is recovered here instead of taking the process down (§2.4).
	defer recoverGoroutine("hub tunnel")
	defer func() {
		cancel()
		h := &s.concentrator
		h.mu.Lock()
		if h.gen == gen {
			h.cancel = nil
			h.session = nil
			h.control = nil
			h.eventCh = nil
		}
		h.mu.Unlock()
	}()

	// The event tap is offered every broadcast; while the tunnel runs, this
	// goroutine forwards turn_end and approval frames onto the control stream.
	go s.concentratorEventPump(ctx)

	backoff := concentratorMinBackoff
	// A homebase that keeps answering "rekeyed" would otherwise spin this loop
	// as fast as the network allows: the first replacement re-dials at once,
	// the rest fall back to the backoff schedule.
	rekeys := 0
	for {
		if ctx.Err() != nil || s.concentratorKilled() {
			return
		}
		cfg := s.ws.GetRuntimeConfig()
		if !cfg.HubActive() {
			return
		}
		// The hub endpoint is built in (GOGEN_HUB_URL overrides it for a
		// developer run); the key is the only variable left.
		baseURL := hubBaseURL()
		host := concentratorHostOf(baseURL)
		apiKey := strings.TrimSpace(cfg.HubKey)
		if apiKey == "" {
			// Nothing to authenticate with: stop the loop with the loud error
			// instead of dialing unauthenticated. Pasting a key re-arms it.
			s.setConcentratorError(concentratorNoKeyProblem, host)
			return
		}

		dialCtx, cancel := context.WithTimeout(ctx, concentratorDialTimeout)
		session, err := tunnel.Dial(dialCtx, baseURL, apiKey, s.concentratorHello())
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return // shutting down or reconfiguring: not a failure
			}
			wait, keep := s.concentratorDialFailed(ctx, err, host, &backoff, &rekeys)
			if !keep {
				return
			}
			if wait > 0 && !sleepCtx(ctx, wait) {
				return
			}
			continue
		}

		// hello_ok: the backoff resets, so the first retry after a laptop
		// sleep/resume is ~1 s rather than the previous cap.
		backoff = concentratorMinBackoff
		rekeys = 0
		info := session.Info()
		s.serveConcentratorSession(ctx, session, info, host)
		if ctx.Err() != nil || s.concentratorKilled() {
			return
		}
		// No local web server to proxy to: the session just ended because of
		// that, not because the hub dropped it (serveConcentratorSession
		// published the error). Re-dialing would complete hello_ok and drop
		// again on every backoff step — an instance flapping online/offline
		// at the hub — so stop and report it instead.
		if int(s.webPort.Load()) == 0 {
			return
		}

		// The session ended on its own. What the hub said decides whether to
		// re-dial at all and after how long.
		reason, retryAfter := s.concentratorCloseReason()
		wait, keep := s.concentratorSessionEnded(reason, retryAfter, host, &backoff)
		if !keep {
			return
		}
		if !sleepCtx(ctx, wait) {
			return
		}
	}
}

// concentratorDialFailed applies the contract's reaction to a failed dial
// (CONCENTRATOR_PLAN.md §3.6) and reports how long to wait before the next
// one, or that the loop must stop. A wait of 0 means "re-dial at once" (the
// rekeyed path, which consumed a fresh key). backoff and rekeys are the loop's
// own state: the backoff doubles on every network failure, and the rekey count
// caps how many immediate re-dials the backoff may skip.
func (s *Server) concentratorDialFailed(ctx context.Context, err error, host string, backoff *time.Duration, rekeys *int) (wait time.Duration, keep bool) {
	decision := concentratorFailure(err)
	if decision.newKey != "" {
		// rekeyed: the replacement was queued by a dashboard rotation. Persist
		// it where the current key lives and re-dial immediately — the old key
		// was accepted for this one response only.
		s.persistConcentratorKey(decision.newKey)
		*rekeys++
		if *rekeys <= 2 {
			*backoff = concentratorMinBackoff
			return 0, true
		}
		// A homebase that keeps answering rekeyed must not spin the loop: fall
		// through to the ordinary backoff schedule.
		decision.newKey = ""
	}
	if decision.stop {
		s.setConcentratorStatus(ConcentratorStatus{
			State: ConcentratorStateError, Enabled: true,
			Text: "error: " + decision.detail, Detail: decision.detail, Host: host,
		}, "hub: stopped ("+decision.detail+")")
		s.broadcastNotice("hub", false, "Hub stopped: "+decision.detail)
		return 0, false
	}
	wait = decision.wait
	if wait <= 0 {
		wait = concentratorJitter(*backoff)
		*backoff = concentratorNextBackoff(*backoff)
	} else if wait > concentratorMaxBackoff {
		wait = concentratorMaxBackoff
	}
	s.setConcentratorRetrying(wait, decision.detail, host, "")
	return wait, true
}

// concentratorSessionEnded applies the contract's reaction to a session that
// ended on its own, given the reason the homebase gave (a `bye` frame, or "").
// It reports the wait before the next dial and whether the loop keeps running.
func (s *Server) concentratorSessionEnded(reason string, retryAfter time.Duration, host string, backoff *time.Duration) (wait time.Duration, keep bool) {
	switch reason {
	case "kicked":
		// Never fight for the slot: a dashboard kick backs off for at least a
		// minute and says so (CONCENTRATOR_PLAN.md §3.6).
		wait = max(concentratorKickedBackoff, retryAfter)
		s.setConcentratorRetrying(wait, "kicked", host,
			"The hub disconnected this instance (kicked); retrying in "+durationSecsText(wait))
		return wait, true
	case "revoked", "unknown_key", "protocol":
		// Stop retrying: pasting a fresh key on this machine is the only way
		// back, which is what makes "lost laptop" work.
		s.setConcentratorStatus(ConcentratorStatus{
			State: ConcentratorStateError, Enabled: true,
			Text: "error: " + reason, Detail: reason, Host: host,
		}, "hub: stopped ("+reason+")")
		s.broadcastNotice("hub", false, "Hub stopped: "+reason)
		return 0, false
	case "quota":
		wait = retryAfter
		if wait <= 0 {
			wait = concentratorDefaultRetryAfter
		}
		s.setConcentratorRetrying(wait, "quota", host, "")
		return wait, true
	case "rekeyed":
		// The homebase ended the tunnel to hand us a replacement key: the
		// reconnect picks the stored key up again.
		wait = concentratorJitter(*backoff)
		*backoff = concentratorNextBackoff(*backoff)
		s.setConcentratorRetrying(wait, "rekeyed", host, "")
		return wait, true
	}
	// A plain drop (socket failure, homebase restart, drain): exponential
	// backoff from 1 s with jitter.
	wait = concentratorJitter(*backoff)
	*backoff = concentratorNextBackoff(*backoff)
	detail := reason
	if detail == "" {
		detail = "connection closed"
	}
	s.setConcentratorRetrying(wait, detail, host, "")
	return wait, true
}

// setConcentratorRetrying publishes a "retrying in Ns" status (and logs it once
// per transition), optionally toasting the reason to every open tab.
func (s *Server) setConcentratorRetrying(wait time.Duration, detail, host, notice string) {
	secs := concentratorSecs(wait)
	s.setConcentratorStatus(ConcentratorStatus{
		State: ConcentratorStateRetrying, Enabled: true,
		Text:   fmt.Sprintf("retrying in %ds", secs),
		Detail: detail, Host: host, RetryInSecs: secs,
	}, fmt.Sprintf("hub: retrying in %ds (%s)", secs, detail))
	if notice != "" {
		s.broadcastNotice("hub", false, notice)
	}
}

// serveConcentratorSession serves the local web UI over one live tunnel and
// runs the control stream beside it. It returns when the session ends, the
// tunnel is stopped, or the hub says bye.
func (s *Server) serveConcentratorSession(ctx context.Context, session *tunnel.Session, info tunnel.HelloOK, host string) {
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()

	ctrl := s.startConcentratorControl(serveCtx, session, info)

	port := int(s.webPort.Load())
	if port == 0 {
		// Nothing to proxy to: the local web server is not listening (Serve
		// records the bound port before it starts the tunnel host, so this is
		// an embedded/hand-built server). Terminal, not a drop — the loop stops
		// instead of re-dialing. Close the control stream here too, so
		// h.control does not stay pointed at a dead stream hub_chat writes to.
		ctrl.close()
		s.recordConcentratorSession(nil, nil)
		// Drop anything the control reader recorded for this aborted session:
		// the loop returns without reading it, and a stale reason would decide
		// how a LATER session's end is handled.
		s.recordConcentratorClose("", 0)
		_ = session.Close()
		s.setConcentratorError(concentratorNoWebServerProblem, host)
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	s.warnConcentratorTrust(host)
	s.recordConcentratorSession(session, ctrl)
	s.setConcentratorStatus(ConcentratorStatus{
		State: ConcentratorStateConnected, Enabled: true,
		Text:       "connected as " + info.ClientName,
		ClientName: info.ClientName, AccountEmail: info.AccountEmail, Host: host,
		ConnectedAt: now,
	}, "hub: connected as "+info.ClientName+" to "+host)

	// Serve blocks until the session dies or ctx is cancelled; it closes the
	// session itself on cancel, so in-flight proxied connections go with it.
	_ = session.Serve(serveCtx, tunnel.ServeConfig{WebPort: port, WebToken: strings.TrimSpace(s.authToken)})

	cancelServe()
	ctrl.close()
	_ = session.Close()
	s.recordConcentratorSession(nil, nil)
}

// concentratorHello builds the hello frame: the contract's claims, none of
// which identity (the hub displays them escaped and never lets them affect
// routing or authorisation — decision 28).
func (s *Server) concentratorHello() tunnel.Hello {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = ""
	}
	return tunnel.Hello{
		Type:      "hello",
		Protocol:  tunnel.ProtocolVersion,
		Gogen:     gogenVersionString(),
		InstallID: installID,
		Hostname:  hostname,
		OS:        runtime.GOOS + "/" + runtime.GOARCH,
		Workspace: s.ws.GetWorkingDir(),
	}
}

// concentratorFailure classifies a failed dial into the contract's reactions
// (CONCENTRATOR_PLAN.md §3.6).
type concentratorFailureInfo struct {
	// stop ends the retry loop (revoked, unknown_key, protocol).
	stop bool
	// newKey is the replacement key a rekeyed answer carries.
	newKey string
	// wait is an explicit wait (Retry-After); 0 means use the backoff.
	wait time.Duration
	// detail is the short reason shown in the status and the log line.
	detail string
}

// concentratorFailure maps a dial error onto the contract's reaction table.
func concentratorFailure(err error) concentratorFailureInfo {
	var helloErr *tunnel.HelloError
	if errors.As(err, &helloErr) {
		switch helloErr.Code {
		case "revoked", "unknown_key", "protocol":
			return concentratorFailureInfo{stop: true, detail: helloErr.Code}
		case "rekeyed":
			if helloErr.NewKey != "" {
				return concentratorFailureInfo{newKey: helloErr.NewKey, detail: "rekeyed"}
			}
			return concentratorFailureInfo{stop: true, detail: "rekeyed without a replacement key"}
		case "quota":
			return concentratorFailureInfo{wait: concentratorRetryAfter(helloErr.Reason, concentratorDefaultRetryAfter), detail: "quota"}
		default:
			return concentratorFailureInfo{detail: helloErr.Code}
		}
	}
	// The dial error carries the HTTP status but not the headers, so a 429 is
	// detected by its status line and honoured with the standard wait.
	if msg := err.Error(); strings.Contains(msg, "429") {
		return concentratorFailureInfo{wait: concentratorDefaultRetryAfter, detail: "quota"}
	}
	return concentratorFailureInfo{detail: concentratorShortError(err)}
}

// concentratorRetryAfter reads a Retry-After-ish hint out of a reason string
// ("retry after 30s", "30", "30s"). Unparsable values fall back to def.
func concentratorRetryAfter(reason string, def time.Duration) time.Duration {
	fields := strings.Fields(strings.ToLower(reason))
	for i, f := range fields {
		candidate := f
		if candidate == "after" && i+1 < len(fields) {
			candidate = fields[i+1]
		}
		candidate = strings.TrimSuffix(strings.TrimSuffix(candidate, "seconds"), "secs")
		candidate = strings.TrimSuffix(strings.TrimSuffix(candidate, "second"), "sec")
		candidate = strings.TrimSuffix(candidate, "s")
		if n, err := parsePositiveInt(candidate); err == nil {
			return time.Duration(n) * time.Second
		}
	}
	return def
}

// concentratorShortError trims a dial error to a status-sized sentence.
func concentratorShortError(err error) string {
	msg := err.Error()
	msg = strings.TrimPrefix(msg, "tunnel: ")
	if i := strings.Index(msg, " (http "); i >= 0 {
		return strings.Trim(msg[i+7:], ")")
	}
	if len(msg) > 80 {
		msg = msg[:80]
	}
	return msg
}

// concentratorNextBackoff doubles d up to the 60 s cap.
func concentratorNextBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > concentratorMaxBackoff {
		return concentratorMaxBackoff
	}
	return d
}

// concentratorJitter applies ±20% jitter so a fleet of instances reconnecting
// after a homebase restart does not arrive in one burst.
func concentratorJitter(d time.Duration) time.Duration {
	spread := int64(d) / 5
	if spread <= 0 {
		return d
	}
	return time.Duration(int64(d) - spread + mathrand.Int64N(2*spread+1))
}

// loopbackWarnOnce limits the plaintext-loopback warning to one line per
// process: concentratorEndpointProblem runs on every dial attempt, so a
// retrying loop would otherwise repeat the warning on every backoff step.
var loopbackWarnOnce sync.Once

// concentratorEndpointProblem enforces the transport policy the tunnel client
// deliberately leaves to its caller (CONCENTRATOR_PLAN.md §3.1): TLS only, and
// a plaintext scheme only for a loopback dev host. The URL is built in
// (config.DefaultHubURL), so this only ever trips on the GOGEN_HUB_URL
// developer override.
func concentratorEndpointProblem(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "the hub URL is empty"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Sprintf("invalid hub URL %q", raw)
	}
	host := strings.ToLower(u.Hostname())
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		if host == "" {
			return fmt.Sprintf("invalid hub URL %q (no host)", raw)
		}
		return ""
	case "http", "ws":
		if loopback {
			loopbackWarnOnce.Do(func() {
				log.Printf("hub: WARNING: plaintext %s:// to the loopback host %s — development only; the tunnel sends the API key inside TLS", u.Scheme, host)
			})
			return ""
		}
		return fmt.Sprintf("refusing plaintext %s:// for %s — use https:// or wss://", u.Scheme, host)
	default:
		return fmt.Sprintf("unsupported hub URL scheme %q (want https or wss)", u.Scheme)
	}
}

// concentratorHostOf returns the host:port of a configured URL (never the path
// or query), for the status line and the log.
func concentratorHostOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}

// TestConcentrator runs the TLS + authentication handshake against the
// configured hub endpoint and key and closes the tunnel again, without
// enabling anything. It backs the Hub settings tab's Test connection button
// (CONCENTRATOR_PLAN.md §1.2).
func (s *Server) TestConcentrator(ctx context.Context, apiKey string) (ConcentratorStatus, error) {
	baseURL := hubBaseURL()
	apiKey = strings.TrimSpace(apiKey)
	if problem := concentratorEndpointProblem(baseURL); problem != "" {
		return ConcentratorStatus{State: ConcentratorStateError, Text: "error: " + problem, Detail: problem}, errors.New(problem)
	}
	if apiKey == "" {
		return ConcentratorStatus{State: ConcentratorStateError, Text: "error: " + concentratorNoKeyProblem, Detail: concentratorNoKeyProblem}, errors.New(concentratorNoKeyProblem)
	}
	dialCtx, cancel := context.WithTimeout(ctx, concentratorDialTimeout)
	defer cancel()
	session, err := tunnel.Dial(dialCtx, baseURL, apiKey, s.concentratorHello())
	if err != nil {
		info := concentratorFailure(err)
		detail := info.detail
		return ConcentratorStatus{State: ConcentratorStateError, Text: "error: " + detail, Detail: detail}, fmt.Errorf("hub test: %w", err)
	}
	info := session.Info()
	_ = session.Close()
	host := concentratorHostOf(baseURL)
	return ConcentratorStatus{
		State:        ConcentratorStateConnected,
		Enabled:      false,
		Text:         "connected as " + info.ClientName,
		ClientName:   info.ClientName,
		AccountEmail: info.AccountEmail,
		Host:         host,
		ConnectedAt:  time.Now().UTC().Format(time.RFC3339),
	}, nil
}

// persistConcentratorKey stores a replacement key delivered by a rekeyed
// answer, in the same place the current key lives (the runtime overlay and
// the config file), and re-arms the loop. The persist forces the secret write
// so a rotated key survives the restart it is meant for.
func (s *Server) persistConcentratorKey(newKey string) {
	if s == nil || s.ws == nil || strings.TrimSpace(newKey) == "" {
		return
	}
	log.Printf("hub: the hub rotated the API key; storing the replacement")
	h := &s.concentrator
	h.mu.Lock()
	store := h.storeKey
	h.mu.Unlock()
	if store != nil {
		store(newKey)
	}
}

// recordConcentratorSession stores the live session + control queue so the
// broadcast tap can reach it and the kill switch can close it (nil clears).
func (s *Server) recordConcentratorSession(session *tunnel.Session, ctrl *concentratorControl) {
	h := &s.concentrator
	h.mu.Lock()
	h.session = session
	h.control = ctrl
	if ctrl != nil {
		h.eventCh = ctrl.queue
	} else {
		h.eventCh = nil
	}
	h.mu.Unlock()
}

// concentratorCloseReason records how the last session ended, so the loop can
// pick the contract's reaction: the reason from a `bye` frame, or the last
// failure classification. Guarded by its own leaf lock.
func (s *Server) recordConcentratorClose(reason string, retryAfter time.Duration) {
	s.concentratorClose.mu.Lock()
	s.concentratorClose.reason = reason
	s.concentratorClose.retryAfter = retryAfter
	s.concentratorClose.mu.Unlock()
}

// concentratorCloseReason reads and clears the recorded close reason.
func (s *Server) concentratorCloseReason() (string, time.Duration) {
	s.concentratorClose.mu.Lock()
	defer s.concentratorClose.mu.Unlock()
	reason, after := s.concentratorClose.reason, s.concentratorClose.retryAfter
	s.concentratorClose.reason, s.concentratorClose.retryAfter = "", 0
	return reason, after
}

// concentratorClose records why the current session ended.
type concentratorClose struct {
	mu         sync.Mutex
	reason     string
	retryAfter time.Duration
}

// pushConcentratorEvent offers one event to the live control stream. It never
// blocks: the tap runs while turnMu is held on the turn path, so a full queue
// drops the oldest entry instead of stalling a turn (CONCENTRATOR_PLAN.md
// §3.4).
func (s *Server) pushConcentratorEvent(ev concentratorEvent) {
	if s == nil {
		return
	}
	h := &s.concentrator
	h.mu.Lock()
	ch := h.eventCh
	h.mu.Unlock()
	if ch == nil {
		return // offline: nothing to send to
	}
	sendDropOldest(ch, ev)
}

// sendDropOldest enqueues v without ever blocking, dropping the oldest queued
// value when the buffer is full.
func sendDropOldest[T any](ch chan T, v T) {
	select {
	case ch <- v:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- v:
	default:
	}
}

// sleepCtx waits d or until ctx is done, reporting whether the wait completed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

// durationSecsText renders a wait as "30s" for a notice.
func durationSecsText(d time.Duration) string {
	return fmt.Sprintf("%ds", concentratorSecs(d))
}

// concentratorSecs renders a wait as whole seconds, rounding up: the jittered
// backoff starts at 0.8 s, which truncation turned into "retrying in 0s".
func concentratorSecs(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return int((d + time.Second - 1) / time.Second)
}

// parsePositiveInt parses a strictly positive integer.
func parsePositiveInt(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty")
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("not a number")
		}
		n = n*10 + int(r-'0')
		if n > 86400 {
			return 0, errors.New("too large")
		}
	}
	if n <= 0 {
		return 0, errors.New("not positive")
	}
	return n, nil
}

// concentratorControl is the live control stream (CONCENTRATOR_PLAN.md §3.4):
// one yamux stream the instance opens after hello_ok. It carries JSON lines
// for the stats heartbeat and turn/approval events, and reads the homebase's
// `bye` frames and hub chat lines.
//
// The stats and event frames carry nothing content-bearing: ids, counters, a
// short user-assigned label and booleans — never prompt text, file contents,
// the web token or the API key. Hub chat is the one deliberate exception: a
// chat message is text the user (or the agent on the user's behalf) chose to
// send into the homebase's room, and it travels only in its own `chat` frame
// (concentrator_chat.go).
type concentratorControl struct {
	conn net.Conn
	// queue carries the events the broadcast tap produced for this session;
	// the sender goroutine drains it.
	queue chan concentratorEvent
	// writeMu serialises the JSON lines (stats and events come from the same
	// goroutine, but the bye reply on cancellation may race it).
	writeMu   sync.Mutex
	closeOnce sync.Once
	closed    chan struct{}
}

// close ends the control stream once.
func (c *concentratorControl) close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		close(c.closed)
		_ = c.conn.Close()
	})
}

// byeFrame is the instance's half of the cancellation contract
// (CONCENTRATOR_PLAN.md §3.10).
type byeFrame struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

// writeBye sends the advisory bye frame with a short write deadline. It never
// waits for an acknowledgement: the hard close is the contract.
func (c *concentratorControl) writeBye(reason string) error {
	data, err := json.Marshal(byeFrame{Type: "bye", Reason: reason})
	if err != nil {
		return fmt.Errorf("marshal bye: %w", err)
	}
	data = append(data, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(time.Second))
	_, err = c.conn.Write(data)
	return err
}

// writeLine marshals one message and writes it as a JSON line with a bounded
// write deadline, so a wedged peer cannot park the sender.
func (c *concentratorControl) writeLine(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal control line: %w", err)
	}
	data = append(data, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(concentratorControlWriteTimeout))
	if _, err := c.conn.Write(data); err != nil {
		return fmt.Errorf("write control line: %w", err)
	}
	return nil
}

// startConcentratorControl opens the control stream and starts its sender and
// reader goroutines. A stream that cannot be opened is not fatal: the tunnel
// itself still serves the web UI, the stats just do not flow.
func (s *Server) startConcentratorControl(ctx context.Context, session *tunnel.Session, info tunnel.HelloOK) *concentratorControl {
	conn, err := session.OpenStream()
	if err != nil {
		log.Printf("hub: open control stream: %v", err)
		return nil
	}
	ctrl := &concentratorControl{
		conn:   conn,
		queue:  make(chan concentratorEvent, concentratorControlQueue),
		closed: make(chan struct{}),
	}
	// The tap must see this session's queue before the first stats line goes
	// out, so a turn ending right after the dial is not lost.
	s.recordConcentratorSession(session, ctrl)

	heartbeat := time.Duration(info.HeartbeatSecs) * time.Second
	if heartbeat <= 0 {
		heartbeat = concentratorDefaultHeartbeatSecs * time.Second
	}
	go s.concentratorControlSender(ctx, ctrl, heartbeat)
	go s.concentratorControlReader(ctx, session, ctrl)
	return ctrl
}

// concentratorControlSender writes the stats heartbeat and every queued event.
func (s *Server) concentratorControlSender(ctx context.Context, ctrl *concentratorControl, heartbeat time.Duration) {
	// The control sender is one of the goroutines outside net/http (§2.4).
	defer recoverGoroutine("hub control sender")
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	sendStats := func() {
		if err := ctrl.writeLine(s.concentratorStatLine()); err != nil {
			// A control write failure means the tunnel is no longer usable:
			// close the stream so the reader ends and the loop re-dials.
			ctrl.close()
		}
	}
	sendStats()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ctrl.closed:
			return
		case ev := <-ctrl.queue:
			line := eventLine{Type: "event", Kind: ev.Kind, Session: ev.Session, Label: ev.Label, Error: ev.Error}
			if err := ctrl.writeLine(line); err != nil {
				ctrl.close()
				return
			}
		case <-ticker.C:
			sendStats()
		}
	}
}

// concentratorControlReader reads the homebase's control-stream frames. The
// homebase ends the tunnel with a `bye` frame and pushes hub chat lines
// (`{"type":"chat","from":…,"text":…,"ts":…}`); anything else is ignored.
//
// Frames are newline-delimited JSON. Each line is bounded by
// concentratorControlMaxFrame: the stream comes from the network, so a line
// that never ends must not be able to grow the buffer without bound. A line
// that does not parse — or one over the bound — is skipped rather than ending
// the reader: the `bye` frames the tunnel's lifecycle depends on arrive on
// this same stream.
func (s *Server) concentratorControlReader(ctx context.Context, session *tunnel.Session, ctrl *concentratorControl) {
	defer recoverGoroutine("hub control reader")
	reader := bufio.NewReaderSize(ctrl.conn, 4096)
	for {
		line, ok, err := readControlLine(reader, concentratorControlMaxFrame)
		if err != nil {
			return
		}
		if !ok || len(line) == 0 {
			continue // oversized or blank line
		}
		var frame struct {
			Type           string `json:"type"`
			Reason         string `json:"reason"`
			RetryAfterSecs int    `json:"retryAfterSecs"`
			// Hub chat (concentrator_chat.go): the sender the homebase
			// reports, the message body and the homebase's timestamp.
			From string `json:"from"`
			Text string `json:"text"`
			TS   string `json:"ts"`
		}
		if err := json.Unmarshal(line, &frame); err != nil {
			continue
		}
		switch frame.Type {
		case "chat":
			// Inbound chat goes straight into the session's user queue (see
			// deliverHubChat), so the agent runs a turn on it at the next idle
			// boundary. It is off the reader loop's critical path: the enqueue
			// only broadcasts and wakes the delivery worker.
			s.deliverHubChat(frame.From, frame.Text, frame.TS)
			continue
		case "bye":
		default:
			continue
		}
		reason := strings.ToLower(strings.TrimSpace(frame.Reason))
		s.recordConcentratorClose(reason, time.Duration(frame.RetryAfterSecs)*time.Second)
		// The frame is advisory, the close is the contract (§3.10): a kicked
		// or revoked tunnel must not keep serving streams while we wait.
		ctrl.close()
		_ = session.Close()
		return
	}
}

// readControlLine reads one newline-terminated line, returning it without its
// terminator. A line longer than max is discarded up to its newline and
// reported as ok=false with a nil error, so an oversized frame cannot grow the
// buffer or end the reader; a non-nil error is a real stream failure.
func readControlLine(r *bufio.Reader, max int) (line []byte, ok bool, err error) {
	var buf []byte
	tooLong := false
	for {
		chunk, err := r.ReadSlice('\n')
		if len(chunk) > 0 && !tooLong {
			if len(buf)+len(chunk) > max {
				tooLong, buf = true, nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		switch {
		case err == nil:
			if tooLong {
				return nil, false, nil
			}
			return bytes.TrimRight(buf, "\r\n"), true, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue // partial line: keep reading up to the newline
		default:
			return nil, false, err
		}
	}
}

// concentratorStatLine builds the stats frame from the live registry: nothing
// is probed over HTTP, the numbers come straight from the sessions the server
// already holds (CONCENTRATOR_PLAN.md §3.4).
func (s *Server) concentratorStatLine() statLine {
	line := statLine{
		Type:      "stats",
		TS:        time.Now().UTC().Format(time.RFC3339),
		Gogen:     gogenVersionString(),
		InstallID: installID,
		Workspace: s.ws.GetWorkingDir(),
		WebPort:   int(s.webPort.Load()),
	}
	runtimes := s.registry.runtimes()
	line.Sessions = len(runtimes)
	for _, rt := range runtimes {
		if active, _ := rt.turnState(); active {
			line.TurnActive++
		}
		line.Approvals += rt.approvalCount()
		if line.Model == "" {
			line.Model = rt.agent.CurrentModel()
		}
	}
	return line
}

// concentratorSessionLabel is the short label an event carries: the
// user-assigned session label, and nothing else. The label the agent derives
// on its own is the first user message, so a derived label is deliberately not
// sent — only a deliberate rename leaves the machine (CONCENTRATOR_PLAN.md
// §3.4: ids, labels and booleans only).
func concentratorSessionLabel(a *agent.Agent) string {
	if a == nil || !a.SessionLabelRenamed() {
		return ""
	}
	return concentratorScrubLabel(a.SessionLabelSnapshot())
}

// concentratorScrubLabel caps a label and strips control characters.
func concentratorScrubLabel(label string) string {
	var b strings.Builder
	for _, r := range label {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= concentratorLabelLimit {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// broadcastNotice pushes a UI notice to every attached client of every live
// session (the settings tab and the badge show the tunnel state, so every open
// tab has to converge on a failure).
func (s *Server) broadcastNotice(kind string, success bool, content string) {
	if s == nil || s.registry == nil {
		return
	}
	msg := WSMessage{Type: "notice", Kind: kind, Success: success, Content: content}
	for _, rt := range s.registry.runtimes() {
		rt.broadcast(msg)
	}
}

// portOfAddr returns the TCP port of a listener address (0 when it cannot be
// determined, which leaves the tunnel unstarted rather than proxying to a
// wrong port).
func portOfAddr(addr net.Addr) int {
	if addr == nil {
		return 0
	}
	_, portStr, err := net.SplitHostPort(addr.String())
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return 0
	}
	return port
}

// WebPort returns the port the local web server is listening on (0 before
// Serve). The concentrator stats line reports it.
func (s *Server) WebPort() int {
	if s == nil {
		return 0
	}
	return int(s.webPort.Load())
}

// applyConcentratorLive re-evaluates the tunnel after any of the three
// concentrator settings changed. Enable, disable and URL/key changes apply
// immediately — live, not restart-staged: the user is in the web UI when
// toggling, so a restart-staged change would be invisible until the next run
// (CONCENTRATOR_PLAN.md §1.1).
func (s *Server) applyConcentratorLive() {
	// The hub_chat tool follows the enable switch live: turning the hub on
	// adds it to every live session, turning it off takes it away.
	s.installHubChat()
	s.restartConcentrator()
}
