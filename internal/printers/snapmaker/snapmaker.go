// Package snapmaker provides a printer client for Snapmaker U1 printers
// running Paxx firmware. Communication uses REST API for commands and
// WebSocket (or REST polling) for real-time status updates.
package snapmaker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/chrisjohnson/printer-dashboard/internal/config"
	"github.com/chrisjohnson/printer-dashboard/internal/printers"
)

// Default intervals for the Connect lifecycle.
const (
	pollInterval    = 3 * time.Second  // REST status polling interval
	wsReconnectWait = 15 * time.Second // time between WebSocket reconnection attempts
	wsPingPeriod    = 30 * time.Second // WebSocket ping interval
	wsWriteWait     = 10 * time.Second // WebSocket write deadline
	wsReadWait      = 10 * time.Second // WebSocket read deadline
)

// completeIdleStreakThreshold is the number of consecutive non-"complete"
// reports required before handleStatusReport allows a newly-reported state
// to overwrite a latched State="complete" back down to a non-terminal state
// such as "idle". Mirrors the same latch in the Bambu client (see
// completeIdleStreakThreshold there for the full rationale): Moonraker's
// "Complete"/"Cancelled" status tends to be stickier than Bambu's SUCCESS,
// but the same architectural gap exists, so we apply the same guard for
// consistency. Any report that maps to "printing" (a new print starting)
// still overrides "complete" immediately — only settling back to a
// non-printing state is latched.
const completeIdleStreakThreshold = 2

// outageFailureThreshold is how many consecutive failed status polls it takes
// to declare a hard outage and mark the cached status Stale.
//
// One failed poll is not an outage: the U1 drops a request routinely (flaky
// Wi-Fi, Moonraker busy mid-move, a request that hits the 10s client timeout
// while the printer is otherwise fine). Reacting to a single miss makes the
// dashboard flicker between live and degraded for no reason, so the first
// couple of misses are absorbed silently and the card keeps showing whatever
// it last had. By the third consecutive failure the printer is properly
// unreachable and the user is told so — as "out of sync" over the last good
// reading, not as a wiped card.
const outageFailureThreshold = 3

// boolPtr returns a pointer to the given bool value.
func boolPtr(v bool) *bool { return &v }

// Printer implements the printers.Printer interface for Snapmaker U1 printers
// running Paxx firmware.
type Printer struct {
	cfg config.PrinterDef
	mu  sync.RWMutex

	status printers.PrinterStatus

	// lightOn tracks the last-commanded cavity LED state. Moonraker/Klipper
	// provides no way to query real LED state for this fixture (the
	// led object query always returns null), so we track the last state we
	// successfully commanded instead of polling hardware. nil means unknown
	// (no SetLight call has succeeded yet). Guarded by mu, same as status.
	lightOn *bool

	// completeIdleStreak counts consecutive non-"complete" reports seen
	// while State is latched to "complete". Used by handleStatusReport to
	// require completeIdleStreakThreshold consecutive such reports before
	// letting the new state overwrite a "complete" state, guarding against a
	// single stale/transient report flipping State away from "complete" too
	// eagerly. Guarded by mu, same as status.
	completeIdleStreak int

	// pollFailures counts consecutive failed status polls, reset by any
	// successful report. Used by markUnreachable to distinguish a dropped
	// request from a hard outage (see outageFailureThreshold). Guarded by mu,
	// same as status.
	pollFailures int

	// httpClient is used for all REST API calls to the printer.
	httpClient *http.Client

	// gcodeClient has a longer timeout for G-code commands that can
	// take >10s (e.g. G28 homing takes 30+ seconds on the U1).
	gcodeClient *http.Client

	// testBaseURL overrides baseURL() when set (for unit tests only).
	testBaseURL string

	// StatusCh sends the full printer status after each status update.
	// Configured by the server in initPrinters (same pattern as Bambu).
	// The send is non-blocking — slow consumers drop updates.
	StatusCh chan printers.PrinterStatus

	// wsConn is the current WebSocket connection, or nil if not connected.
	wsConn *websocket.Conn
	wsMu   sync.Mutex
}

// wsMsg carries a parsed status report or an error from the WebSocket
// goroutine to the main Connect() loop.
type wsMsg struct {
	status *apiPrinterResponse
	err    error
}

// New creates a new Snapmaker printer client from the given config.
func New(cfg config.PrinterDef) *Printer {
	return &Printer{
		cfg: cfg,
		status: printers.PrinterStatus{
			ID:   cfg.ID,
			Name: cfg.Name,
			Type: "snapmaker",
			// U1 has no chamber heater — unconditionally false.
			HasChamber: false,
			// Nothing has been read yet, so no toolhead is known to be active.
			// 0 would be a claim, not an absence: it is a valid toolhead index
			// and the UI would highlight T0 on a card that has no data.
			ActiveToolhead: -1,
		},
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		// gcodeClient has a longer timeout for G-code commands that can
		// take >10s (e.g. G28 homing takes 30+ seconds on the U1).
		gcodeClient: &http.Client{Timeout: 120 * time.Second},
	}
}

// ID returns the printer's unique identifier.
func (p *Printer) ID() string { return p.cfg.ID }

// Name returns the printer's human-readable name.
func (p *Printer) Name() string { return p.cfg.Name }

// Connect establishes a connection to the printer and begins monitoring
// its status. It blocks until the context is cancelled.
//
// Lifecycle:
//  1. Fetch initial status from GET /api/printer
//  2. Dial WebSocket ws://host:port/ws for real-time updates
//  3. On WS failure, fall back to REST polling at pollInterval
//  4. Periodically attempt to re-establish the WebSocket
func (p *Printer) Connect(ctx context.Context) error {
	// 1. Initial status snapshot.
	if status, err := p.fetchStatus(ctx); err != nil {
		p.setStatus(printers.PrinterStatus{
			ID:       p.cfg.ID,
			Name:     p.cfg.Name,
			Type:     "snapmaker",
			State:    "error",
			ErrorMsg: fmt.Sprintf("initial status: %v", err),
			// Same sentinel as New(): no toolhead is known to be active, and 0
			// would highlight T0 on a card that has read nothing.
			ActiveToolhead: -1,
		})
	} else {
		p.handleStatusReport(status)
	}

	// Channels for coordinating WS and polling.
	wsCh := make(chan wsMsg, 4)

	// Start the WebSocket connection in the background.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wsWG sync.WaitGroup
	wsWG.Add(1)
	go func() {
		defer wsWG.Done()
		p.wsConnect(ctx, wsCh)
	}()

	// REST polling timer — always active to fetch Moonraker query data
	// (gcode_move for homing state). WS-only path doesn't include this data.
	pollTicker := time.NewTicker(pollInterval)
	defer pollTicker.Stop()

	// WS reconnection timer — fires periodically to retry WebSocket.
	wsRetryTicker := time.NewTicker(wsReconnectWait)
	wsRetryTicker.Stop()
	defer wsRetryTicker.Stop()

	// Main event loop.
	for {
		select {
		case <-ctx.Done():
			// Wait for the WS goroutine to finish, then return.
			wsWG.Wait()
			return ctx.Err()

		case msg := <-wsCh:
			if msg.err != nil {
				// WS connection failed or disconnected.
				// Start REST polling + WS retry timers.
				pollTicker.Reset(pollInterval)
				wsRetryTicker.Reset(wsReconnectWait)
				continue
			}
			if msg.status != nil {
				// Successful WS status update.
				p.handleStatusReport(msg.status)
			}

		case <-pollTicker.C:
			// REST polling tick — fetch status via HTTP.
			status, err := p.fetchStatus(ctx)
			if err != nil {
				// Printer may be unreachable. Keep whatever we already know
				// about it and let markUnreachable decide whether this is a
				// blip or a real outage — never overwrite the cached status
				// with a blank one here.
				p.markUnreachable(fmt.Sprintf("status poll failed: %v", err))
				continue
			}
			p.handleStatusReport(status)

			// Also fetch progress data from Moonraker query.
			query, qErr := p.fetchQueryStatus(ctx)
			if qErr == nil {
				p.handleQueryReport(query)
			} else {
				log.Printf("query poll failed (non-fatal): %v", qErr)
			}

		case <-wsRetryTicker.C:
			// Attempt to re-establish the WebSocket.
			wsWG.Add(1)
			go func() {
				defer wsWG.Done()
				p.wsConnect(ctx, wsCh)
			}()
		}
	}
}

// wsConnect dials the printer's WebSocket and reads status messages until
// the connection fails or the context is cancelled. Each received status
// report is sent to wsCh. On exit, wsCh receives an error message to
// trigger the fallback mechanism.
func (p *Printer) wsConnect(ctx context.Context, wsCh chan<- wsMsg) {
	wsURL := p.wsURL()
	dialer := websocket.Dialer{
		HandshakeTimeout: 5 * time.Second,
	}

	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		// Signal failure so the main loop starts fallback.
		select {
		case wsCh <- wsMsg{err: fmt.Errorf("ws dial: %w", err)}:
		case <-ctx.Done():
		}
		return
	}

	// Store the connection so other methods can check it.
	p.wsMu.Lock()
	p.wsConn = conn
	p.wsMu.Unlock()

	defer func() {
		p.wsMu.Lock()
		p.wsConn = nil
		p.wsMu.Unlock()
		conn.Close()
	}()

	// Set read deadline for detecting stale connections.
	if err := conn.SetReadDeadline(time.Now().Add(wsReadWait)); err != nil {
		select {
		case wsCh <- wsMsg{err: fmt.Errorf("ws set read deadline: %w", err)}:
		case <-ctx.Done():
		}
		return
	}

	// Configure pong handler to extend read deadline.
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsReadWait))
	})

	// Start a goroutine to send pings periodically.
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(wsPingPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(wsWriteWait)); err != nil {
					return
				}
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	// Signal that the WS connection was established successfully.
	select {
	case wsCh <- wsMsg{}:
	case <-ctx.Done():
		return
	}

	// Read loop.
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			// Connection lost — signal fallback.
			select {
			case wsCh <- wsMsg{err: fmt.Errorf("ws read: %w", err)}:
			case <-ctx.Done():
			}
			return
		}

		status, err := parseAPIReport(message)
		if err != nil {
			// Malformed message — skip (keep connection alive).
			// WS may send JSON-RPC format; REST polling handles fallback.
			continue
		}

		// Reset read deadline after a successful read.
		if err := conn.SetReadDeadline(time.Now().Add(wsReadWait)); err != nil {
			select {
			case wsCh <- wsMsg{err: fmt.Errorf("ws read deadline: %w", err)}:
			case <-ctx.Done():
			}
			return
		}

		select {
		case wsCh <- wsMsg{status: status}:
		case <-ctx.Done():
			return
		}
	}
}

// wsURL returns the WebSocket URL for this printer.
func (p *Printer) wsURL() string {
	base := p.baseURL()
	// Convert http:// → ws://
	if len(base) > 4 && base[:4] == "http" {
		return "ws" + base[4:] + "/websocket"
	}
	return base + "/websocket"
}

// fetchStatus performs a GET /api/printer to retrieve the current printer
// status and returns the parsed report.
func (p *Printer) fetchStatus(ctx context.Context) (*apiPrinterResponse, error) {
	req, err := p.buildRequest(http.MethodGet, "/api/printer", nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req = req.WithContext(ctx)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}

	status, err := parseAPIReport(body)
	if err != nil {
		return nil, fmt.Errorf("parsing response: %w", err)
	}
	return status, nil
}

// queryObjects lists the Moonraker objects the driver polls on every REST tick.
//
// The first three carry print progress and position. The rest are the U1's
// filament surface: print_task_config holds the per-channel spool data (type,
// colour, existence — the arrays the app itself reads back), the two
// space-named filament_feed modules hold each channel's feeder state and error,
// filament_detect is the raw RFID read (a fallback: observed all-NONE on a
// printer with three loaded spools), and toolhead says which extruder is active.
// One combined query is what the live printer answers in a single 200, so the
// panel costs no extra request.
//
// The spaces in the filament_feed names must stay percent-encoded: they are part
// of the object name, not a separator.
const queryObjects = "print_stats&virtual_sdcard&gcode_move&print_task_config&toolhead" +
	"&filament_feed%20left&filament_feed%20right&filament_detect"

// fetchQueryStatus performs a GET /printer/objects/query to retrieve
// Moonraker-style print progress data (file, layers, progress, homed state)
// and the U1's per-toolhead filament channels.
// This is a secondary data source — failure is non-fatal.
func (p *Printer) fetchQueryStatus(ctx context.Context) (*moonrakerQueryResponse, error) {
	req, err := p.buildRequest(http.MethodGet, "/printer/objects/query?"+queryObjects, nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req = req.WithContext(ctx)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}

	report, err := parseQueryReport(body)
	if err != nil {
		return nil, fmt.Errorf("parsing response: %w", err)
	}
	return report, nil
}

// handleStatusReport merges an apiPrinterResponse report into the cached
// PrinterStatus, updating state and temperatures.
func (p *Printer) handleStatusReport(s *apiPrinterResponse) {
	current := p.Status()
	current.Online = true

	// A successful report is proof the printer is reachable again: end any
	// outage/blip streak and drop the stale flags so the card stops saying
	// "out of sync". LastUpdate is stamped here and only here — it is the
	// "last time the primary status source answered" timestamp that the
	// outage path uses to tell "lost sight of it" from "never had it".
	p.mu.Lock()
	p.pollFailures = 0
	p.mu.Unlock()
	current.Stale = false
	current.StaleReason = ""
	current.LastUpdate = time.Now().UnixMilli()

	// Light state — Moonraker/Klipper cannot report real LED state for this
	// fixture (the led object query always returns null), so populate from
	// the last state we successfully commanded via SetLight instead.
	p.mu.RLock()
	current.LightOn = p.lightOn
	p.mu.RUnlock()

	// State
	//
	// complete->non-complete latch: mirrors the Bambu client's
	// completeIdleStreak latch (see completeIdleStreakThreshold's doc comment
	// for the full rationale). Require completeIdleStreakThreshold
	// consecutive non-"complete" reports while latched to "complete" before
	// allowing the overwrite, so a single stale/transient report can't flip
	// State away from "complete" prematurely. A report that maps to
	// "printing" (a new print starting) still overrides "complete"
	// immediately — only settling back down (e.g. to "idle") is latched.
	if s.State != nil {
		newState := mapMoonrakerState(s.State.Text, s.State.Flags)
		if current.State == "complete" && newState != "complete" && newState != "printing" {
			p.completeIdleStreak++
			if p.completeIdleStreak >= completeIdleStreakThreshold {
				current.State = newState
				p.completeIdleStreak = 0
			}
		} else {
			current.State = newState
			p.completeIdleStreak = 0
		}
	}

	// A healthy state clears any error the initial-connect failure path left
	// behind: ErrorMsg only describes why State is "error" (see the field
	// doc), so leaving it set once reports are flowing again would pin a
	// stale "initial status: …" banner onto a printer that is now fine.
	if current.State != "error" {
		current.ErrorMsg = ""
	}

	// Temperatures — dynamically handle any number of toolheads
	if s.Temperature != nil {
		if bed := s.Temperature.BedEntry(); bed != nil {
			current.BedTemp = &bed.Actual
			current.BedTargetTemp = &bed.Target
		}
		var nozzleTemps []printers.NozzleTempEntry
		for _, tool := range s.Temperature.ToolEntries() {
			if tool.Entry == nil {
				continue
			}
			if tool.Index == 0 {
				current.NozzleTemp = &tool.Entry.Actual
				current.NozzleTargetTemp = &tool.Entry.Target
			}
			nozzleTemps = append(nozzleTemps, printers.NozzleTempEntry{
				Index:  tool.Index,
				Actual: &tool.Entry.Actual,
				Target: &tool.Entry.Target,
			})
		}
		current.NozzleTemps = nozzleTemps
	}

	p.setStatus(current)
}

// handleQueryReport merges Moonraker query data (file, layers, progress,
// homed state) into the cached PrinterStatus. This is a secondary data source
// so it only updates specific fields and preserves the rest.
func (p *Printer) handleQueryReport(q *moonrakerQueryResponse) {
	if q == nil || q.Result.Status == nil {
		return
	}
	current := p.Status()

	if ps := q.Result.Status.PrintStats; ps != nil {
		if ps.Filename != "" {
			current.CurrentFile = ps.Filename
		}
		if ps.Info != nil {
			current.CurrentLayer = ps.Info.CurrentLayer
			current.TotalLayers = ps.Info.TotalLayer
		}
	}
	if vsd := q.Result.Status.VirtualSDCard; vsd != nil {
		current.Progress = vsd.Progress
	}
	// ElapsedTime / TotalTime / RemainingTime: Moonraker's print_duration is
	// the current job's accumulated printing time with pauses excluded.
	// Moonraker reports no total (and no remaining time) of its own, so the
	// total comes from the slicer estimate the Snapmaker app embeds in the
	// G-code filename it sends (see estimatedTimeFromFilename), and the
	// remaining time is that estimate minus the elapsed time — pauses
	// excluded, which is what the vendor phone app counts down from too.
	// All three are cleared when there is no estimate or the job is not
	// printing/paused: Moonraker keeps reporting the finished job's duration
	// after it ends, and a stale total on an idle printer would be misleading.
	if current.State == "printing" || current.State == "paused" {
		if ps := q.Result.Status.PrintStats; ps != nil {
			current.ElapsedTime = int(ps.PrintDuration)
			if est, ok := estimatedTimeFromFilename(ps.Filename); ok {
				current.TotalTime = est
				current.RemainingTime = max(0, est-current.ElapsedTime)
			} else {
				current.TotalTime = 0
				current.RemainingTime = 0
			}
		}
	} else {
		current.ElapsedTime = 0
		current.TotalTime = 0
		current.RemainingTime = 0
	}
	if gm := q.Result.Status.GcodeMove; gm != nil {
		// Paxx firmware doesn't expose homed_axes in gcode_move status.
		// We track homing state via G28 commands sent from the frontend
		// (handleHomeAll in server.go marks homed=true on G28 success).
		// Clear homed when a print starts (updateCard in onboarding.go).
		// Don't try to infer from Z position — Paxx parks Z at ~9.9mm
		// after homing, which is far from the bed.
		if len(gm.Position) >= 3 {
			current.PositionZ = gm.Position[2]
		}
	}

	// Filament channels — the U1's per-toolhead spools and which toolhead is
	// active. Assigned wholesale from this response rather than merged with the
	// cached slice, and always assigned, even when the response carried no
	// filament objects at all: a spool the printer has since unloaded has to
	// leave the card, and mergeWithCache() can only clear a field the driver
	// actually re-sends. A failed query never gets here, so the last known
	// filament state survives like the rest of the cached status.
	current.Toolheads, current.ActiveToolhead = buildToolheads(q.Result.Status)

	p.setStatus(current)
}

// marshalStatus converts the current PrinterStatus to JSON bytes for
// WebSocket broadcast. Used by the server in connectAllPrinters.
func (p *Printer) marshalStatus() ([]byte, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return json.Marshal(p.status)
}

// Status returns the current cached printer status under a read lock.
func (p *Printer) Status() printers.PrinterStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.status
}

// setStatus updates the cached status under a write lock and sends the
// updated status on StatusCh if configured. The send is non-blocking to
// avoid slowing down status processing.
func (p *Printer) setStatus(s printers.PrinterStatus) {
	p.mu.Lock()
	p.status = s
	p.mu.Unlock()

	p.broadcast(s)
}

// broadcast sends s on StatusCh if one is configured. The send is
// non-blocking: a slow consumer (a WS forwarder that has fallen behind) drops
// the update rather than stalling the poll loop.
func (p *Printer) broadcast(s printers.PrinterStatus) {
	if p.StatusCh == nil {
		return
	}
	select {
	case p.StatusCh <- s:
	default:
		// Channel full, drop update (reader is slow)
	}
}

// markUnreachable records that a status poll could not reach the printer.
//
// It never replaces the cached status. A printer that goes quiet mid-print is
// almost certainly still printing, and the temperatures, layer count, progress
// and file name the dashboard already has are the most useful thing it can
// show while the link is down — so those stay, and the status is flagged
// Stale so the UI can say "out of sync" instead of rendering a blank card.
//
// Two cases are deliberately not announced:
//
//   - A blip. Fewer than outageFailureThreshold consecutive polls have
//     failed, so nothing changes at all.
//   - A printer that has never been reachable (LastUpdate is zero). There is
//     no last-known-good to preserve; the initial-connect failure path
//     already reported a plain error, which is the honest thing to show.
func (p *Printer) markUnreachable(reason string) {
	p.mu.Lock()
	p.pollFailures++
	if p.pollFailures < outageFailureThreshold {
		p.mu.Unlock()
		return
	}
	if p.status.LastUpdate == 0 {
		p.mu.Unlock()
		return
	}
	alreadyStale := p.status.Stale
	s := p.status
	s.Online = false
	s.Stale = true
	s.StaleReason = reason
	p.status = s
	p.mu.Unlock()

	if alreadyStale {
		// Already announced at the threshold; re-broadcasting the same
		// degraded state on every failed poll would only churn the clients.
		return
	}
	log.Printf("printer %s: unreachable, serving last known state (%s)", p.cfg.ID, reason)
	p.broadcast(s)
}

// baseURL returns the HTTP base URL for the printer's REST API.
func (p *Printer) baseURL() string {
	if p.testBaseURL != "" {
		return p.testBaseURL
	}
	port := p.cfg.Port
	if port == 0 {
		port = 80
	}
	return fmt.Sprintf("http://%s:%d", p.cfg.Host, port)
}

// buildRequest creates an HTTP request to the printer's REST API, injecting
// the access code as both a query parameter and a header.
//
// The path may already carry a query string — the object query does
// (/printer/objects/query?print_stats&…) — so the separator has to be chosen
// from what is already there. Appending "?access_code=" unconditionally produced
// a URL with two "?" and an object list nobody recognises, which is a silent
// failure: Moonraker answers the malformed query without the filament objects,
// and the card simply never fills in.
func buildURL(base, path, accessCode string) string {
	url := base + path
	if accessCode != "" {
		if strings.Contains(path, "?") {
			url += "&access_code=" + accessCode
		} else {
			url += "?access_code=" + accessCode
		}
	}
	return url
}

func (p *Printer) buildRequest(method, path string, body io.Reader) (*http.Request, error) {
	url := buildURL(p.baseURL(), path, p.cfg.AccessCode)
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, err
	}
	if p.cfg.AccessCode != "" {
		req.Header.Set("X-Access-Code", p.cfg.AccessCode)
	}
	return req, nil
}

// doCommand sends a REST command to the printer and returns an error if the
// response status is not 2xx.
func (p *Printer) doCommand(ctx context.Context, action string) error {
	req, err := p.buildRequest(http.MethodPost, "/api/print/"+action, nil)
	if err != nil {
		return fmt.Errorf("snapmaker %s: building %s request: %w", p.cfg.ID, action, err)
	}
	req = req.WithContext(ctx)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("snapmaker %s: %s request failed: %w", p.cfg.ID, action, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("snapmaker %s: %s returned HTTP %d: %s", p.cfg.ID, action, resp.StatusCode, string(body))
	}
	return nil
}

// Pause sends a pause command to the printer.
func (p *Printer) Pause(ctx context.Context) error {
	return p.doCommand(ctx, "pause")
}

// Resume sends a resume command to the printer.
func (p *Printer) Resume(ctx context.Context) error {
	return p.doCommand(ctx, "resume")
}

// Cancel sends a cancel command to the printer.
func (p *Printer) Cancel(ctx context.Context) error {
	return p.doCommand(ctx, "cancel")
}

// SkipObject sends a G-code command to skip the current object.
// Uses POST /api/printer/command with the skip G-code.
func (p *Printer) SkipObject(ctx context.Context) error {
	req, err := p.buildRequest(http.MethodPost, "/api/printer/command", nil)
	if err != nil {
		return fmt.Errorf("snapmaker %s: building skip request: %w", p.cfg.ID, err)
	}
	req = req.WithContext(ctx)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("snapmaker %s: skip request failed: %w", p.cfg.ID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("snapmaker %s: skip returned HTTP %d: %s", p.cfg.ID, resp.StatusCode, string(body))
	}
	return nil
}

// SetBedTemp is not supported on Snapmaker U1.
func (p *Printer) SetBedTemp(_ context.Context, _ int) error {
	return fmt.Errorf("snapmaker %s: set bed temp not implemented", p.cfg.ID)
}

// SetNozzleTemp is not supported on Snapmaker U1.
func (p *Printer) SetNozzleTemp(_ context.Context, _ int) error {
	return fmt.Errorf("snapmaker %s: set nozzle temp not implemented", p.cfg.ID)
}

// SetChamberTemp is not supported on Snapmaker U1 (no chamber heater).
func (p *Printer) SetChamberTemp(_ context.Context, _ int) error {
	return fmt.Errorf("snapmaker %s: set chamber temp not implemented", p.cfg.ID)
}

// SetLight turns the cavity LED on or off via Moonraker's GCode endpoint.
//
// The cavity_led fixture is RGB-driven (it appears white via R=G=B=1), not
// white-channel-driven, so all four channels must be set together — setting
// only WHITE is a no-op on the real hardware.
func (p *Printer) SetLight(ctx context.Context, on bool) error {
	script := "SET_LED LED=cavity_led RED=1 GREEN=1 BLUE=1 WHITE=1"
	if !on {
		script = "SET_LED LED=cavity_led RED=0 GREEN=0 BLUE=0 WHITE=0"
	}
	if err := p.sendGCode(ctx, script); err != nil {
		return err
	}

	// Track the commanded state — Moonraker cannot report real LED state
	// for this fixture (see lightOn field doc).
	p.mu.Lock()
	p.lightOn = &on
	p.mu.Unlock()

	return nil
}

// HomeAll homes all axes via G-code G28.
func (p *Printer) HomeAll(ctx context.Context) error {
	return p.sendGCode(ctx, "G28")
}

// Jog moves the toolhead by the given relative deltas (mm) at the given
// feedrate (mm/min). It switches to relative positioning (G91), issues a
// single G1 move containing only the axes with a non-zero delta, and
// restores absolute positioning (G90) afterward so subsequent commands
// aren't accidentally interpreted as relative moves — same shape as Bambu's
// jogCommand, adapted to a plain multi-line G-code script (sendGCode takes
// the raw script; no JSON command wrapping needed here, Moonraker's
// gcode/script endpoint does that).
func (p *Printer) Jog(ctx context.Context, x, y, z float64, speedMMPerMin int) error {
	move := "G1"
	if x != 0 {
		move += fmt.Sprintf(" X%g", x)
	}
	if y != 0 {
		move += fmt.Sprintf(" Y%g", y)
	}
	if z != 0 {
		move += fmt.Sprintf(" Z%g", z)
	}
	move += fmt.Sprintf(" F%d", speedMMPerMin)

	script := fmt.Sprintf("G91\n%s\nG90", move)
	return p.sendGCode(ctx, script)
}

// sendGCode sends a GCode command to the printer via Moonraker's
// POST /printer/gcode/script endpoint.
func (p *Printer) sendGCode(ctx context.Context, script string) error {
	body, err := json.Marshal(map[string]string{"script": script})
	if err != nil {
		return fmt.Errorf("snapmaker %s: marshalling gcode: %w", p.cfg.ID, err)
	}

	req, err := p.buildRequest(http.MethodPost, "/printer/gcode/script", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("snapmaker %s: building gcode request: %w", p.cfg.ID, err)
	}
	req = req.WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.gcodeClient.Do(req)
	if err != nil {
		return fmt.Errorf("snapmaker %s: gcode request failed: %w", p.cfg.ID, err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errMsg := fmt.Errorf("snapmaker %s: gcode returned HTTP %d: %s", p.cfg.ID, resp.StatusCode, string(respBody))
		p.maybeMarkUnhomed(respBody)
		return errMsg
	}

	// Moonraker can return HTTP 200 with an embedded error in the JSON body
	// (e.g. klippy not connected, invalid GCode) — check for that too.
	if err := parseMoonrakerError(respBody); err != nil {
		p.maybeMarkUnhomed(respBody)
		return fmt.Errorf("snapmaker %s: gcode failed: %w", p.cfg.ID, err)
	}
	return nil
}

// maybeMarkUnhomed checks an error response body for "Must home" messages
// and, if found, sets status.Homed to false so the frontend can offer
// homing (see openZJogModal which checks cache.homed === false).
func (p *Printer) maybeMarkUnhomed(respBody []byte) {
	bodyStr := string(respBody)
	if !strings.Contains(bodyStr, "Must home") {
		return
	}
	p.mu.Lock()
	if p.status.Homed != nil && !*p.status.Homed {
		p.mu.Unlock()
		return
	}
	p.status.Homed = boolPtr(false)
	s := p.status
	p.mu.Unlock()
	if p.StatusCh != nil {
		select {
		case p.StatusCh <- s:
		default:
		}
	}
}

// CameraStreams returns the available camera/display streams for this printer.
// The U1 has a built-in webcam at /webcam/stream.mjpg on the printer's HTTP port
// and a touchscreen snapshot endpoint at /screen/snapshot.
// Users can add additional cameras via CameraDef in config.
func (p *Printer) CameraStreams() []printers.CameraStream {
	if p.cfg.Host == "" {
		return nil
	}
	port := p.cfg.Port
	if port == 0 {
		port = 80
	}
	base := fmt.Sprintf("http://%s:%d", p.cfg.Host, port)

	// Build a full URL with optional access_code query parameter.
	// Follows the same pattern as Bambu's CameraStreams which includes ?token=xxx.
	withAuth := func(path string) string {
		u, _ := url.Parse(base + path)
		if p.cfg.AccessCode != "" {
			q := u.Query()
			q.Set("access_code", p.cfg.AccessCode)
			u.RawQuery = q.Encode()
		}
		return u.String()
	}

	return []printers.CameraStream{
		// The U1 runs Fluidd (Klipper web UI) on port 80. The touchscreen
		// snapshot endpoint at /screen/snapshot returns a PNG image.
		// The interactive page is at /screen/ and is linked from the dashboard.
		{URL: withAuth("/webcam/stream.mjpg"), Type: "internal", Label: "Camera"},
		{URL: withAuth("/screen/snapshot"), Type: "touchscreen", Label: "Touchscreen"},
	}
}

// SetHomed marks the printer as homed (or not). Used when firmware
// doesn't expose homed_axes (e.g. Paxx/Snapmaker U1). nil clears the
// cached homed state.
func (p *Printer) SetHomed(homed *bool) {
	st := p.Status()
	st.Homed = homed
	p.setStatus(st)
}
