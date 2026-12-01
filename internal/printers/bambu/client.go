package bambu

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chrisjohnson/printer-dashboard/internal/config"
	"github.com/chrisjohnson/printer-dashboard/internal/printers"
	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// hmsHealthyStreakThreshold is the number of consecutive reports with a
// present, healthy gcode_state and an absent "hms" key required before
// handleReport decays stale HMSErrors/HMSWarnings. See handleReport's HMS
// block for the full policy and rationale.
const hmsHealthyStreakThreshold = 2

// completeIdleStreakThreshold is the number of consecutive "idle" reports
// required before handleReport allows an "idle" gcode_state to overwrite a
// latched State="complete". Bambu firmware briefly reports SUCCESS right
// after a print finishes, then settles to IDLE on the very next MQTT push —
// without this latch, State flickers complete->idle within 1-2 reports and a
// connected dashboard client sees COMPLETE flash and vanish. See
// handleReport's State block for the full policy. Any non-idle, non-complete
// state (e.g. a new print starting) still overrides "complete" immediately;
// only the complete->idle edge is latched.
const completeIdleStreakThreshold = 2

// initialConnectBackoffBase is the starting backoff duration used by
// Connect's initial-connect retry loop (1s, 2s, 4s, 8s, 16s, capped at
// initialConnectBackoffMax). Retries are indefinite — see Connect's doc
// comment for rationale.
const initialConnectBackoffBase = 1 * time.Second

// initialConnectBackoffMax caps the doubling backoff in Connect's retry
// loop, matching the ceiling already used for AutoReconnect via
// SetMaxReconnectInterval below, for consistency between the two retry
// paths.
const initialConnectBackoffMax = 30 * time.Second

// reportSilenceTimeout is the duration to wait after subscribing and sending
// pushall before warning that the printer may be in LAN Mode (which prevents
// cloud MQTT reports from arriving). A printer in LAN Mode stops publishing
// to Bambu's cloud MQTT broker by design, so the dashboard shows it as
// permanently offline with no indication of why. This timeout surfaces that
// condition as a actionable warning rather than silent failure.
const reportSilenceTimeout = 60 * time.Second

// defaultAuthCheckEvery is how often the client re-verifies its Bambu cloud
// credentials against the cloud API while it is connected.
//
// The dashboard used to check the token exactly once, at startup, and then
// trust that verdict forever. A token that died days later — which is the
// normal case: they expire, and Bambu revokes them when you sign in again
// elsewhere — left MQTT in a silent reconnect loop while the UI kept showing
// the last picture it had, blamed "pingresp not received", and never mentioned
// that the real cause was a credential only a human can renew. Five minutes is
// cheap (one small GET per account) and bounds how long that lie can run.
const defaultAuthCheckEvery = 5 * time.Minute

// authCheckFirstDelay is the short delay before the first credential check
// after connecting, so a client that comes up healthy does not spend a round
// trip re-confirming what startup just proved.
const authCheckFirstDelay = 20 * time.Second

// validateTemp checks that a temperature value is within [min, max] and
// returns a pointer to it if valid, or nil (with a log warning) if out
// of range.  The current codebase uses two temperature ranges for chamber
// values: -50..100 for ChamberTemp (ambient temperatures can dip below
// zero) and 0..100 for ChamberTargetTemp (the chamber heater can only
// raise temperature from ambient, never below it).
func validateTemp(id string, value float64, min, max float64) *float64 {
	if value < min || value > max {
		log.Printf("bambu %s: temperature %.1f out of range [%.0f, %.0f], ignoring", id, value, min, max)
		return nil
	}
	return &value
}

// Client implements the printers.Printer interface for Bambu Lab printers.
//
// Default mode: cloud MQTT via Bambu's infrastructure (no LAN mode required).
// LAN Mode support: surface a warning if no reports arrive within
// reportSilenceTimeout (see K-106). Full local broker support is tracked
// separately and not implemented here.
type Client struct {
	cfg         config.PrinterDef
	cloud       *BambuCloudClient
	mu          sync.RWMutex
	status      printers.PrinterStatus
	mqttClient  mqtt.Client
	camIPCamURL string
	model       string // printer model (e.g., "H2S", "P1S", "X1C") from config or cloud API

	// signer produces the RSA-SHA256 "header" envelope that post-2024 Bambu
	// firmware requires on print-namespace commands. Nil when no signing
	// credentials could be loaded.
	signer *commandSigner

	// signRequired is set the first time the printer rejects an unsigned print
	// command with err_code 84033543. Older firmware (the P1S) accepts
	// unsigned commands, so signing is opt-in per printer rather than assumed,
	// and the flag avoids paying a rejected command on every call.
	signRequired atomic.Bool

	// StatusCh is an optional channel that receives the full printer status
	// after each report parse. If nil, no status updates are emitted.
	// The channel should be buffered to avoid blocking MQTT processing.
	StatusCh chan printers.PrinterStatus

	// hmsHealthyStreak counts consecutive reports where gcode_state was
	// present and mapped to a healthy (non-error, non-FAILED) state while
	// the "hms" key itself was absent (not refreshed). Used by handleReport
	// to decay/clear stale HMSErrors/HMSWarnings if firmware simply stops
	// sending "hms" once a condition resolves, instead of sending an
	// explicit "hms: []". See handleReport's HMS block for the full policy.
	hmsHealthyStreak int

	// completeIdleStreak counts consecutive "idle"-mapped reports seen while
	// State is latched to "complete". Used by handleReport to require
	// completeIdleStreakThreshold consecutive idle reports before letting
	// "idle" overwrite a "complete" state, guarding against the brief
	// SUCCESS->IDLE flicker Bambu firmware exhibits right after a print
	// finishes. See handleReport's State block for the full policy.
	completeIdleStreak int

	// Print-job elapsed tracking, used to fill PrinterStatus.ElapsedTime.
	// Bambu's report carries mc_remaining_time but no total or elapsed time,
	// so the dashboard has to measure elapsed itself in order to show a total
	// print time (elapsed + remaining). printStart is when the current job
	// was first observed actively printing (zero = no job being tracked);
	// pausedAt is when the current pause began (zero = not paused); pausedFor
	// accumulates finished pause intervals so wall-clock spent paused is not
	// counted as printing. All three reset when a report leaves both the
	// printing and paused states. Guarded by mu, same as status.
	printStart time.Time
	pausedAt   time.Time
	pausedFor  time.Duration

	// nowFn is the time source for elapsed tracking. Test-only seam so unit
	// tests can advance a clock deterministically instead of sleeping.
	nowFn func() time.Time

	// brokerOverride, when non-empty, replaces the derived cloud MQTT broker
	// address in Connect. Test-only seam so unit tests can point the client
	// at a local TCP listener instead of Bambu's real cloud broker.
	brokerOverride string

	// connectBackoffBase overrides initialConnectBackoffBase when non-zero.
	// Test-only seam to keep the initial-connect retry loop's backoff
	// schedule fast in unit tests.
	connectBackoffBase time.Duration

	// connectBackoffMax overrides initialConnectBackoffMax when non-zero.
	// Test-only seam, paired with connectBackoffBase.
	connectBackoffMax time.Duration

	// firstReportCh is closed when the first report arrives after a
	// (re)connection. Used by the silence-warning goroutine started in
	// onConnect to stop waiting once a report has been received.
	firstReportCh chan struct{}

	// reportSilenceWarned guards against logging the LAN Mode silence
	// warning more than once per connection lifecycle.
	reportSilenceWarned sync.Once

	// ackWaiters holds one entry per in-flight command, keyed by
	// "<namespace>:<firmware command>" (e.g. "print:gcode_line"), that
	// publishCommand registers before publishing and handleReport delivers
	// to when the firmware's reply arrives. A slice per key because two
	// commands of the same kind can legitimately be in flight (rapid jog
	// clicks). Guarded by ackMu.
	ackMu      sync.Mutex
	ackWaiters map[string][]chan commandACK

	// lastStatusReport is when the last report carrying real print status
	// (as opposed to a bare command ACK or an empty heartbeat) was parsed.
	// Drives the staleness refresh in keepStatusFresh: some printers (the
	// H2S reliably, over cloud MQTT) push status only on certain changes and
	// otherwise go quiet for long stretches, leaving the dashboard showing a
	// stale snapshot indefinitely. Guarded by mu.
	lastStatusReport time.Time

	// freshGen is bumped on every (re)connect so a previously started
	// keepStatusFresh goroutine can tell it has been superseded and exit
	// instead of leaking one goroutine per reconnect. Guarded by mu.
	freshGen uint64

	// ackTimeout bounds how long publishCommand waits for a firmware reply.
	// Defaults to commandAckTimeout; a field rather than a bare constant so
	// tests can keep the no-reply path fast without mutating package state.
	ackTimeout time.Duration

	// statusStaleTimeout / freshCheckEvery bound the staleness refresh in
	// keepStatusFresh. Fields for the same reason as ackTimeout: so tests can
	// exercise the refresh without waiting a real minute.
	statusStaleTimeout time.Duration
	freshCheckEvery    time.Duration

	// authCheckEvery overrides defaultAuthCheckEvery for the credential
	// watchdog in watchAuth. Test-only seam, same reasoning as ackTimeout.
	authCheckEvery time.Duration

	// authInvalid is the cached verdict of the credential watchdog: the cloud
	// API has rejected our token AND the cloud is the transport we depend on,
	// so the dashboard is genuinely blind. Mirrored onto
	// PrinterStatus.AuthInvalid. Guarded by mu.
	authInvalid bool

	// cloudDegraded is the other half of that verdict: the cloud credential was
	// rejected but the printer is live over LAN, so readings keep flowing and
	// only cloud-dependent capability (remote access, the cloud-reported camera
	// URL) is lost. Guarded by mu.
	cloudDegraded bool

	// retryBackoff is the doubling delay between full sweeps of the transport
	// candidate list, reset on a successful session. Guarded by mu.
	retryBackoff time.Duration

	// activeTransport is which MQTT path the current session is riding, and
	// doubles as the sticky preference for the next reconnect. Empty until a
	// session is established. Guarded by mu.
	activeTransport transportKind

	// transportLost is signalled by onConnectionLost so Connect can tear down
	// and walk the candidate list again — including switching to a different
	// transport. Buffered size 1; each Connect iteration makes a fresh one.
	transportLost chan struct{}
}

// commandACK is the firmware's reply to a command we published. Bambu echoes
// the command back on the report topic with "result" set to success or failed
// plus a "reason"; unlike Snapmaker's Moonraker there is no HTTP status to
// check, so this is the only signal that a command actually took effect.
type commandACK struct {
	Command string
	Result  string
	Reason  string
	ErrCode *int
}

// commandRejectedError is a firmware rejection of a command we published. The
// numeric code is carried so callers can branch on the command-verification
// family (84033543..84033548) instead of matching on human-readable text.
type commandRejectedError struct {
	Cmd    string
	Reason string
	Code   int
}

func (e *commandRejectedError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("printer rejected %s: %s (err_code %d)", e.Cmd, e.Reason, e.Code)
	}
	return fmt.Sprintf("printer rejected %s: %s", e.Cmd, e.Reason)
}

// failed renders a human-readable error for a non-success ACK. The caller
// wraps it with the usual "bambu <id>: " prefix so it reads like every other
// error on this path.
func (a commandACK) failed(cmdName string) error {
	msg := strings.TrimSpace(a.Reason)
	if msg == "" {
		msg = a.Result
	}
	code := 0
	if a.ErrCode != nil {
		code = *a.ErrCode
	}
	return &commandRejectedError{Cmd: cmdName, Reason: msg, Code: code}
}

// New creates a new Bambu printer client for cloud MQTT connectivity.
//
// The cloud client must already be authenticated (Login or LoginWithToken called).
func New(cfg config.PrinterDef, cloud *BambuCloudClient) *Client {
	status := printers.PrinterStatus{
		ID:         cfg.ID,
		Name:       cfg.Name,
		Type:       "bambu",
		HasChamber: IsH2S(cfg.Model),
	}

	return &Client{
		cfg:                cfg,
		cloud:              cloud,
		status:             status,
		model:              cfg.Model, // pre-populate from config if available
		ackTimeout:         commandAckTimeout,
		statusStaleTimeout: defaultStatusStaleTimeout,
		freshCheckEvery:    defaultFreshCheckEvery,
	}
}

// SetModel sets the printer model name (e.g., "H2S", "P1S", "X1C").
// This is used for camera URL format detection when ipcam_url is not available.
// It also re-derives the HasChamber capability flag, since SetModel runs
// after New() in server.go and may change the effective model (e.g. when the
// config omits Model and it's only learned later via the cloud API).
func (c *Client) SetModel(model string) {
	c.mu.Lock()
	c.model = model
	c.mu.Unlock()

	s := c.Status()
	s.HasChamber = IsH2S(model)
	c.setStatus(s)
}

// ID returns the printer's unique identifier.
func (c *Client) ID() string { return c.cfg.ID }

// Name returns the printer's human-readable name.
func (c *Client) Name() string { return c.cfg.Name }

// Status returns the current cached status. Safe for concurrent use.
func (c *Client) Status() printers.PrinterStatus {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.status
}

// setStatus updates the cached status under the write lock and sends the
// updated status on StatusCh if configured. The send is non-blocking to avoid
// slowing down MQTT processing.
func (c *Client) setStatus(s printers.PrinterStatus) {
	c.mu.Lock()
	// HMSExplicitClear describes the one report that produced this push, so it
	// is dropped from the *cached* copy while still going out on the channel.
	// Every other publisher (markTransportLost, SetModel, an auth verdict)
	// builds its status from Status(), and without this they would re-broadcast
	// a clear the printer asserted some reports ago as if it had just arrived —
	// which the server would act on by resetting dismissals for nothing.
	cached := s
	cached.HMSExplicitClear = false
	c.status = cached
	c.mu.Unlock()

	if c.StatusCh != nil {
		select {
		case c.StatusCh <- s:
		default:
			// Channel full, drop update (reader is slow)
		}
	}
}

// CameraStreams returns the available camera/display streams for this printer.
func (c *Client) CameraStreams() []printers.CameraStream {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var streams []printers.CameraStream

	if c.camIPCamURL != "" {
		// Use the URL from MQTT report — it already has the right format.
		// H2S-series printers only expose a single chamber camera; a
		// second stream was previously guessed at /streaming/live/2, but
		// that path 404s on real hardware (confirmed against a live H2S),
		// so it's not offered here.
		streams = append(streams, printers.CameraStream{
			URL:   c.camIPCamURL,
			Type:  "internal",
			Label: "Camera",
		})
		return streams
	}

	// Fallback: construct URL from config (host + access code)
	if c.cfg.Host != "" && c.cfg.AccessCode != "" {
		if UsesRTSPS(c.model) {
			// RTSPS stream on port 322 (requires LAN mode enabled on printer).
			streams = append(streams, printers.CameraStream{
				URL:   fmt.Sprintf("rtsps://bblp:%s@%s:322/streaming/live/1", c.cfg.AccessCode, c.cfg.Host),
				Type:  "internal",
				Label: "BirdsEye Camera",
			})
		} else {
			// P1S, A1 series use bambus:// binary TLS protocol on port 6000.
			streams = append(streams, printers.CameraStream{
				URL:   fmt.Sprintf("bambus://%s:6000?token=%s", c.cfg.Host, c.cfg.AccessCode),
				Type:  "internal",
				Label: "Camera",
			})
		}
		return streams
	}

	return nil
}

// Connect establishes the MQTT session and begins listening for reports.
// Blocks until the context is cancelled (caller should run in a goroutine).
//
// Each pass ranks the available transports (see transportCandidates) and takes
// the first whose handshake completes; on a dropped session it walks the list
// again, so a printer that loses one path fails over to the other instead of
// hammering the dead one. Retries are indefinite with doubling backoff capped at
// initialConnectBackoffMax, and stop promptly on cancellation.
//
// Paho's own AutoReconnect is deliberately OFF here. It is a single-broker
// feature: it would reconnect to whichever broker it first liked, so it cannot
// fail over, and — the reason this used to be invisible for eight days — it
// swallows CONNACK refusals, so a rejected credential never reached an error
// handler. Driving the loop ourselves makes every refusal observable and lets
// the reason be recorded per transport.
func (c *Client) Connect(ctx context.Context) error {
	// Credentials outlive connections and outlive transports: a token that
	// expires while we are happily talking to a printer over LAN is still a
	// problem (remote access silently dies), it is just no longer blindness.
	go c.watchAuth(ctx)

	for {
		if ctx.Err() != nil {
			return nil
		}

		specs := c.transportCandidates()
		if len(specs) == 0 {
			c.markNoTransport()
			if !sleepUntilCancelled(ctx, noTransportRetryEvery) {
				return nil
			}
			continue
		}

		lost := make(chan struct{}, 1)
		c.mu.Lock()
		c.transportLost = lost
		c.mu.Unlock()

		var held mqtt.Client
		var heldKind transportKind
		for _, spec := range specs {
			client, err := c.dial(ctx, spec, lost)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				c.recordTransportFailure(spec, err)
				continue
			}
			held, heldKind = client, spec.kind
			break
		}

		if held == nil {
			// Every candidate refused us. The per-attempt reasons were already
			// recorded by recordTransportFailure; back off and walk the list
			// again rather than spinning.
			if !sleepUntilCancelled(ctx, c.nextRetryDelay()) {
				return nil
			}
			continue
		}

		c.resetRetryBackoff()
		c.mu.Lock()
		c.mqttClient = held
		c.mu.Unlock()
		c.setTransportLive(heldKind)

		select {
		case <-ctx.Done():
			if held.IsConnected() {
				held.Disconnect(1000)
				log.Printf("bambu %s: disconnected from %s MQTT", c.cfg.ID, heldKind)
			}
			return nil
		case <-lost:
			if !sleepUntilCancelled(ctx, transportLostDelay) {
				return nil
			}
		}
	}
}

// dial builds a Paho client for one transport and performs the initial connect.
// Returns the connected client, or an error describing why this path is not
// usable right now. AutoReconnect is off: Connect owns the retry and failover
// loop so that a refusal here is a verdict about *this* transport.
func (c *Client) dial(ctx context.Context, spec transportSpec, lost chan struct{}) (mqtt.Client, error) {
	opts := mqtt.NewClientOptions().
		AddBroker(spec.broker).
		SetClientID(fmt.Sprintf("printer-dashboard-%s-%d", c.cfg.ID, time.Now().UnixNano())).
		SetUsername(spec.username).
		SetPassword(spec.password).
		SetTLSConfig(&tls.Config{
			InsecureSkipVerify: true, // Bambu's certs (cloud and printer-local) are not in the system store
		}).
		SetOnConnectHandler(func(client mqtt.Client) { c.onConnect(client, spec.kind) }).
		SetConnectionLostHandler(func(client mqtt.Client, err error) { c.onConnectionLost(client, err, spec.kind, lost) }).
		SetAutoReconnect(false).
		SetConnectTimeout(15 * time.Second).
		SetKeepAlive(30 * time.Second).
		SetPingTimeout(10 * time.Second).
		SetCleanSession(true)

	client := mqtt.NewClient(opts)
	token := client.Connect()
	if !token.WaitTimeout(20 * time.Second) {
		client.Disconnect(250)
		return nil, fmt.Errorf("MQTT connection timeout to %s", spec.broker)
	}
	if err := token.Error(); err != nil {
		client.Disconnect(250)
		return nil, err
	}
	return client, nil
}

// recordTransportFailure stores why a transport was unusable.
//
// A refusal means different things per transport and the fixes are unrelated,
// so they must not share a message: on cloud the *account token* was rejected
// (sign in again), while on LAN the *device access code* was wrong (edit
// access_code in config.yaml). Reporting a bad access code as an expired
// sign-in would send the user to the one screen that cannot fix it.
func (c *Client) recordTransportFailure(spec transportSpec, err error) {
	log.Printf("bambu %s: %s MQTT unavailable: %v", c.cfg.ID, spec.kind, err)

	if isAuthRejection(err) {
		c.handleAuthRejection(spec.kind)
		return
	}
	c.noteTransportError(spec.kind, describeTransport(err))
}

// handleAuthRejection routes a credential refusal to the right verdict for the
// transport that produced it.
func (c *Client) handleAuthRejection(kind transportKind) {
	if kind == transportLAN {
		c.noteTransportError(transportLAN, "the printer rejected the configured access code — check access_code in config.yaml")
		return
	}
	c.markCloudAuthRejected()
}

// nextRetryDelay doubles the backoff across full sweeps of the candidate list,
// capped, so a persistently unreachable printer settles into a slow poll
// instead of a storm.
func (c *Client) nextRetryDelay() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()

	base := initialConnectBackoffBase
	if c.connectBackoffBase > 0 {
		base = c.connectBackoffBase
	}
	max := initialConnectBackoffMax
	if c.connectBackoffMax > 0 {
		max = c.connectBackoffMax
	}

	if c.retryBackoff == 0 {
		c.retryBackoff = base
	}
	d := c.retryBackoff
	if d > max {
		d = max
	}
	c.retryBackoff = d * 2
	if c.retryBackoff > max {
		c.retryBackoff = max
	}
	return d
}

func (c *Client) resetRetryBackoff() {
	c.mu.Lock()
	c.retryBackoff = 0
	c.mu.Unlock()
}

// markNoTransport explains a printer with no usable path configured at all.
func (c *Client) markNoTransport() {
	if c.cfg.Host == "" && (c.cloud == nil || c.cloud.Token() == "") {
		// Neither a local address nor an account: nothing to try. Registered
		// anyway (see initPrinters) so the card names the cause instead of the
		// printer quietly not existing on the dashboard.
		c.MarkAuthUnavailable(noAccountReason)
		return
	}
	c.markTransportLost("No MQTT path is configured for this printer — it has neither a local host and access code nor cloud credentials.")
}

// sleepUntilCancelled waits for d, returning false if ctx was cancelled first.
func sleepUntilCancelled(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// onConnect is called when an MQTT client connects (or reconnects). kind names
// which transport produced this session, so everything below — the cert install,
// the pushall, the silence watchdog — runs identically over LAN or cloud. The
// protocol reference confirms this is legitimate: "Command behavior over LAN is
// identical to cloud, including the signature gate."
func (c *Client) onConnect(client mqtt.Client, kind transportKind) {
	log.Printf("bambu %s: %s MQTT connected (or reconnected)", c.cfg.ID, kind)

	// Reset the first-report channel so the silence warning timer can
	// monitor the next connection's report stream, and stamp a fresh
	// status-freshness baseline for this connection generation.
	c.mu.Lock()
	c.firstReportCh = make(chan struct{})
	c.lastStatusReport = time.Now()
	c.freshGen++
	freshGen := c.freshGen
	c.mu.Unlock()

	// Subscribe to the printer's report topic
	topic := fmt.Sprintf("device/%s/report", c.cfg.Serial)
	token := client.Subscribe(topic, 0, c.handleReport)
	if token.WaitTimeout(10 * time.Second) {
		if err := token.Error(); err != nil {
			log.Printf("bambu %s: subscribe error: %v", c.cfg.ID, err)
			return
		}
	}
	log.Printf("bambu %s: subscribed to %s", c.cfg.ID, topic)

	// Post-2024 firmware rejects signed-only print commands unless it has been
	// told to trust our certificate. The trust store is RAM-only, so this has
	// to happen on every connect, not just the first one.
	c.installAppCert(client)

	// Request a full status push to get current state
	c.requestPushAll(client)

	// Start a goroutine that warns if no reports arrive within the
	// silence timeout. This catches the common case of a printer in
	// LAN Mode (which stops publishing to cloud MQTT by design) —
	// without this warning, the dashboard shows the printer as
	// permanently offline with no indication of why.
	go c.silenceWarning(client)

	// Keep the dashboard's view fresh even on printers that go quiet.
	go c.keepStatusFresh(freshGen)
}

// statusStaleTimeout is how long the client may go without a report carrying
// real status before it asks the printer for a full one. statusFreshCheckInterval
// is how often that is re-evaluated.
//
// This exists because Bambu printers are not consistent about pushing status to
// the cloud broker: a P1S pushes deltas on nearly every change, while an H2S was
// observed pushing nothing at all between events — so its dashboard card kept
// showing whatever snapshot arrived at connect time (a frozen "unhomed" flag and
// a chamber light shown as on while the bulb was physically off, both of which
// read to the user as "the buttons do nothing"). Requesting a pushall when the
// stream has gone quiet bounds that staleness instead of inheriting it forever.
//
// The threshold is deliberately generous: OpenBambuAPI warns that pushall can
// cause lag on the P1P's weak hardware at intervals under 5 minutes, and a
// printer that is pushing normally never trips this timer at all.
const (
	defaultStatusStaleTimeout = 60 * time.Second
	defaultFreshCheckEvery    = 10 * time.Second
)

// keepStatusFresh re-requests a full status push whenever the status stream has
// gone quiet for statusStaleTimeout. It exits when a newer connection supersedes
// it (freshGen no longer matches), so exactly one runs per live connection.
func (c *Client) keepStatusFresh(gen uint64) {
	ticker := time.NewTicker(c.freshCheckEvery)
	defer ticker.Stop()
	for range ticker.C {
		c.mu.RLock()
		superseded := c.freshGen != gen
		quietFor := time.Since(c.lastStatusReport)
		staleAfter := c.statusStaleTimeout
		client := c.mqttClient
		c.mu.RUnlock()

		if superseded {
			return
		}
		if quietFor < staleAfter || client == nil || !client.IsConnected() {
			continue
		}

		// Re-baseline before sending so a printer that still doesn't answer
		// gets one request per timeout window rather than one per tick.
		c.mu.Lock()
		c.lastStatusReport = time.Now()
		c.mu.Unlock()

		log.Printf("bambu %s: no status report for %v, requesting full push", c.cfg.ID, staleAfter)
		c.requestPushAll(client)
	}
}

// silenceWarning waits for the first report after connection. If none
// arrives within reportSilenceTimeout, it logs a warning that the
// printer may be in LAN Mode.
func (c *Client) silenceWarning(_ mqtt.Client) {
	select {
	case <-c.firstReportCh:
		return // first report arrived — nothing to warn about
	case <-time.After(reportSilenceTimeout):
		c.mu.RLock()
		serial := c.cfg.Serial
		c.mu.RUnlock()
		c.reportSilenceWarned.Do(func() {
			log.Printf("bambu %s: no MQTT reports received in %.0f seconds after subscribing — printer may be in LAN Mode (which stops publishing to cloud MQTT by design). See GitHub issue #22.", serial, reportSilenceTimeout.Seconds())
		})
	}
}

// requestPushAll sends a pushall command to get the full printer state.
func (c *Client) requestPushAll(client mqtt.Client) {
	topic := fmt.Sprintf("device/%s/request", c.cfg.Serial)
	payload := `{"pushing":{"command":"pushall","version":1,"push_target":1}}`
	token := client.Publish(topic, 0, false, []byte(payload))
	if token.WaitTimeout(5 * time.Second) {
		if err := token.Error(); err != nil {
			log.Printf("bambu %s: pushall error: %v", c.cfg.ID, err)
		}
	}
}

// authRejectedReason is what the card says when the cloud has refused our
// credential. It is written to carry the three things a reader needs and the
// old message carried none of: what stopped (live updates), whose fault it is
// (the dashboard's sign-in, not the printer), and what to do about it (sign in
// again). It deliberately does not mention MQTT, tokens or JWTs — the reader
// cannot act on any of those.
const authRejectedReason = "Bambu Lab sign-in has expired, so live updates have stopped. The printer itself is fine — reconnect your Bambu account to resume."

// noAccountReason is the variant for a dashboard that has no Bambu account at
// all, as opposed to one whose account stopped working. Same banner, different
// instruction: there is nothing to reconnect when nothing was ever connected.
const noAccountReason = "No Bambu Lab account is connected to this dashboard, so this printer cannot be reached. Add your Bambu account to start live updates."

// MarkAuthUnavailable records that this printer cannot be reached because the
// dashboard has no usable Bambu cloud credentials for it at all.
//
// Exported for the server's registration path: a Bambu printer configured
// without working credentials used to be dropped on the floor with a line in
// the log, so the dashboard simply had fewer printers than the config did and
// nothing on screen explained the difference. Showing a card that names the
// cause is strictly better than an empty grid.
func (c *Client) MarkAuthUnavailable(reason string) {
	c.mu.Lock()
	c.authInvalid = true
	c.mu.Unlock()
	c.markTransportLost(reason)
}

// isAuthRejection reports whether an error means "the credential was refused"
// as opposed to "the link failed".
//
// The string matching is not laziness: paho surfaces a CONNACK refusal as an
// unexported-ish sentinel in a subpackage (packets.ErrorRefusedNotAuthorised,
// "not Authorized") and wraps it opaquely, so the text is the stable contract.
// Both spellings are checked because Bambu's broker and paho disagree on
// Authorised/Authorized.
func isAuthRejection(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrAuthRejected) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "not Authorized") ||
		strings.Contains(msg, "Not Authorised") ||
		strings.Contains(msg, "Username or Password in unknown format")
}

// describeTransport turns a raw transport error into a phrase that names what
// actually happened.
//
// The raw paho strings are diagnostics, not explanations: "MQTT disconnected:
// pingresp not received, disconnecting" was what a dead Bambu sign-in looked
// like in the UI for eight straight days, and it told the reader nothing about
// either the cause or the fix. Anything unrecognised is passed through verbatim
// rather than swallowed — a weird error is still better than a vague one.
func describeTransport(err error) string {
	if err == nil {
		return "the connection was closed"
	}
	msg := err.Error()
	switch {
	case isAuthRejection(err):
		return authRejectedReason
	case strings.Contains(msg, "pingresp not received"):
		return "the printer stopped answering keep-alives — it is probably off or off the network"
	case strings.Contains(msg, "timed out"), strings.Contains(msg, "timeout"):
		return "the print server did not answer in time"
	case strings.Contains(msg, "connection refused"):
		return "the print server refused the connection — is the printer on and reachable?"
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "dial tcp"):
		return "the print server could not be reached from this machine"
	default:
		return msg
	}
}

// markTransportLost records that the dashboard lost its transport to the
// printer (cloud MQTT down, or the initial connect never succeeding).
//
// Losing the link is not a printer fault, so it must not be rendered as one.
// When the printer has reported at least once, its last real state is kept
// and flagged Stale — a print does not stop because the dashboard went blind,
// and replacing the status with State="error" throws away the temperatures,
// progress and layer count the user is watching. Only a printer that has
// never reported anything (nothing to preserve) falls back to a plain error.
func (c *Client) markTransportLost(reason string) {
	c.mu.Lock()
	haveData := !c.lastStatusReport.IsZero()
	authInvalid := c.authInvalid
	cloudDegraded := c.cloudDegraded
	c.mu.Unlock()

	s := c.Status()
	s.Online = false
	// Carried on every marking so a credential verdict set before this call
	// cannot be silently dropped by a later transport hiccup.
	s.AuthInvalid = authInvalid
	s.CloudDegraded = cloudDegraded
	if haveData {
		s.Stale = true
		s.StaleReason = reason
	} else {
		s.State = "error"
		s.ErrorMsg = reason
	}
	c.setStatus(s)
}

// watchAuth periodically re-verifies the cloud credential for as long as this
// client lives. See defaultAuthCheckEvery for why MQTT health alone cannot
// answer that question.
func (c *Client) watchAuth(ctx context.Context) {
	interval := c.authCheckEvery
	if interval <= 0 {
		interval = defaultAuthCheckEvery
	}

	timer := time.NewTimer(authCheckFirstDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		c.checkCloudAuth()
		timer.Reset(interval)
	}
}

// checkCloudAuth performs one credential verification and records the verdict.
func (c *Client) checkCloudAuth() {
	if c.cloud == nil {
		return
	}

	err := c.cloud.VerifyToken()
	switch {
	case err == nil:
		c.clearCloudAuthProblem()
	case isAuthRejection(err):
		c.markCloudAuthRejected()
	default:
		// Inconclusive — the API was unreachable or unhappy, which says nothing
		// about the credential. Keep the current verdict and stay quiet: telling
		// someone to sign in again because a request timed out is worse than
		// waiting for the next tick.
		log.Printf("bambu %s: cloud credential check inconclusive, keeping current auth state: %v", c.cfg.ID, err)
	}
}

// markCloudAuthRejected records that Bambu's cloud has refused our account
// token.
//
// Whether that is *blindness* or merely a *degradation* depends entirely on
// which transport is live, and getting this wrong is worse than not measuring
// at all. On cloud the dashboard has just gone from watching a printer to
// watching a login screen — that is an outage and must be shouted about. On LAN
// the printer is still streaming every reading it has; what was lost is remote
// access and the cloud-reported camera URL, which is a standing notice, not an
// emergency. Flagging a LAN-live printer as blind would have the dashboard
// screaming "I cannot see this printer" about a printer it is looking at
// directly.
func (c *Client) markCloudAuthRejected() {
	c.mu.RLock()
	ridingLAN := c.activeTransport == transportLAN
	c.mu.RUnlock()

	blind := !ridingLAN

	c.mu.Lock()
	changed := c.authInvalid != blind || c.cloudDegraded != ridingLAN
	c.authInvalid = blind
	c.cloudDegraded = ridingLAN
	c.mu.Unlock()

	if !changed {
		return // already surfaced; don't re-log or re-broadcast every tick
	}

	if ridingLAN {
		log.Printf("bambu %s: Bambu cloud credentials REJECTED, but this printer is live over LAN — remote access is unavailable until the account is signed in again", c.cfg.ID)
		c.setCloudDegraded()
		return
	}

	log.Printf("bambu %s: Bambu cloud credentials REJECTED by the cloud API — live updates cannot resume until the account is signed in again", c.cfg.ID)
	c.markTransportLost(authRejectedReason)
}

// setCloudDegraded publishes the "running locally, cloud sign-in is dead" state
// without touching Stale: the readings on the card are live, so claiming
// otherwise would be a lie of the opposite kind.
func (c *Client) setCloudDegraded() {
	s := c.Status()
	s.CloudDegraded = true
	s.AuthInvalid = false
	c.setStatus(s)
}

// clearCloudAuthProblem withdraws both cloud-credential verdicts once the
// credential works again, so a card that has been fixed stops advertising the
// outage it just came back from.
func (c *Client) clearCloudAuthProblem() {
	c.mu.Lock()
	was := c.authInvalid || c.cloudDegraded
	c.authInvalid = false
	c.cloudDegraded = false
	c.mu.Unlock()

	if !was {
		return
	}

	log.Printf("bambu %s: Bambu cloud credentials accepted again", c.cfg.ID)
	s := c.Status()
	if s.AuthInvalid || s.CloudDegraded {
		s.AuthInvalid = false
		s.CloudDegraded = false
		c.setStatus(s)
	}
}

// noteTransportError records why a transport is unusable — but only lets it
// affect the visible status when that transport is the one actually backing the
// session. A failed *candidate* (cloud refusing us while LAN streams fine) is a
// fact about the candidate, not an outage, and must never blank a live card.
func (c *Client) noteTransportError(kind transportKind, reason string) {
	c.mu.RLock()
	active := c.activeTransport
	c.mu.RUnlock()

	if active != "" && kind != active {
		log.Printf("bambu %s: %s path unusable (status unaffected, running on %s): %s", c.cfg.ID, kind, active, reason)
		return
	}
	c.markTransportLost(reason)
}

// onConnectionLost is called when the MQTT connection is lost.
// onConnectionLost fires when the live session drops. It records the cause and
// then hands control back to Connect by signalling lost, so the next pass can
// re-rank the candidates — which is how a transport that dies mid-session
// actually fails over to the other one instead of reconnecting to the corpse.
func (c *Client) onConnectionLost(client mqtt.Client, err error, kind transportKind, lost chan struct{}) {
	log.Printf("bambu %s: %s MQTT connection lost: %v", c.cfg.ID, kind, err)

	if isAuthRejection(err) {
		// The broker can express a dead credential by dropping the session
		// rather than refusing the CONNECT, so classify here too — otherwise
		// the auth cause is overwritten by keep-alive jargon.
		c.handleAuthRejection(kind)
	} else {
		c.noteTransportError(kind, fmt.Sprintf("MQTT disconnected: %v", err))
	}

	select {
	case lost <- struct{}{}:
	default:
	}
}

// handleReport processes incoming MQTT messages on the report topic.
func (c *Client) handleReport(_ mqtt.Client, msg mqtt.Message) {
	// Signal the silence-warning goroutine that a report arrived, so it
	// stops waiting and doesn't emit a false LAN Mode warning.
	c.mu.RLock()
	firstCh := c.firstReportCh
	c.mu.RUnlock()
	if firstCh != nil {
		select {
		case <-firstCh:
			// Already closed (first report already arrived).
		default:
			close(firstCh)
		}
	}

	r, err := parseReport(msg.Payload())
	if err != nil {
		log.Printf("bambu %s: failed to parse report: %v", c.cfg.ID, err)
		return
	}

	// Capture camera URL from camera reports (even without print data)
	if r.Camera != nil {
		c.mu.Lock()
		if r.Camera.IPCamURL != "" {
			c.camIPCamURL = r.Camera.IPCamURL
			log.Printf("bambu %s: MQTT camera report: ipcam_url=%s", c.cfg.ID, r.Camera.IPCamURL)
		}
		if r.Camera.TimelapseURL != "" {
			log.Printf("bambu %s: MQTT camera report: timelapse_url=%s", c.cfg.ID, r.Camera.TimelapseURL)
		}
		c.mu.Unlock()
	}

	// Command replies: hand the firmware's answer to any publishCommand
	// waiting on it. This must happen before the r.Print == nil early return
	// below, because system-namespace replies (e.g. ledctrl) carry no print
	// section at all and would otherwise be dropped on the floor — which is
	// exactly how a printer visibly rejecting a command ended up looking like
	// a successful one to the UI.
	if r.System.isCommandAck() {
		c.deliverAck("system", r.System.Command, r.System.Result, r.System.Reason, r.System.ErrCode)
	}

	if r.Print == nil {
		return // not a print status report
	}

	p := r.Print

	// A print-namespace reply is an ACK, not telemetry: it echoes the command
	// back with result/reason and carries none of the status fields. Returning
	// here also stops its absent fields from being parsed as fresh values —
	// notably home_flag, which would otherwise read 0 and falsely mark a homed
	// printer as unhomed on every gcode_line reply.
	if p.isCommandAck() {
		c.deliverAck("print", p.Command, p.Result, p.Reason, p.ErrCode)
		return
	}

	// Real status: record it for the staleness refresh in keepStatusFresh.
	// Bare "{}" heartbeats never reach here (no print section), so they don't
	// count as fresh status.
	reportAt := time.Now()
	c.mu.Lock()
	c.lastStatusReport = reportAt
	// Data is flowing, so whatever the last verdict said, the credential is
	// demonstrably working right now.
	// Live reports prove the transport we are riding works, which is enough to
	// withdraw "we cannot see this printer" (authInvalid). They say NOTHING
	// about the cloud credential: a printer streaming happily over LAN while the
	// account token is dead is precisely the state cloudDegraded describes, so
	// clearing it here would make the notice blink off on every report and the
	// expired sign-in would go unreported again. Only the watchdog, which
	// actually asks Bambu, may clear it.
	authWasBlind := c.authInvalid
	c.authInvalid = false
	c.mu.Unlock()

	if authWasBlind {
		log.Printf("bambu %s: live reports resumed, credential blindness cleared", c.cfg.ID)
	}

	s := c.Status()
	s.Online = true
	// Live data has arrived, so the card is current again: drop any "out of
	// sync" flag left behind by a transport loss (see markTransportLost).
	s.Stale = false
	s.StaleReason = ""
	s.AuthInvalid = false
	s.LastUpdate = reportAt.UnixMilli()
	hadHMSErrors := len(s.HMSErrors) > 0
	// HMSExplicitClear describes *this* report, so it starts false on every
	// real status and is only raised by the `"hms": []` branch below. setStatus
	// already keeps the cached copy clear, so this is belt-and-braces rather
	// than the guarantee — but handleReport is where the flag is decided, and
	// it should read as if it owns the decision.
	s.HMSExplicitClear = false

	// Light state — parse from print.lights_report (the actual wire format
	// for Bambu light state reports). The old system.ledctrl path only
	// carried command ACKs, not the live state.
	for _, lr := range p.LightsReport {
		if lr.Node == "chamber_light" {
			on := lr.Mode == "on"
			s.LightOn = &on
			break
		}
	}

	// Map states. Only update when gcode_state is explicitly provided;
	// heartbeat-style reports may omit it, and we must not clobber the
	// last-known state (e.g. "printing") with "idle" in that case.
	//
	// complete->idle latch: Bambu firmware reports SUCCESS (-> "complete")
	// briefly right after a print finishes, then settles to IDLE (-> "idle")
	// on the very next MQTT push. Applying that "idle" immediately would
	// clobber "complete" within 1-2 reports, causing a connected dashboard
	// client to see COMPLETE flash and vanish. Require
	// completeIdleStreakThreshold consecutive idle reports while latched to
	// "complete" before allowing the overwrite. Any other newly-reported
	// state (e.g. "printing" from a new print starting) still overrides
	// "complete" immediately — only the complete->idle edge is latched.
	var newState string
	if p.GcodeState != "" {
		newState = mapState(p.GcodeState)
		if s.State == "complete" && newState == "idle" {
			c.completeIdleStreak++
			if c.completeIdleStreak >= completeIdleStreakThreshold {
				s.State = newState
				c.completeIdleStreak = 0
			}
		} else {
			s.State = newState
			c.completeIdleStreak = 0
		}
	}

	// ElapsedTime: measured here rather than read off the wire — Bambu reports
	// mc_remaining_time but neither a total nor an elapsed time, so the UI's
	// "remaining / total" display has to derive the total from an elapsed
	// time the dashboard keeps track of itself. Keyed off the raw per-report
	// newState like CurrentFile above; an absent gcode_state (heartbeat
	// report) leaves the clock untouched rather than resetting it.
	if newState != "" {
		s.ElapsedTime = int(c.trackElapsed(newState).Seconds())
	}

	// CurrentFile: set from gcode_file (preferred) or subtask_name (P1S
	// fallback).  Clear when the printer is explicitly idle — the print has
	// finished.  Only when gcode_state is explicitly provided to avoid
	// clobbering on heartbeat-style reports that omit gcode_state.
	//
	// Deliberately keyed off the raw per-report `newState` (computed above),
	// not the latched `s.State`: CurrentFile clearing should reflect what the
	// firmware just reported, not the delayed/derived UI-display value from
	// the complete->idle latch. This means CurrentFile clears one report
	// earlier than the COMPLETE badge does (at the first IDLE after SUCCESS,
	// while State is still latched at "complete" for one more report) — the
	// filename disappears promptly while the COMPLETE badge lingers briefly
	// by design. This is intentional: it decouples CurrentFile's semantics
	// from the latch threshold so future latch tuning can't silently shift
	// CurrentFile timing too. See TestHandleReport_IdleClearsCurrentFile and
	// TestHandleReport_SuccessIdleIdleSequence for the exact locked-in timing.
	if p.GcodeState != "" && newState == "idle" {
		s.CurrentFile = ""
	} else if p.GcodeFile != nil && *p.GcodeFile != "" {
		s.CurrentFile = *p.GcodeFile
	} else if p.SubtaskName != nil && *p.SubtaskName != "" {
		// P1S uses subtask_name for the current print filename instead of
		// gcode_file during printing. Fall back to it when gcode_file is
		// absent or empty.
		s.CurrentFile = *p.SubtaskName
	}

	// Temperatures — only update when the field is present in the report.
	// Many status reports omit temperature fields, and Go defaults *float64 to nil.
	if p.BedTemper != nil {
		s.BedTemp = p.BedTemper
	}
	if p.NozzleTemper != nil {
		s.NozzleTemp = p.NozzleTemper
	}
	if p.BedTarget != nil {
		s.BedTargetTemp = p.BedTarget
	}
	if p.NozzleTarget != nil {
		s.NozzleTargetTemp = p.NozzleTarget
	}
	if p.ChamberTemper != nil {
		// Direct-wire chamber_temper — validate against the same bounds as
		// info.temp fallback (-50..100): ambient temperatures can dip
		// below zero, unlike the heater target which is always non-negative.
		// Only update status on valid values; out-of-range values are
		// ignored to avoid clobbering a previously-good reading.
		if v := validateTemp(c.cfg.ID, *p.ChamberTemper, -50, 100); v != nil {
			s.ChamberTemp = v
		}
	} else if p.Info != nil && p.Info.Temp != nil {
		// H2S sends info.temp as a packed 32-bit integer:
		//   Low 16 bits  (val & 0xFFFF)      = current temperature in °C
		//   High 16 bits ((val >> 16) & 0xFFFF) = target temperature in °C
		//
		// If the wire sends a non-integer (e.g. firmware changes the
		// encoding in the future), int64() truncates silently — warn so
		// that drift surfaces during testing rather than silently
		// discarding fractional parts in production.
		if *p.Info.Temp != float64(int64(*p.Info.Temp)) {
			log.Printf("bambu %s: info.temp has fractional part %.4f, truncating to %d",
				c.cfg.ID, *p.Info.Temp, int64(*p.Info.Temp))
		}
		raw := int64(*p.Info.Temp)
		current := float64(raw & 0xFFFF)
		target := float64((raw >> 16) & 0xFFFF)
		if v := validateTemp(c.cfg.ID, current, -50, 100); v != nil {
			s.ChamberTemp = v
		}
		if v := validateTemp(c.cfg.ID, target, 0, 100); v != nil {
			s.ChamberTargetTemp = v
		}
	}
	// Don't overwrite ChamberTargetTemp if it was already decoded from info.temp.
	if p.ChamberTargetTemper != nil && s.ChamberTargetTemp == nil {
		// Direct-wire chamber_target_temper — heater target is always
		// non-negative (0..100) since the chamber can only heat above
		// ambient, never cool below it.
		if v := validateTemp(c.cfg.ID, *p.ChamberTargetTemper, 0, 100); v != nil {
			s.ChamberTargetTemp = v
		}
	}

	// AMS (Automatic Material System) data — parse when present in the report.
	// P1S AMS 1 does not report humidity/temp fields; H2S AMS 2 Pro and X1 series do.
	// P1S sends delta updates (only changed fields); H2S sends full updates.
	if p.Ams != nil {
		// Merge new AMS data with cached units. P1S sends delta updates
		// (only changed fields); the ams key may be present with an empty
		// ams array (only tray_now changed) or with unit objects lacking
		// the tray array — in those cases we must retain the previously-
		// cached filament slot data, not wipe it. H2S sends full updates,
		// so the merge is a no-op (new data replaces cache).
		s.AMSUnits = mergeAMSData(parseAMSData(p.Ams), s.AMSUnits)
		// Only update ActiveTrayID when tray_now is actually present in
		// the report. P1S delta updates may omit tray_now (only reporting
		// other AMS metadata) — resetting to -1 here would lose the
		// active tray on every such delta.
		if p.Ams.TrayNow != "" {
			if trayNow, err := strconv.Atoi(p.Ams.TrayNow); err == nil {
				s.ActiveTrayID = trayNow
			} else {
				s.ActiveTrayID = -1
			}
		}
	}

	// HMS (Health Management System) codes — only update when the "hms" key
	// is present in this report (p.HMS != nil covers both a populated array
	// and an explicit empty array []); a heartbeat-style report that omits
	// "hms" entirely must not wipe previously-reported HMS state on its own.
	// An empty [] DOES count as present, so it clears both slices — that's
	// the explicit recovery signal.
	if p.HMS != nil {
		s.HMSErrors, s.HMSWarnings = splitHMS(p.HMS, c.model)
		// The printer itself said "nothing to report". This is the only path
		// that sets the flag: the decay below empties the same slices, but it
		// is the dashboard guessing from silence, and the server must not
		// mistake the guess for a clear (see server.reconcileHMSDismissals).
		s.HMSExplicitClear = len(p.HMS) == 0
		c.hmsHealthyStreak = 0
	} else if p.GcodeState != "" && isHealthyGcodeState(p.GcodeState) {
		// Staleness decay: some firmware simply stops sending "hms" once a
		// condition resolves, instead of sending an explicit "hms: []". If
		// we only ever cleared on an explicit empty array, a printer that
		// never sends that empty array again would stay latched in
		// State="error" forever regardless of how healthy gcode_state looks.
		//
		// Require hmsHealthyStreakThreshold CONSECUTIVE reports with a
		// present, healthy gcode_state and no "hms" key before decaying —
		// not just one. A single such report is deliberately NOT enough
		// (see TestHandleReport_HMS_AbsentFieldDoesNotWipeExisting): one
		// heartbeat missing "hms" is common and unremarkable, so treating it
		// as an instant clear would be too eager and could paper over a
		// real, still-active fault the printer just didn't re-report yet.
		// Multiple consecutive ones alongside a healthy state machine is a
		// much stronger signal the condition actually resolved.
		c.hmsHealthyStreak++
		if c.hmsHealthyStreak >= hmsHealthyStreakThreshold {
			s.HMSErrors = nil
			s.HMSWarnings = nil
		}
	} else {
		// gcode_state absent, or present but not healthy (e.g. FAILED) —
		// doesn't count toward the decay streak either way.
		c.hmsHealthyStreak = 0
	}

	if p.McPercent != nil {
		s.Progress = float64(*p.McPercent) / 100.0
	}
	if p.McRemainingTime != nil {
		s.RemainingTime = *p.McRemainingTime * 60
	}
	if p.LayerNum != nil {
		s.CurrentLayer = *p.LayerNum
	}
	if p.TotalLayerNum != nil {
		s.TotalLayers = *p.TotalLayerNum
	}

	// HomeFlag: Bambu reports this as a bitmask, per the OpenBambuAPI/pybambu
	// convention — bit 0 (value 1, "AXIS_HOMED") indicates the X/Y/Z axes are
	// homed; other bits encode unrelated state (e.g. auto-leveling, filament
	// presence) that we don't need here. Treat bit 0 as the sole "homed"
	// signal: set when it's on, clear when it's off. home_flag is always
	// present (not a pointer) on Bambu reports carrying a "print" section, so
	// this updates on every report rather than being gated on presence like
	// the pointer fields above.
	homed := p.HomeFlag&0x1 != 0
	s.Homed = &homed

	// print_error is a latched register, not a live fault. Bambu firmware
	// keeps re-advertising the last non-zero value in every full status push
	// — long after the job that produced it, and while a new job prints
	// normally. Confirmed against a live P1S sitting idle right after a
	// successful print: "print_error":83935249 arrived alongside
	// "gcode_state":"FINISH" and "hms":[], i.e. the printer asserting a
	// fault and its own health at the same time.
	//
	// Treating the field as authoritative over gcode_state is what made the
	// card un-stickable: it forced State="error" through a healthy RUNNING
	// print, and because the P1S only sends wifi_signal/bed_temper deltas
	// between full pushes, no subsequent report carried either print_error or
	// gcode_state, so nothing below could ever release the latch — not even
	// a restart, since the next pushall re-asserted the same stale value.
	//
	// So print_error outranks gcode_state only when gcode_state is present
	// AND unhealthy. When the printer's own state machine says
	// running/paused/finished/idle, that wins and print_error is surfaced as
	// a non-blocking Advisory instead. Genuine failures still trip via
	// gcode_state=FAILED, and health events still trip via HMS below.
	//
	// An absent gcode_state deliberately does NOT trip either: a print_error
	// delta arriving on its own is exactly the shape that would re-latch the
	// card with nothing left able to un-latch it, since the deltas that
	// follow carry neither field.
	printErrorActive := p.PrintError != nil && *p.PrintError != 0
	printErrorIsFault := printErrorActive && p.GcodeState != "" && !isHealthyGcodeState(p.GcodeState)

	// Advisory list — refreshed only when the report actually carries
	// print_error. P1S deltas omit the key entirely, and rebuilding the list
	// from scratch on those would make the row flicker on every heartbeat;
	// an explicit print_error:0 IS present, and is the printer's own signal
	// that the condition cleared.
	//
	// A print_error that is also the active fault is deliberately NOT listed
	// here as well. It already owns the error banner below, so emitting it a
	// second time produced two identical rows for one condition — the same
	// dedupe showErrorBanner() already does in the opposite direction for HMS.
	if p.PrintError != nil {
		if *p.PrintError != 0 && !printErrorIsFault {
			s.Advisories = []printers.Advisory{{
				Source:  "print_error",
				Code:    printErrorCodeString(*p.PrintError),
				Message: lookupDeviceError(uint32(*p.PrintError), c.model),
			}}
		} else {
			s.Advisories = nil
		}
	}

	// Check for error state. HMS errors (severity fatal/serious) trip this
	// independently of print_error/gcode_state — this is the channel a
	// cover-off event on a P1S (no door sensor) actually surfaces through,
	// since print_error can stay 0 the whole time.
	if p.GcodeState == "FAILED" || printErrorIsFault || len(s.HMSErrors) > 0 {
		s.State = "error"
		// A failed job and a standing health fault both land in "error", but
		// only the failed job is urgent, and the honest way to tell them apart
		// is the transition rather than the code.
		//
		// We were printing (or paused) and now we are not: a job just died in
		// front of us. Filament is in the nozzle and something is waiting on a
		// human.
		//
		// We arrived already in error — first report after a connect or a
		// restart — is a condition the printer was in before we looked. A P1S
		// reports its degraded SD card this way forever, and prints perfectly
		// well when told to, so letting it claim the top of the list buries
		// every live job on the fleet indefinitely.
		//
		// Deliberately not a lookup table of which error codes are "maintenance"
		// codes: that is the firmware-table trap again, and the transition is
		// both cheaper and truer to what the operator actually cares about.
		wasActive := c.Status().State == "printing" || c.Status().State == "paused"
		s.PrintFailed = wasActive && (p.GcodeState == "FAILED" || printErrorIsFault || len(s.HMSErrors) > 0)
		switch {
		case printErrorIsFault:
			// print_error is the reason the printer is in this state, so it
			// owns the message.
			s.ErrorMsg = describePrintError(*p.PrintError, c.model)
		case len(s.HMSErrors) > 0:
			// Only HMS tripped it — summarize the HMS entries, preferring
			// each entry's human-readable message (falling back to the raw
			// code when no message was found in the vendored table). A
			// non-zero print_error alongside a healthy gcode_state is an
			// advisory, not the fault, so it no longer gets to claim the
			// banner away from the actual cause.
			summaries := make([]string, len(s.HMSErrors))
			for i, e := range s.HMSErrors {
				summaries[i] = hmsEntrySummary(e)
			}
			s.ErrorMsg = strings.Join(summaries, "; ")
		}
		// FAILED with neither print_error nor HMS: ErrorMsg is left as-is
		// rather than cleared, so a FAILED delta that omits the detail
		// fields doesn't blank out the explanation an earlier report gave.
	} else if s.State != "error" {
		s.ErrorMsg = ""
		s.PrintFailed = false
	} else if hadHMSErrors && p.GcodeState == "" {
		// Secondary un-latch case: HMS errors existed before this report and
		// are gone now (explicit "hms: []" above, or decayed via the
		// staleness streak), print_error/gcode_state=FAILED aren't tripping
		// it either — but this same report also omitted gcode_state, so the
		// normal "if p.GcodeState != {}" reassignment a few lines up never
		// ran and s.State is still latched to the stale "error" value. HMS
		// was the only thing keeping it there, and HMS no longer agrees, so
		// fall back to "idle" (mapState's own convention for an absent
		// gcode_state) rather than leaving it stuck on "error" indefinitely.
		s.State = "idle"
		s.ErrorMsg = ""
		s.PrintFailed = false
	}

	c.setStatus(s)
}

// now returns the current time from the elapsed-tracking clock, defaulting to
// the wall clock when no test seam has been installed.
func (c *Client) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

// trackElapsed advances the print-job clock for a report whose mapped state is
// newState (which must be non-empty — callers skip the call entirely for
// heartbeat reports that omit gcode_state) and returns how long the job has
// been actively printing so far, excluding time spent paused.
//
// The clock starts the first time a job is seen printing, freezes while the job
// is paused, and resets entirely once the report leaves both printing and
// paused, so a completed or failed job reports 0 elapsed rather than a stale
// figure. Because the start time is only ever observed from a live report, a
// dashboard that restarts mid-print has no start time and returns 0 until the
// next job begins — callers treat 0 as "unknown", not "just started".
func (c *Client) trackElapsed(newState string) time.Duration {
	now := c.now()

	switch newState {
	case "printing":
		if c.printStart.IsZero() {
			c.printStart = now
		}
		// Resuming from a pause: bank the finished pause interval so it stops
		// counting against printing time.
		if !c.pausedAt.IsZero() {
			c.pausedFor += now.Sub(c.pausedAt)
			c.pausedAt = time.Time{}
		}
	case "paused":
		// Only start a pause interval for a job already being tracked; a
		// dashboard that joined mid-print while paused has no start time to
		// measure from.
		if !c.printStart.IsZero() && c.pausedAt.IsZero() {
			c.pausedAt = now
		}
	default:
		c.printStart = time.Time{}
		c.pausedAt = time.Time{}
		c.pausedFor = 0
		return 0
	}

	if c.printStart.IsZero() {
		return 0
	}
	if elapsed := now.Sub(c.printStart) - c.pausedFor; elapsed > 0 {
		return elapsed
	}
	return 0
}

// --- Commands ---

// commandAckTimeout is how long publishCommand waits for the firmware's reply
// on the report topic before giving up and treating the command as merely sent.
// Observed round-trip on real P1S/H2S hardware is well under a second; 5s leaves
// generous headroom for a congested cloud MQTT link without making the UI hang.
const commandAckTimeout = 5 * time.Second

// ackNamespaces are the report namespaces whose command replies are matched,
// in priority order. Kept explicit (rather than "first key found") so an
// unexpected top-level key can never be mistaken for a command namespace.
var ackNamespaces = []string{"print", "system", "info", "camera", "pushing", "upgrade"}

// ackKey derives the "<namespace>:<command>" correlation key for an outgoing
// payload, e.g. `{"print":{"command":"gcode_line",...}}` -> "print:gcode_line".
// Returns "" when no namespace matches, in which case publishCommand sends
// without waiting for a reply (same as before ACK correlation existed).
func ackKey(payload []byte) string {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		return ""
	}
	for _, ns := range ackNamespaces {
		raw, ok := m[ns]
		if !ok {
			continue
		}
		var body struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || body.Command == "" {
			continue
		}
		return ns + ":" + body.Command
	}
	return ""
}

// registerAckWaiter subscribes ch to replies matching key. Callers must pair
// this with unregisterAckWaiter (deferred) so a command that never gets a
// reply can't leak a waiter.
func (c *Client) registerAckWaiter(key string, ch chan commandACK) {
	c.ackMu.Lock()
	if c.ackWaiters == nil {
		c.ackWaiters = make(map[string][]chan commandACK)
	}
	c.ackWaiters[key] = append(c.ackWaiters[key], ch)
	c.ackMu.Unlock()
}

func (c *Client) unregisterAckWaiter(key string, ch chan commandACK) {
	c.ackMu.Lock()
	defer c.ackMu.Unlock()
	waiters := c.ackWaiters[key]
	for i, w := range waiters {
		if w == ch {
			c.ackWaiters[key] = append(waiters[:i], waiters[i+1:]...)
			return
		}
	}
}

// deliverAck hands a firmware reply to any command waiting on the matching
// key. Called from handleReport, which runs on the MQTT callback goroutine, so
// it must never block: sends are non-blocking into buffered channels and any
// waiter that isn't ready is simply left to time out.
func (c *Client) deliverAck(ns, command, result, reason string, errCode *int) {
	key := ns + ":" + command
	c.ackMu.Lock()
	waiters := c.ackWaiters[key]
	if len(waiters) == 0 {
		c.ackMu.Unlock()
		return
	}
	c.ackWaiters[key] = nil
	c.ackMu.Unlock()

	ack := commandACK{Command: command, Result: result, Reason: reason, ErrCode: errCode}
	for _, w := range waiters {
		select {
		case w <- ack:
		default:
		}
	}
}

// publishCommand publishes a command JSON payload to the printer's request
// topic and waits for the firmware's reply. cmdName is a short, human-readable
// identifier for the command being sent (e.g. "pause", "set_bed_temp") used
// only for audit logging and error text — it must never contain the payload or
// any secrets, just a name.
//
// Bambu has no HTTP status to check, so the only evidence that a command took
// effect is the reply on the report topic. Publishing to MQTT is fire-and-forget
// at QoS 0: a successful publish only proves the broker accepted the packet,
// which is why a command the printer rejects used to look like a success to the
// caller (and therefore to the UI). A reply with result != "success" is now
// returned as an error. A missing reply is logged and treated as success, since
// not every firmware/command combination replies and claiming failure would be
// a false alarm.
func (c *Client) publishCommand(ctx context.Context, cmdName string, payload []byte) error {
	wire := payload

	// Post-2024 firmware verifies print-namespace commands cryptographically.
	// Once a printer has told us it wants signed frames we sign up front;
	// otherwise we send unsigned and let the rejection teach us, so printers
	// with older firmware are unaffected.
	s := c.ensureSigner()
	if s != nil && c.signRequired.Load() && isPrintPayload(payload) {
		signed, err := s.sign(payload)
		if err != nil {
			log.Printf("bambu %s: signing %s failed, sending unsigned: %v", c.cfg.ID, cmdName, err)
		} else {
			wire = signed
		}
	}

	err := c.publishRaw(ctx, cmdName, wire)

	if err != nil && s != nil && !c.signRequired.Load() && isPrintPayload(payload) &&
		rejectedCode(err) == errCodeUnsigned {
		log.Printf("bambu %s: printer requires signed commands; retrying %s signed", c.cfg.ID, cmdName)
		c.signRequired.Store(true)
		signed, serr := s.sign(payload)
		if serr != nil {
			log.Printf("bambu %s: signing %s failed: %v", c.cfg.ID, cmdName, serr)
			return err
		}
		return c.publishRaw(ctx, cmdName, signed)
	}

	return err
}

// isPrintPayload reports whether a command payload uses the "print" namespace,
// the only namespace the firmware verifies. "system" and "pushing" commands are
// sent unsigned.
func isPrintPayload(payload []byte) bool {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(payload, &top); err != nil {
		return false
	}
	_, ok := top["print"]
	return ok
}

// rejectedCode extracts the firmware err_code from a rejection error, or 0.
func rejectedCode(err error) int {
	var re *commandRejectedError
	if errors.As(err, &re) {
		return re.Code
	}
	return 0
}

// ensureSigner lazily builds the command signer. Deferred rather than done in
// New because the cloud client may not have resolved its user id until after
// login completes. Returns nil if signing is not available.
func (c *Client) ensureSigner() *commandSigner {
	if c.signer != nil {
		return c.signer
	}
	// Tests and some construction paths have no cloud client at all.
	if c.cloud == nil {
		return nil
	}
	uid := c.cloud.UserID()
	if uid == "" {
		return nil
	}
	s, err := newCommandSigner(uid, "")
	if err != nil {
		log.Printf("bambu %s: command signing unavailable: %v", c.cfg.ID, err)
		return nil
	}
	c.signer = s
	return s
}

// installAppCert puts our signing certificate into the printer's trust store.
// The store lives in printer RAM and a reboot clears it, so this runs on every
// connect rather than once at setup. Failures are logged and not fatal:
// printers whose firmware predates the verification gate never need it.
func (c *Client) installAppCert(client mqtt.Client) {
	s := c.ensureSigner()
	if s == nil {
		return
	}
	payload := s.certInstallPayload()
	if payload == nil {
		return
	}
	topic := fmt.Sprintf("device/%s/request", c.cfg.Serial)
	token := client.Publish(topic, 0, false, payload)
	if !token.WaitTimeout(10 * time.Second) {
		log.Printf("bambu %s: app_cert_install publish timed out", c.cfg.ID)
		return
	}
	if err := token.Error(); err != nil {
		log.Printf("bambu %s: app_cert_install publish failed: %v", c.cfg.ID, err)
		return
	}
	// Deliberately "sent", not "installed". The ack for app_cert_install lives
	// in the `security` namespace, which is not in ackNamespaces and has no
	// parser section, so nothing here can observe whether the printer accepted
	// it. Confirmed on the live fleet: the H2S answers app_cert_list and shows
	// the cert, the P1S does not answer that command at all. A printer that
	// silently ignored the install would still reach this line.
	log.Printf("bambu %s: sent app_cert_install for command signing (cert_id=%s)", c.cfg.ID, s.certID)
}

// publishRaw publishes an already-final payload and waits for the firmware ack.
func (c *Client) publishRaw(ctx context.Context, cmdName string, payload []byte) error {
	if c.mqttClient == nil || !c.mqttClient.IsConnected() {
		return fmt.Errorf("bambu %s: not connected to cloud MQTT", c.cfg.ID)
	}

	log.Printf("bambu %s: sending command %s", c.cfg.ID, cmdName)

	key := ackKey(payload)
	var ackCh chan commandACK
	if key != "" {
		ackCh = make(chan commandACK, 1)
		c.registerAckWaiter(key, ackCh)
		defer c.unregisterAckWaiter(key, ackCh)
	}

	topic := fmt.Sprintf("device/%s/request", c.cfg.Serial)
	token := c.mqttClient.Publish(topic, 0, false, payload)
	if !token.WaitTimeout(10 * time.Second) {
		return fmt.Errorf("bambu %s: command publish timeout", c.cfg.ID)
	}
	if err := token.Error(); err != nil {
		return err
	}

	if ackCh == nil {
		return nil
	}
	timeout := c.ackTimeout
	if timeout <= 0 {
		timeout = commandAckTimeout
	}
	select {
	case ack := <-ackCh:
		if !strings.EqualFold(ack.Result, "success") {
			log.Printf("bambu %s: command %s rejected: %s", c.cfg.ID, cmdName, ack.Reason)
			return fmt.Errorf("bambu %s: %w", c.cfg.ID, ack.failed(cmdName))
		}
		return nil
	case <-time.After(timeout):
		log.Printf("bambu %s: no firmware ack for %s within %v, assuming sent", c.cfg.ID, cmdName, timeout)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Pause pauses the current print job.
func (c *Client) Pause(ctx context.Context) error {
	return c.publishCommand(ctx, "pause", pauseCommand())
}

// Resume resumes a paused print job.
func (c *Client) Resume(ctx context.Context) error {
	return c.publishCommand(ctx, "resume", resumeCommand())
}

// Cancel stops and cancels the current print job.
func (c *Client) Cancel(ctx context.Context) error {
	return c.publishCommand(ctx, "stop", stopCommand())
}

// SkipObject attempts to skip the current object.
// Note: For Bambu, this uses the project_file command with skip_object param.
// The skip_objects command with obj_list may also work on newer firmware.
func (c *Client) SkipObject(ctx context.Context) error {
	return c.publishCommand(ctx, "skip_object", skipObjectCommand())
}

// SetBedTemp sets the bed heater target temperature via G-code M140.
func (c *Client) SetBedTemp(ctx context.Context, temp int) error {
	return c.publishCommand(ctx, "set_bed_temp", setBedTempCommand(temp))
}

// SetNozzleTemp sets the primary nozzle target temperature via G-code M104.
func (c *Client) SetNozzleTemp(ctx context.Context, temp int) error {
	return c.publishCommand(ctx, "set_nozzle_temp", setNozzleTempCommand(temp))
}

// SetChamberTemp sets the chamber heater target temperature via set_ctt.
func (c *Client) SetChamberTemp(ctx context.Context, temp int) error {
	return c.publishCommand(ctx, "set_ctt", setCTTCommand(temp))
}

// SetLight turns the chamber light on or off.
func (c *Client) SetLight(ctx context.Context, on bool) error {
	return c.publishCommand(ctx, "ledctrl", setLightCommand(on))
}

// HomeAll homes all axes via G-code G28.
func (c *Client) HomeAll(ctx context.Context) error {
	return c.publishCommand(ctx, "home_all", homeAllCommand())
}

// Jog moves the toolhead by the given relative deltas (mm) at the given
// feedrate (mm/min) via G-code.
func (c *Client) Jog(ctx context.Context, x, y, z float64, speedMMPerMin int) error {
	return c.publishCommand(ctx, "jog", jogCommand(x, y, z, speedMMPerMin))
}

// SetHomed is a no-op for Bambu printers — they expose homed_axes in the
// device report so we don't need to track homing state client-side.
func (c *Client) SetHomed(homed *bool) {
	// No-op: Bambu devices report homed_axes natively.
}

// parseAMSData converts the wire-format amsData struct into the public
// printers.AMSUnit format. Handles P1S delta updates (missing fields) and
// H2S full updates uniformly.
func parseAMSData(ams *amsData) []printers.AMSUnit {
	if ams == nil || len(ams.AMS) == 0 {
		return nil
	}

	units := make([]printers.AMSUnit, 0, len(ams.AMS))
	for _, au := range ams.AMS {
		// Parse AMS unit ID
		unitID, err := strconv.Atoi(au.ID)
		if err != nil {
			unitID = 0 // fallback
		}

		// Parse trays
		trays := make([]printers.FilamentSlot, 0, len(au.Tray))
		for _, t := range au.Tray {
			// Parse tray index
			trayIdx, err := strconv.Atoi(t.ID)
			if err != nil {
				trayIdx = 0
			}

			// Parse temperature bounds (wire sends as string)
			nozzleMin, _ := strconv.Atoi(t.NozzleTempMin)
			nozzleMax, _ := strconv.Atoi(t.NozzleTempMax)

			// Determine if loaded: state 2=loaded, 3=ready, 10=reading, 11=loaded+data.
			// P1S reports state 0 for all trays but still provides tray_type/color/remain
			// data when filament is present; treat non-empty tray_type as loaded so P1S
			// AMS slots render correctly. H2S/X1 empty trays always have tray_type=""
			// so this does not change their behavior.
			loaded := t.State == 2 || t.State == 3 || t.State == 10 || t.State == 11 || t.TrayType != ""

			trays = append(trays, printers.FilamentSlot{
				Index:        trayIdx,
				Type:         t.TrayType,
				Color:        t.TrayColor,
				InfoIdx:      t.TrayInfoIdx,
				NozzleTempMin: nozzleMin,
				NozzleTempMax: nozzleMax,
				RemainingMM:  t.Remain,
				Weight:       t.TrayWeight,
				TagUID:       t.TagUID,
				Loaded:       loaded,
			})
		}

		units = append(units, printers.AMSUnit{
			ID:          unitID,
			Humidity:    au.Humidity,    // empty on P1S AMS 1
			HumidityRaw: au.HumidityRaw, // empty on P1S AMS 1
			Temp:        au.Temp,        // empty on P1S AMS 1
			Trays:       trays,
		})
	}
	return units
}

// mergeAMSData merges newly-parsed AMS units with previously-cached units
// to handle P1S delta updates. The P1S sends delta updates where only
// changed fields are included — the "ams" key may be present with an
// empty ams array (only tray_now changed) or with unit objects that lack
// the "tray" array (only unit-level metadata like humidity changed). Without
// merging, these partial updates would wipe the cached filament slot data
// (type, color, remaining) that the frontend depends on.
//
// H2S sends full updates (complete ams + tray arrays every time), so the
// merge here is effectively a no-op — each new unit fully replaces its
// cached counterpart and all trays are present.
//
// Merge rules:
//   - If newAMS is nil/empty (ams array absent in delta): return cached as-is.
//   - For each unit in newAMS:
//     - If a cached unit with the same ID exists:
//       - Trays: new trays replace matching cached trays (by Index);
//         cached trays not in new data are retained; new trays not in
//         cache are added. If the new unit has NO trays (empty Tray
//         array — delta omitted it), the cached unit's trays are kept
//         entirely.
//       - Humidity/HumidityRaw/Temp: use non-empty new value, else
//         retain cached value (P1S omits these on delta updates).
//     - If no cached unit matches: append the new unit as-is.
//   - Cached units not present in newAMS are retained.
func mergeAMSData(newAMS, cached []printers.AMSUnit) []printers.AMSUnit {
	if len(newAMS) == 0 {
		// Delta without AMS unit data — retain cached units entirely.
		return cached
	}

	// Index cached units by ID for O(1) lookup.
	cachedByID := make(map[int]printers.AMSUnit, len(cached))
	for _, u := range cached {
		cachedByID[u.ID] = u
	}

	seenIDs := make(map[int]bool, len(newAMS))
	merged := make([]printers.AMSUnit, 0, len(newAMS)+len(cached))

	for _, nu := range newAMS {
		seenIDs[nu.ID] = true
		if cu, ok := cachedByID[nu.ID]; ok {
			// Cached unit exists — merge tray data and non-empty scalar fields.
			merged = append(merged, printers.AMSUnit{
				ID:          nu.ID,
				Humidity:    firstNonEmpty(nu.Humidity, cu.Humidity),
				HumidityRaw: firstNonEmpty(nu.HumidityRaw, cu.HumidityRaw),
				Temp:        firstNonEmpty(nu.Temp, cu.Temp),
				Trays:       mergeTrays(nu.Trays, cu.Trays),
			})
		} else {
			// No cached unit — use new unit as-is.
			merged = append(merged, nu)
		}
	}

	// Retain cached units not present in this update.
	for _, cu := range cached {
		if !seenIDs[cu.ID] {
			merged = append(merged, cu)
		}
	}

	return merged
}

// mergeTrays merges newly-parsed filament slots with cached slots. New
// slots (those in `new`) replace matching cached slots by Index; cached
// slots not in `new` are retained; new slots not in cache are appended.
// If `new` is empty (delta didn't include the tray array), cached trays
// are returned as-is so the previously-cached slot data isn't wiped.
func mergeTrays(new, cached []printers.FilamentSlot) []printers.FilamentSlot {
	if len(new) == 0 {
		// Delta didn't include tray data — retain cached trays.
		return cached
	}

	newByIDx := make(map[int]printers.FilamentSlot, len(new))
	for _, t := range new {
		newByIDx[t.Index] = t
	}

	seen := make(map[int]bool, len(cached))
	merged := make([]printers.FilamentSlot, 0, len(new)+len(cached))

	// Start with cached trays, updating those that appear in new data.
	for _, ct := range cached {
		seen[ct.Index] = true
		if nt, ok := newByIDx[ct.Index]; ok {
			merged = append(merged, nt)
		} else {
			merged = append(merged, ct)
		}
	}

	// Append new trays not in cache.
	for _, nt := range new {
		if !seen[nt.Index] {
			merged = append(merged, nt)
		}
	}

	return merged
}

// firstNonEmpty returns a if non-empty, otherwise b.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Ensure Client satisfies the Printer interface.
var _ printers.Printer = (*Client)(nil)

// UsesRTSPS returns true if the model's camera uses the RTSPS protocol
// on port 322 (requires LAN mode enabled on printer). This covers both
// the H2 series (which also has H2-specific semantics via IsH2S) and
// the X1 series, which serves RTSPS but does NOT share H2 semantics
// like multi-camera or HasChamber.
func UsesRTSPS(model string) bool {
	return IsH2S(model) || IsX1Series(model)
}

// IsX1Series returns true if the model name indicates an X1-series printer
// (X1, X1 Carbon, X1E) whose camera serves RTSPS on port 322 rather than
// the bambus:// binary protocol on port 6000 used by P1/A1 series.
func IsX1Series(model string) bool {
	switch strings.ToUpper(model) {
	case "BL-P001": // X1 Carbon
		return true
	}
	return false
}

// IsH2S returns true if the model name indicates an H2-series (or similar)
// printer with H2-specific semantics (HasChamber, multi-camera handling).
// It matches both marketing names (e.g. "H2S") and Bambu Cloud API internal
// model codes (e.g. "O1S").
func IsH2S(model string) bool {
	switch strings.ToUpper(model) {
	case "H2S", "H2D", "H2C", "H2D PRO", "P2S", "X2D", "O1S":
		return true
	}
	return false
}
