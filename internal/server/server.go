package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chrisjohnson/printer-dashboard/internal/camera"
	"github.com/chrisjohnson/printer-dashboard/internal/config"
	"github.com/chrisjohnson/printer-dashboard/internal/printers"
	"github.com/chrisjohnson/printer-dashboard/internal/printers/bambu"
	"github.com/chrisjohnson/printer-dashboard/internal/printers/snapmaker"
	"github.com/chrisjohnson/printer-dashboard/internal/ws"
	"github.com/gorilla/websocket"
)

// Server holds the HTTP server, printer registry, and dependencies.
type Server struct {
	cfg               *config.Config
	http              *http.Server
	mux               *http.ServeMux
	printers          map[string]printers.Printer
	mu                sync.RWMutex
	bambuCloud        *bambu.BambuCloudClient // cached for onboarding/reload
	configPath        string                  // path to config.yaml for saving
	printersCtx       context.CancelFunc      // cancel for printer connection goroutines
	cameraMgr         *camera.CameraManager   // persistent Bambu camera connections
	rtspMgr           *camera.Go2RTCManager   // go2rtc subprocess manager for RTSPS cameras
	// cameraFrames is the shared last-good-frame cache behind
	// /api/camera/frame. Sharing it is the point: the endpoint fills it, and
	// the camera health check reads it to tell a client "the stream is down
	// but here is the frame we still have, N seconds old" instead of
	// declaring the camera gone.
	cameraFrames      *camera.FrameCache
	// camerasEnabled is the live camera-streaming state, toggled at runtime from
	// the dashboard header. Guarded by mu because the HTTP handlers read it on
	// every request while the toggle writes it.
	//
	// DISABLE_CAMERAS only chooses the *initial* value: production omits it and
	// comes up streaming, dev instances set it and come up quiet, and either can
	// be flipped from the UI without a restart. The state is deliberately not
	// persisted — a dev instance that enabled cameras for a look should not come
	// back up next week still holding a printer's single camera session.
	camerasEnabled bool
	skipTracker       *SkipTracker            // per-printer skipped-object history for the current print
	hmsDismissTracker *HMSDismissTracker      // per-printer dismissed HMS codes

	// lastPrintState tracks each printer's last-seen state so
	// startStatusForwarder can detect the "printing" -> not-"printing"
	// transition and clear that printer's skipTracker history.
	lastPrintStateMu sync.Mutex
	lastPrintState   map[string]string

	// Onboarding provisional state (single-user, set during wizard)
	onboardingMu      sync.Mutex
	onboardingEmail   string // email for 2FA flow
	onboardingToken   string
	onboardingUserID  string
	onboardingDevices []bambu.DeviceInfo
	onboardingCloud   *bambu.BambuCloudClient // partially-authenticated client

	// wsHub manages WebSocket connections for real-time status updates.
	wsHub *ws.Hub
}

// New creates a new Server from the provided config.
func New(cfg *config.Config, configPath string) (*Server, error) {
	mux := http.NewServeMux()

	s := &Server{
		cfg:               cfg,
		mux:               mux,
		printers:          make(map[string]printers.Printer),
		configPath:        configPath,
		skipTracker:       NewSkipTracker(),
		hmsDismissTracker: NewHMSDismissTracker(),
		cameraFrames:      camera.NewFrameCache(),
		lastPrintState:    make(map[string]string),
		http: &http.Server{
			Addr:    cfg.Listen,
			Handler: noCacheMiddleware(mux),
		},
	}

	// Initialize persistent camera connection manager.
	s.cameraMgr = camera.NewCameraManager(context.Background())

	// Initialize go2rtc manager for RTSPS camera streams (H2S, etc.)
	s.rtspMgr = camera.NewGo2RTCManager("", 0)

	// Initialize WebSocket hub for real-time status updates
	s.wsHub = ws.NewHub()
	go s.wsHub.Run()

	s.warnIfConfigUnwritable()

	s.initBambuCloud()
	s.initPrinters()
	s.migratePrinterModels() // backfill model for printers added before model field existed

	s.camerasEnabled = !config.CamerasDisabledByEnv()
	if s.camerasEnabled {
		s.warmUpCameras()
	} else {
		log.Printf("cameras start disabled (DISABLE_CAMERAS); enable them from the dashboard header if needed")
	}

	s.registerRoutes()
	return s, nil
}

// warnIfConfigUnwritable checks at startup whether the dashboard can persist
// config changes, and says so plainly when it cannot.
//
// Checked at startup rather than discovered at save time, because the only thing
// that needs a writable config is the onboarding wizard — and finding out mid
// flow, after the user has already completed an email-and-2FA Bambu sign-in,
// means the credential they just earned is quietly thrown away. The usual cause
// is a bind-mounted config.yaml owned by a host user the container's own user
// is not, which `:rw` on the mount does nothing about: the mount flag governs
// the mount, not the file's permissions. See "Why --user 0:0 is required" in
// the README.
//
// Opens without O_TRUNC or O_CREATE, so this is a pure permission probe and
// cannot disturb the file.
func (s *Server) warnIfConfigUnwritable() {
	if s.configPath == "" {
		return
	}

	f, err := os.OpenFile(s.configPath, os.O_WRONLY, 0)
	if err == nil {
		f.Close()
		return
	}

	if errors.Is(err, fs.ErrPermission) {
		log.Printf("WARNING: %s is not writable by this process, so config changes cannot be saved.", s.configPath)
		log.Printf("  Adding printers from the onboarding wizard will fail at the final step.")
		log.Printf("  Run the container as a user that owns the file (e.g. --user 0:0 under")
		log.Printf("  rootless podman) or make it writable — see the README.")
		return
	}
	// Missing or unreadable for some other reason: worth a line, but the server
	// has already loaded a config and can still run.
	log.Printf("WARNING: could not open %s for writing: %v", s.configPath, err)
}

// initBambuCloud sets up the Bambu cloud client and attempts authentication.
func (s *Server) initBambuCloud() {
	cfg := s.cfg
	if cfg.BambuAccount == nil {
		return
	}

	s.bambuCloud = bambu.NewBambuCloudClient(cfg.BambuAccount.Region)
	// Seed the user ID from config before any auth attempt, so command signing
	// survives a dead or missing token (see SetUserID).
	s.bambuCloud.SetUserID(cfg.BambuAccount.UserID)

	// Token persistence: ~/.printer-dashboard/bambu_token_{email}.json
	tokenPath := bambu.DefaultTokenPath(cfg.BambuAccount.Email)
	if cfg.BambuAccount.Token != "" {
		tokenPath = filepath.Join(bambu.DefaultTokenDir, "bambu_token.json")
	}
	s.bambuCloud.SetTokenFile(tokenPath)

	// Authentication strategy (tried in order):
	// 1. Token from config
	// 2. Saved token from disk
	// 3. Email/password login (may require 2FA)

	authenticated := false

	// Strategy 1: Token from config
	if cfg.BambuAccount.Token != "" {
		log.Printf("Trying Bambu cloud auth with config token...")
		if err := s.bambuCloud.LoginWithToken(cfg.BambuAccount.Token); err != nil {
			log.Printf("WARNING: Bambu cloud token from config rejected: %v", err)
		} else {
			authenticated = true
		}
	}

	// Strategy 2: Saved token from disk
	if !authenticated {
		if loaded, err := s.bambuCloud.LoadToken(); err != nil {
			log.Printf("WARNING: Could not load saved Bambu token: %v", err)
		} else if loaded {
			log.Printf("Loaded saved Bambu token from %s", tokenPath)
			if s.bambuCloud.TokenValid() {
				if _, err := s.bambuCloud.GetDevices(); err != nil {
					// Only discard the credential if the cloud actually refused
					// it. This used to delete on any error whatsoever, so a
					// machine coming up before the network was ready destroyed a
					// token that still worked and turned a two-second race into
					// a forced re-login.
					if errors.Is(err, bambu.ErrAuthRejected) {
						log.Printf("WARNING: Saved Bambu token was rejected by the cloud, deleting it: %v", err)
						s.bambuCloud.DeleteToken()
					} else {
						log.Printf("WARNING: could not verify saved Bambu token, keeping it: %v", err)
					}
				} else {
					authenticated = true
					log.Printf("Bambu cloud: saved token is valid, expires in %s",
						bambu.FormatDuration(s.bambuCloud.TokenLifetimeLeft()))
				}
			} else {
				log.Printf("Saved Bambu token expired (was valid for %s, delete and re-auth)",
					bambu.FormatDuration(s.bambuCloud.TokenLifetimeLeft()))
				s.bambuCloud.DeleteToken()
			}
		}
	}

	// Strategy 3: Email/password (best-effort)
	if !authenticated && cfg.BambuAccount.Email != "" && cfg.BambuAccount.Password != "" {
		log.Printf("Attempting Bambu cloud login with email/password...")
		if err := s.bambuCloud.Login(cfg.BambuAccount.Email, cfg.BambuAccount.Password, nil); err != nil {
			log.Printf("WARNING: Bambu cloud login failed (2FA may be required): %v", err)
		} else {
			authenticated = true
		}
	}

	if !authenticated {
		log.Printf("WARNING: No valid Bambu cloud authentication available.")
		log.Printf("  Bambu printers will be shown as needing sign-in. Connect your Bambu account at /onboarding.")
	}
}

// initPrinters creates printer clients from config. Safe to call after config change.
func (s *Server) initPrinters() {
	cfg := s.cfg
	s.mu.Lock()
	defer s.mu.Unlock()

	// Clear existing printers
	s.printers = make(map[string]printers.Printer)

	for _, pdef := range cfg.Printers {
		var p printers.Printer
		switch pdef.Type {
		case "bambu":
			// Registered even without usable credentials. Skipping the printer
			// outright made the dashboard quietly show fewer printers than the
			// config listed, with the reason only in a log line nobody reads —
			// the worst possible failure for a monitoring page, because a
			// missing printer looks exactly like a printer you are not looking
			// at. Connect() short-circuits to an explicit "needs sign-in" state
			// instead (see bambu.Client.MarkAuthUnavailable).
			bp := bambu.New(pdef, s.bambuCloud)
			if s.bambuCloud == nil || s.bambuCloud.Token() == "" {
				log.Printf("WARNING: printer %q has no usable Bambu cloud credentials — registering it as needing sign-in", pdef.Name)
			}
			if pdef.Model != "" {
				bp.SetModel(pdef.Model)
			}
			if s.wsHub != nil {
				// Set up a buffered channel for real-time status updates.
				// The broadcast goroutine is started in connectAllPrinters
				// so it can be cancelled with the printer context on reload.
				bp.StatusCh = make(chan printers.PrinterStatus, 16)
			}
			p = bp
		case "snapmaker":
			sp := snapmaker.New(pdef)
			if s.wsHub != nil {
				// Set up a buffered channel for real-time status updates.
				// The broadcast goroutine is started in connectAllPrinters
				// so it can be cancelled with the printer context on reload.
				sp.StatusCh = make(chan printers.PrinterStatus, 16)
			}
			p = sp
		default:
			log.Printf("WARNING: printer %q has unsupported type %q — skipping", pdef.Name, pdef.Type)
			continue
		}
		s.printers[pdef.ID] = p
		log.Printf("Registered printer: %s (%s)", pdef.Name, pdef.Type)
	}
}

// migratePrinterModels backfills the Model field for printers that were added
// to config.yaml before the model field existed (e.g., via older onboarding code).
// It queries the Bambu cloud API and persists any discovered models.
func (s *Server) migratePrinterModels() {
	if s.bambuCloud == nil {
		return
	}
	devices, err := s.bambuCloud.GetDevices()
	if err != nil {
		log.Printf("migrate models: could not fetch device list: %v", err)
		return
	}
	modelBySerial := make(map[string]string, len(devices))
	for _, d := range devices {
		modelBySerial[d.DevID] = d.DevModelName
	}

	changed := false
	for i, p := range s.cfg.Printers {
		if p.Type != "bambu" || p.Model != "" {
			continue
		}
		if model, ok := modelBySerial[p.Serial]; ok && model != "" {
			s.cfg.Printers[i].Model = model
			changed = true
			log.Printf("migrate models: set model %q for printer %q (%s)", model, p.Name, p.Serial)
		}
	}
	if changed {
		if err := s.cfg.Save(); err != nil {
			log.Printf("migrate models: failed to save config: %v", err)
		} else {
			log.Printf("migrate models: config saved with backfilled model fields")
		}
	}
}

// Start begins the HTTP server and printer connections, blocks until ctx cancels.
func (s *Server) Start(ctx context.Context) error {
	// Start printer connection loops in background
	printerCtx, cancelPrinters := context.WithCancel(context.Background())
	s.printersCtx = cancelPrinters
	defer cancelPrinters()

	s.connectAllPrinters(printerCtx)

	// Start HTTP server
	errCh := make(chan error, 1)
	go func() {
		log.Printf("HTTP server listening on %s", s.cfg.Listen)
		if err := s.http.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("http serve: %w", err)
		}
	}()

	select {
	case <-ctx.Done():
		log.Println("Shutting down...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := s.http.Shutdown(shutdownCtx)
		if s.cameraMgr != nil {
			s.cameraMgr.Stop()
		}
		if s.rtspMgr != nil {
			s.rtspMgr.StopAll()
			log.Println("Stopped all go2rtc instances")
		}
		return err
	case err := <-errCh:
		return err
	}
}

// connectAllPrinters launches all registered printer connection goroutines
// and, for printers with a StatusCh, forwarding goroutines that broadcast
// status updates to all connected WebSocket clients.
func (s *Server) connectAllPrinters(ctx context.Context) {
	for id, p := range s.printers {
		// Start status forwarding for printers with a StatusCh.
		if s.wsHub != nil {
			if bp, ok := p.(*bambu.Client); ok && bp.StatusCh != nil {
				s.startStatusForwarder(ctx, id, bp.StatusCh)
			}
			if sp, ok := p.(*snapmaker.Printer); ok && sp.StatusCh != nil {
				s.startStatusForwarder(ctx, id, sp.StatusCh)
			}
		}

		// Start the printer connection goroutine (blocks until ctx cancelled).
		go func(printer printers.Printer) {
			log.Printf("Connecting to printer: %s", printer.Name())
			if err := printer.Connect(ctx); err != nil {
				log.Printf("Printer %s disconnected with error: %v", printer.Name(), err)
			}
		}(p)
	}
}

// startStatusForwarder reads from statusCh and broadcasts every received
// status to all WebSocket clients. It exits when ctx is cancelled or the
// channel is closed.
func (s *Server) startStatusForwarder(ctx context.Context, printerID string, statusCh chan printers.PrinterStatus) {
	go func(pid string, ch chan printers.PrinterStatus) {
		log.Printf("[ws] starting status forwarder for printer %s", pid)
		defer log.Printf("[ws] stopped status forwarder for printer %s", pid)
		for {
			select {
			case status, ok := <-ch:
				if !ok {
					return
				}
				s.clearSkippedOnPrintEnd(pid, status.State)
				s.reconcileHMSDismissals(pid, status)
				filtered := s.filterDismissedHMS(pid, status)
				enriched := s.enrichStatusWithCameras(pid, filtered)
				msg := map[string]any{
					"type":    "printer_update",
					"printer": enriched,
				}
				data, err := json.Marshal(msg)
				if err != nil {
					continue
				}
				s.wsHub.Broadcast(data)
			case <-ctx.Done():
				return
			}
		}
	}(printerID, statusCh)
}

// clearSkippedOnPrintEnd resets printerID's SkipTracker history the moment
// its print session actually ends (job finished, cancelled, or errored) — a
// print session's skipped-object list has no meaning once that session ends.
// "printing" and "paused" both count as the same in-progress session (a
// pause must NOT clear skip history), so this only fires when the state
// leaves that pair entirely. No-ops on every other transition, including the
// first status ever seen for a printer (lastPrintState starts empty, so
// there is no stale in-progress state to transition away from).
func (s *Server) clearSkippedOnPrintEnd(printerID, state string) {
	wasActive := func(st string) bool { return st == "printing" || st == "paused" }

	s.lastPrintStateMu.Lock()
	prev := s.lastPrintState[printerID]
	s.lastPrintState[printerID] = state
	s.lastPrintStateMu.Unlock()

	if wasActive(prev) && !wasActive(state) {
		s.skipTracker.Clear(printerID)
	}
}

// reconcileHMSDismissals resets printerID's dismissed-HMS-code history, and
// only when the printer itself asserted the clear.
//
// The rule: a dismissal sticks for as long as the printer keeps reporting the
// code, across a report that omits `hms` (delta/heartbeat reports do this
// constantly), across the driver's staleness decay, and across the printer
// re-asserting the same code after a gap. It resets only on an explicit
// `"hms": []` — the one thing in the Bambu protocol that is the printer saying
// "I have nothing to report" (see docs/printer-protocol-reference.md §6).
//
// That distinction is the whole point. Reconciling against every status, as
// this used to, treated a dashboard *inference* as a printer clear: the decay
// empties HMSErrors/HMSWarnings after two healthy reports that happened to
// omit `hms`, Reconcile then saw an empty active set and dropped the
// dismissals, and the very next pushall re-asserted the codes the user had
// just dismissed. On a printer that latches a maintenance notice (the H2S's
// motor-noise and lubrication codes) that made dismissal effectively
// impossible — the notice returned within seconds, with no printer involved.
//
// The cost of the stricter rule is that a code the printer clears silently and
// later re-fires stays hidden until an explicit clear arrives. That is the
// right trade: HMS codes are stable identifiers of conditions, not of
// occurrences, and the printer restart that §6.1 notes is what actually resets
// the printer's own HMS state also sends the explicit empty array.
func (s *Server) reconcileHMSDismissals(printerID string, status printers.PrinterStatus) {
	if !status.HMSExplicitClear {
		return
	}
	// An explicit `"hms": []` means an empty active set by definition, so
	// everything this printer has dismissed is released.
	s.hmsDismissTracker.Reconcile(printerID, nil)
}

// filterDismissedHMS returns a copy of status with any HMSErrors/HMSWarnings
// entries whose code has been dismissed for printerID removed. This is an
// outbound-serialization concern only — it must run at each point a status
// leaves the server (list/get/websocket), not on the underlying
// PrinterStatus that other logic (e.g. state computation, reconciliation)
// relies on seeing in full.
func (s *Server) filterDismissedHMS(printerID string, status printers.PrinterStatus) printers.PrinterStatus {
	status.HMSErrors = s.filterDismissedHMSEntries(printerID, status.HMSErrors)
	status.HMSWarnings = s.filterDismissedHMSEntries(printerID, status.HMSWarnings)
	return status
}

// filterDismissedHMSEntries removes any entry whose Code is dismissed for
// printerID. Always returns a non-nil slice: an empty one when nothing is
// left. That is not cosmetic — hms_errors/hms_warnings are serialized without
// omitempty, and a nil slice marshals to `null`, which mergeWithCache() skips
// exactly as it skips an absent key. Returning nil here would reintroduce the
// resurrection bug the struct tags just fixed.
func (s *Server) filterDismissedHMSEntries(printerID string, entries []printers.HMSEntry) []printers.HMSEntry {
	filtered := make([]printers.HMSEntry, 0, len(entries))
	for _, e := range entries {
		if s.hmsDismissTracker.IsDismissed(printerID, e.Code) {
			continue
		}
		filtered = append(filtered, e)
	}
	return filtered
}

// reloadConfig re-reads config.yaml, re-initializes Bambu cloud + printers.
// Used after onboarding writes a new config.
func (s *Server) reloadConfig() error {
	// Cancel existing printer connections
	if s.printersCtx != nil {
		s.printersCtx()
	}

	// Re-read config
	cfg, err := config.Load(s.configPath)
	if err != nil {
		return fmt.Errorf("reloading config: %w", err)
	}
	s.cfg = cfg

	// Re-init Bambu cloud
	s.bambuCloud = nil
	s.initBambuCloud()

	// Re-init printers
	s.initPrinters()

	// Restart connections
	printerCtx, cancel := context.WithCancel(context.Background())
	s.printersCtx = cancel
	s.connectAllPrinters(printerCtx)

	log.Printf("Configuration reloaded: %d printer(s) registered", len(s.printers))
	return nil
}

// wsUpgrader upgrades HTTP connections to WebSocket connections.
// It allows all origins since the dashboard is a single-user application.
var wsUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// noCacheMiddleware wraps an http.Handler to set headers that prevent browser
// caching. This is appropriate for a development/personal-project dashboard
// where stale content after redeploy is worse than an extra request.
func noCacheMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) registerRoutes() {
	// Web UI
	s.mux.HandleFunc("GET /", s.handleIndex)

	// Onboarding wizard
	s.mux.HandleFunc("GET /onboarding", s.handleOnboardingStart)
	s.mux.HandleFunc("GET /onboarding/bambu", s.handleOnboardingBambuLoginPage)
	s.mux.HandleFunc("POST /onboarding/bambu/login", s.handleOnboardingBambuLogin)
	s.mux.HandleFunc("GET /onboarding/bambu/code", s.handleOnboardingBambuCodePage)
	s.mux.HandleFunc("POST /onboarding/bambu/code", s.handleOnboardingBambuCodeSubmit)
	s.mux.HandleFunc("GET /onboarding/bambu/select", s.handleOnboardingBambuSelect)
	s.mux.HandleFunc("POST /onboarding/bambu/save", s.handleOnboardingBambuSave)
	s.mux.HandleFunc("GET /onboarding/snapmaker", s.handleOnboardingSnapmakerPage)
	s.mux.HandleFunc("POST /onboarding/snapmaker/save", s.handleOnboardingSnapmakerSave)

	// WebSocket
	s.mux.HandleFunc("GET /ws", s.handleWebSocket)

	// API
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/printers", s.handleListPrinters)
	s.mux.HandleFunc("GET /api/cameras", s.handleGetCameras)
	s.mux.HandleFunc("POST /api/cameras", s.handleSetCameras)
	s.mux.HandleFunc("GET /api/printers/{id}", s.handleGetPrinter)
	s.mux.HandleFunc("POST /api/printers/{id}/pause", s.handlePause)
	s.mux.HandleFunc("POST /api/printers/{id}/resume", s.handleResume)
	s.mux.HandleFunc("POST /api/printers/{id}/cancel", s.handleCancel)
	s.mux.HandleFunc("POST /api/printers/{id}/skip", s.handleSkipObject)
	s.mux.HandleFunc("GET /api/printers/{id}/skipped", s.handleGetSkipped)
	s.mux.HandleFunc("POST /api/printers/{id}/bed-temp", s.handleSetBedTemp)
	s.mux.HandleFunc("POST /api/printers/{id}/nozzle-temp", s.handleSetNozzleTemp)
	s.mux.HandleFunc("POST /api/printers/{id}/chamber-temp", s.handleSetChamberTemp)
	s.mux.HandleFunc("POST /api/printers/{id}/light", s.handleSetLight)
	s.mux.HandleFunc("POST /api/printers/{id}/home", s.handleHomeAll)
	s.mux.HandleFunc("POST /api/printers/{id}/jog", s.handleJog)
	s.mux.HandleFunc("POST /api/printers/{id}/hms/dismiss", s.handleDismissHMS)

	// Camera stream proxy (same-origin proxy to avoid mixed-content issues)
	// The camera HTTP handlers are a second, independent route into the camera
	// manager: both call GetBuffer directly, so a stale browser tab, a bookmark,
	// or any scripted request for a camera URL would still dial the printer and
	// win its single-session camera slot even from an instance configured never
	// to touch cameras. Gating only the startup pre-connect and the status
	// endpoint left that door open.
	//
	// The check runs per request rather than at registration time. Registering
	// different handlers based on a field set during construction would work
	// today, but it silently depends on ordering — set the flag after
	// registerRoutes() and the gate evaporates with no error. A request-time
	// check cannot be bypassed that way, and it is testable without rebuilding
	// the server.
	s.mux.HandleFunc("GET /api/camera/proxy", s.gateCameras(camera.Handler(s.cameraMgr, s.rtspMgr)))
	s.mux.HandleFunc("GET /api/camera/frame", s.gateCameras(camera.FrameHandlerWithCache(s.cameraMgr, s.rtspMgr, s.cameraFrames)))

	// Camera status & reconnect (for surfacing auth/stream errors with refresh)
	s.mux.HandleFunc("GET /api/printers/{id}/camera-status", s.handleCameraStatus)
	s.mux.HandleFunc("POST /api/printers/{id}/camera-reconnect", s.handleCameraReconnect)
}

// renderTemplate is a helper that executes a Go template and writes to the response.
func renderTemplate(w http.ResponseWriter, tmpl string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	t, err := template.New("page").Parse(tmpl)
	if err != nil {
		http.Error(w, "Template error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := t.Execute(w, data); err != nil {
		log.Printf("Template execute error: %v", err)
	}
}

// getPrinter safely retrieves a printer by ID from the registry.
func (s *Server) getPrinter(id string) (printers.Printer, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.printers[id]
	return p, ok
}

// writeJSON is a helper to marshal and write a JSON response.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("Error writing JSON response: %v", err)
	}
}

// enrichStatusWithCameras merges the printer driver's camera streams with
// externally-configured cameras from CameraDef configs.
// Ordering: driver internal → config external → driver external/touchscreen.
// The caller must NOT hold s.mu (this method acquires it as needed).
func (s *Server) enrichStatusWithCameras(printerID string, status printers.PrinterStatus) printers.PrinterStatus {
	s.mu.RLock()
	p, ok := s.printers[printerID]
	s.mu.RUnlock()
	if !ok {
		return status
	}

	return s.enrichWithStreams(p.CameraStreams(), printerID, status)
}

// enrichWithStreams is a helper that merges camera streams into a status.
// It does not acquire any locks — the caller is responsible for ensuring
// the config data is safe to read.
// warmUpCameras pre-connects every configured camera so frames are already
// buffered before the first browser page load, eliminating the broken-image
// flash. Called at startup when cameras start enabled, and again whenever the
// runtime toggle turns them on.
func (s *Server) warmUpCameras() {
	for _, pdef := range s.cfg.Printers {
		if pdef.Type != "bambu" || pdef.Host == "" || pdef.AccessCode == "" {
			continue
		}
		if bambu.UsesRTSPS(pdef.Model) {
			// H2-series / X1-series: try RTSPS streams (port 322, requires LAN
			// mode). Only the BirdsEye (/live/1) feed is pre-connected; the
			// Toolhead (/live/2) feed starts lazily on first request.
			rtspsURL := fmt.Sprintf("rtsps://bblp:%s@%s:322/streaming/live/1", pdef.AccessCode, pdef.Host)
			parsedURL, err := url.Parse(rtspsURL)
			if err != nil {
				log.Printf("camera: failed to parse RTSPS camera URL for %s: %v", pdef.Name, err)
				continue
			}
			streamKey := camera.RTSPStreamKey(parsedURL)
			if _, err := s.rtspMgr.Start(context.Background(), streamKey, rtspsURL); err != nil {
				log.Printf("camera: failed to pre-connect camera %s via RTSPS: %v", pdef.Name, err)
			}
		} else {
			// P1S/A1 series: use bambus:// binary protocol on port 6000
			s.cameraMgr.GetBuffer(pdef.Host, 6000, pdef.AccessCode)
		}
	}
}

// releaseCameras hands every camera session back to the printers. Cancelling
// the connections rather than just hiding the pictures is the point: Bambu
// camera ports are single-session and silently drop further clients, so an
// instance that merely stops displaying a camera it still holds would leave
// every other instance — including production — staring at a timeout.
func (s *Server) releaseCameras() {
	// Nil-tolerant: a Server built without the camera managers (unit tests, and
	// any future construction path that wires them lazily) must still be able to
	// record the state change rather than crash on the way to saying "nothing to
	// release".
	if s.cameraMgr != nil {
		s.cameraMgr.ReleaseAll()
	}
	if s.rtspMgr != nil {
		s.rtspMgr.StopAll()
	}
	if s.cameraFrames != nil {
		s.cameraFrames.ClearAll()
	}
}

// camerasOn reports the live toggle state.
func (s *Server) camerasOn() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.camerasEnabled
}

// setCamerasOn flips the runtime state and starts or releases the connections
// to match. Returns the number of local camera sessions still held, so the
// caller can confirm the release actually happened.
func (s *Server) setCamerasOn(on bool) int {
	s.mu.Lock()
	changed := s.camerasEnabled != on
	s.camerasEnabled = on
	s.mu.Unlock()

	if !changed {
		return s.activeCameraSessions()
	}

	if on {
		log.Printf("camera streaming enabled at runtime")
		s.warmUpCameras()
	} else {
		log.Printf("camera streaming disabled at runtime, releasing sessions")
		s.releaseCameras()
	}
	return s.activeCameraSessions()
}

// activeCameraSessions is the nil-safe read used by the toggle and the API.
func (s *Server) activeCameraSessions() int {
	if s.cameraMgr == nil {
		return 0
	}
	return s.cameraMgr.ActiveCameras()
}

// handleGetCameras reports the live camera-streaming state.
func (s *Server) handleGetCameras(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"enabled":  s.camerasOn(),
		"sessions": s.activeCameraSessions(),
	})
}

// handleSetCameras flips camera streaming at runtime.
//
// The state is in memory only and intentionally never written to config.yaml:
// DISABLE_CAMERAS picks the starting value, this chooses the current one, and a
// restart resets it. That is what makes it safe to leave a dev instance running
// after taking a look at the video — it cannot come back tomorrow still holding
// a printer's single camera session.
func (s *Server) handleSetCameras(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, `expected JSON body {"enabled": true|false}`)
		return
	}
	if body.Enabled == nil {
		writeError(w, http.StatusBadRequest, `missing "enabled"`)
		return
	}

	sessions := s.setCamerasOn(*body.Enabled)
	log.Printf("camera streaming %v requested (sessions now held: %d)", *body.Enabled, sessions)

	writeJSON(w, 200, map[string]any{
		"enabled":  s.camerasOn(),
		"sessions": sessions,
	})
}

// gateCameras wraps a camera handler so a DISABLE_CAMERAS instance refuses the
// request instead of opening a connection to the printer.
func (s *Server) gateCameras(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.camerasOn() {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"ok": false, "disabled": true,
				"error": "cameras are disabled in this instance (DISABLE_CAMERAS)",
			})
			return
		}
		next(w, r)
	}
}

func (s *Server) enrichWithStreams(driverStreams []printers.CameraStream, printerID string, status printers.PrinterStatus) printers.PrinterStatus {
	if !s.camerasOn() {
		// Nothing to advertise, so nothing to render and nothing to poll. This
		// is the one place both handleListPrinters and handleGetPrinter funnel
		// camera data through, so gating here covers the whole API.
		return status
	}

	// External cameras from config
	var configStreams []printers.CameraStream
	for _, cam := range s.cfg.Cameras {
		if cam.PrinterID == printerID {
			configStreams = append(configStreams, printers.CameraStream{
				URL:   cam.URL,
				Type:  "external",
				Label: cam.Name,
			})
		}
	}

	if len(driverStreams) == 0 && len(configStreams) == 0 {
		return status
	}

	// Merge: internal drivers → config externals → remaining drivers
	var merged []printers.CameraStream
	for _, s := range driverStreams {
		if s.Type == "internal" {
			merged = append(merged, s)
		}
	}
	merged = append(merged, configStreams...)
	for _, s := range driverStreams {
		if s.Type != "internal" {
			merged = append(merged, s)
		}
	}

	// Rewrite camera URLs to go through our same-origin proxy.
	for i := range merged {
		if merged[i].Type != "touchscreen" {
			merged[i].URL = proxyCameraURL(merged[i].URL)
		}
	}

	status.CameraStreams = merged
	return status
}

// proxyCameraURL rewrites a camera stream URL to go through the server-side
// proxy endpoint, keeping requests same-origin to avoid mixed-content issues.
func proxyCameraURL(rawURL string) string {
	if rawURL == "" {
		return rawURL
	}
	return "/api/camera/proxy?url=" + url.QueryEscape(rawURL)
}

// writeError is a helper to write a JSON error response.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// --- WebSocket ---

// handleWebSocket upgrades an HTTP connection to a WebSocket connection and
// registers the client with the hub. Clients receive real-time printer status
// updates as JSON messages.
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[ws] upgrade error: %v", err)
		return
	}

	client := ws.NewClient(s.wsHub, conn)
	s.wsHub.Register(client)

	go client.WritePump()
	go client.ReadPump()
}

// --- Web UI ---

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	printerCount := len(s.printers)
	s.mu.RUnlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	if printerCount == 0 {
		// Show onboarding welcome page
		renderTemplate(w, indexOnboardingTemplate, nil)
		return
	}

	// Show the dashboard. SkeletonCards lets the template render N
	// placeholder cards server-side (matching the real printer count) so the
	// client-side innerHTML swap in loadPrinters() doesn't change page
	// height/layout once real data arrives.
	renderTemplate(w, indexDashboardTemplate, map[string]any{
		"HasPrinters":     true,
		"SkeletonCards":   make([]struct{}, printerCount),
		"CamerasEnabled":  s.camerasOn(),
	})
}

// --- API Handlers ---

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// printerSortPriority returns a sort tier for a printer's status:
//
//	0 = the printer itself is faulted (needs attention before anything else)
//	1 = a job is in progress (printing, paused)
//	2 = nothing running (idle, complete), nothing known, or we are locked out
//
// The tiers are an allowlist, not a default-to-active fallback. Letting an
// unrecognised state fall through to "active" is what made a finished print
// outrank a live one: "complete" landed in the active tier and then won the
// A-Z tiebreak, so a P1S that ended hours ago sat above a U1 printing right
// now. A print that has finished is not more urgent than one that is running.
//
// A rejected cloud credential is demoted to the last tier on purpose. It
// surfaces as State="error" when the printer has never reported anything, but
// that error is the dashboard being blind, not the printer being broken — and
// an expired sign-in is permanent until a human fixes it, so leaving it in
// tier 0 would pin two cards with nothing live on them above every print
// actually running, forever. It gets a loud banner and a red bell instead of a
// sort promotion.
func printerSortPriority(s printers.PrinterStatus) int {
	if s.AuthInvalid {
		// Our problem, not the printer's, and it will not resolve on its own.
		return 3
	}
	switch s.State {
	case "error":
		if s.PrintFailed {
			// A job died. Filament is in the nozzle and something is waiting on
			// a human, so this is the top of the list.
			return 0
		}
		// A standing fault on an idle printer — a degraded SD card, a worn
		// part. Worth knowing about, but it has been true for weeks and will
		// still be true tomorrow, so it must not permanently outrank every
		// print that is actually running right now.
		return 2
	case "printing", "paused":
		return 1
	default: // "idle", "complete", "unknown", ""
		return 3
	}
}

func (s *Server) handleListPrinters(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	printerList := make([]printers.PrinterStatus, 0, len(s.printers))
	for id, p := range s.printers {
		status := s.filterDismissedHMS(id, p.Status())
		printerList = append(printerList, s.enrichWithStreams(p.CameraStreams(), id, status))
	}
	s.mu.RUnlock()

	// Three-tier sort: error (needs attention) → running → finished/idle.
	// Within a tier, live data sorts above a frozen last-known snapshot (a
	// printer that went blind mid-print keeps State="printing", but it cannot
	// be the most urgent thing on screen while another one is reporting real
	// progress), then A-Z by name (case-insensitive).
	sort.Slice(printerList, func(i, j int) bool {
		pi := printerSortPriority(printerList[i])
		pj := printerSortPriority(printerList[j])
		if pi != pj {
			return pi < pj
		}
		if si, sj := printerList[i].Stale, printerList[j].Stale; si != sj {
			return !si // stale loses: the fresh card is the one to look at
		}
		return strings.ToLower(printerList[i].Name) < strings.ToLower(printerList[j].Name)
	})

	// cameras_enabled rides along so every poll re-syncs the header toggle.
	// The state is server-side and global, so two tabs must agree with each
	// other and with reality rather than each keeping a private idea of it.
	writeJSON(w, 200, map[string]any{
		"printers":         printerList,
		"cameras_enabled":  s.camerasOn(),
		"cameras_sessions": s.activeCameraSessions(),
	})
}

func (s *Server) handleGetPrinter(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	status := s.filterDismissedHMS(id, p.Status())
	writeJSON(w, 200, s.enrichStatusWithCameras(id, status))
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	if err := p.Pause(r.Context()); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	if err := p.Resume(r.Context()); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	if err := p.Cancel(r.Context()); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleSkipObject sends the firmware skip-current-object command and
// records the skip in the printer's SkipTracker history. Expects an optional
// JSON body {"name": "object_name"} (best-effort, for display only) — a
// missing or unparsable body is not an error since the firmware command
// itself carries no object identity.
func (s *Server) handleSkipObject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	if err := p.SkipObject(r.Context()); err != nil {
		writeError(w, 500, err.Error())
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	s.skipTracker.RecordSkip(id, req.Name)
	writeJSON(w, 200, map[string]any{
		"status":        "ok",
		"skipped_count": len(s.skipTracker.GetSkipped(id)),
	})
}

// handleGetSkipped returns the list of objects skipped so far this print
// session for the given printer.
func (s *Server) handleGetSkipped(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.getPrinter(id); !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	objects := s.skipTracker.GetSkipped(id)
	writeJSON(w, 200, map[string]any{
		"objects": objects,
		"count":   len(objects),
	})
}

// --- P1S Control Handlers ---

// handleSetBedTemp sets the bed heater target temperature.
// Expects JSON body: {"temp": 60}
func (s *Server) handleSetBedTemp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	var req struct {
		Temp int `json:"temp"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if err := p.SetBedTemp(r.Context(), req.Temp); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleSetNozzleTemp sets the nozzle target temperature.
// Expects JSON body: {"temp": 210}
func (s *Server) handleSetNozzleTemp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	var req struct {
		Temp int `json:"temp"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if err := p.SetNozzleTemp(r.Context(), req.Temp); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleSetChamberTemp sets the chamber heater target temperature.
// Expects JSON body: {"temp": 35}
func (s *Server) handleSetChamberTemp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	var req struct {
		Temp int `json:"temp"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if err := p.SetChamberTemp(r.Context(), req.Temp); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleSetLight turns the chamber light on or off.
// Expects JSON body: {"on": true}
func (s *Server) handleSetLight(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	var req struct {
		On bool `json:"on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if err := p.SetLight(r.Context(), req.On); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// --- Movement / Homing Handlers ---
//
// These are the first command handlers in this app with real backend-side
// safety gating (rejecting the request outright when the printer isn't
// idle/online), rather than relying solely on the frontend disabling the
// button — see requireMovementSafe's doc comment. This matters here because,
// unlike pause/resume/temp/light, jog/home move real hardware and a stray
// request while a print is running risks crashing the toolhead into the
// print. K-092 (backlog) tracks retrofitting the same gating onto the
// existing (currently ungated) command handlers.

const (
	// jogMaxDeltaMM is the maximum absolute distance (mm) allowed on any
	// single axis in one jog request. 100mm is a conservative cap chosen to
	// be safely within the smallest build volume across supported printer
	// models, regardless of which printer the request targets — it's a
	// blunt, model-agnostic safety limit, not a precise per-printer bound.
	jogMaxDeltaMM = 100.0

	// jogDefaultSpeedMMPerMin is used when the request omits "speed".
	jogDefaultSpeedMMPerMin = 1500

	// jogMaxSpeedMMPerMin is the maximum feedrate (mm/min) accepted for a jog
	// request.
	jogMaxSpeedMMPerMin = 6000
)

// movementSafeStates is the set of printer states in which a toolhead move or
// a homing sequence is physically safe to run. See requireMovementSafe.
var movementSafeStates = map[string]bool{
	// Nothing running, printer parked at origin.
	"idle": true,
	// A print has finished: the toolhead has already parked and nothing is
	// running, so this is physically the same situation as "idle" — the
	// only difference is that the firmware hasn't reported a plain IDLE
	// yet. Bambu's P1-series delta reports routinely omit gcode_state
	// entirely, which leaves State latched at "complete" for as long as
	// the printer sits between prints (see the complete->idle latch in
	// internal/printers/bambu/client.go). Treating "complete" as unsafe
	// therefore locked the jog pad and Home All out indefinitely on any
	// P1S that had printed at least once.
	"complete": true,
}

// requireMovementSafe returns an error if the printer is not in a safe state
// to accept a physical movement/homing command: it must be online and its
// State must be one of movementSafeStates. Every other known state (printing,
// paused, error, or anything unrecognized) is rejected — this errs on the
// side of the strictest interpretation given the physical risk of an
// unexpected toolhead move, rather than trying to enumerate every state
// that's "probably fine". Callers should respond with HTTP 409 Conflict when
// this returns non-nil.
//
// This is the first real backend-side state gate in this app (see the
// "Movement / Homing Handlers" section comment above) — intended as the
// precedent K-092 will extend to other command handlers.
func requireMovementSafe(status printers.PrinterStatus) error {
	if !status.Online {
		return fmt.Errorf("printer is offline")
	}
	if !movementSafeStates[status.State] {
		return fmt.Errorf("printer is not idle (state: %q)", status.State)
	}
	return nil
}

// handleHomeAll homes all axes (G28). Rejects with 409 if the printer isn't
// idle and online (see requireMovementSafe). On success, marks the printer
// as homed — Paxx firmware doesn't expose homed_axes, so we track this
// via the G28 command itself.
func (s *Server) handleHomeAll(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	if err := requireMovementSafe(p.Status()); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err := p.HomeAll(r.Context()); err != nil {
		// Paxx/Snapmaker firmware may accept the G28 HTTP request (200)
		// but return an embedded Klipper error (e.g. "Must home Z axis
		// first").  sendGCode detects this via maybeMarkUnhomed and
		// mutates status.Homed = false, but handleHomeAll still sees
		// a nil error and would mark homed = true on the next line —
		// the exact bug reported for the U1.  Detect "Must home" here
		// so we don't clobber the backend state.
		if strings.Contains(err.Error(), "Must home") {
			writeError(w, 400, err.Error())
			return
		}
		writeError(w, 500, err.Error())
		return
	}
	// Mark as homed — Paxx/Snapmaker don't expose homed_axes, so we
	// infer it from the successful G28 command. The printer will park
	// Z at ~9.9mm but is technically homed.
	homed := true
	p.SetHomed(&homed)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleJog moves the toolhead by a relative delta on each axis at an
// optional feedrate. Expects JSON body: {"x": 10, "y": 0, "z": 0, "speed": 1500}
// ("speed" is optional; defaults to jogDefaultSpeedMMPerMin).
//
// Rejects with 409 if the printer isn't idle and online (see
// requireMovementSafe). Rejects with 400 for a malformed body, non-finite
// (NaN/Inf) axis values, any axis delta whose magnitude exceeds
// jogMaxDeltaMM, or a speed outside (0, jogMaxSpeedMMPerMin] — clamping is
// deliberately NOT applied silently for out-of-range values: a rejected
// request tells the user their input was too large, whereas silent
// truncation could make them think a smaller move happened than they
// intended.
//
// The NaN/Inf check is defensive: Go's JSON decoder already rejects both the
// bare NaN/Infinity tokens and any numeric literal that would overflow
// float64 at parse time (before this handler ever sees the value), so in
// practice a non-finite value can't reach this check via a normal HTTP
// request today. It's kept anyway as a guard against any future change to
// how the request is decoded (e.g. a different decoder, or constructing the
// float from some other source) silently letting one through.
//
// A request with x=y=z=0 is accepted as a harmless no-op (e.g. a UI that
// always sends all three fields but the user only touched "speed" or
// nothing changed) rather than rejected — there's no safety reason to bounce
// it, and rejecting an effectively-harmless request purely because it does
// nothing would just be user-hostile.
func (s *Server) handleJog(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	if err := requireMovementSafe(p.Status()); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	var req struct {
		X     float64 `json:"x"`
		Y     float64 `json:"y"`
		Z     float64 `json:"z"`
		Speed *int    `json:"speed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}

	// Ordered (not a map) so validation failures are reported deterministically
	// when multiple axes are simultaneously invalid.
	axes := []struct {
		name string
		v    float64
	}{
		{"x", req.X},
		{"y", req.Y},
		{"z", req.Z},
	}
	for _, axis := range axes {
		if math.IsNaN(axis.v) || math.IsInf(axis.v, 0) {
			writeError(w, 400, fmt.Sprintf("%s must be a finite number", axis.name))
			return
		}
		if math.Abs(axis.v) > jogMaxDeltaMM {
			writeError(w, 400, fmt.Sprintf("%s exceeds max jog distance of %gmm", axis.name, jogMaxDeltaMM))
			return
		}
	}

	speed := jogDefaultSpeedMMPerMin
	if req.Speed != nil {
		speed = *req.Speed
	}
	if speed <= 0 || speed > jogMaxSpeedMMPerMin {
		writeError(w, 400, fmt.Sprintf("speed must be > 0 and <= %d mm/min", jogMaxSpeedMMPerMin))
		return
	}

	if err := p.Jog(r.Context(), req.X, req.Y, req.Z, speed); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleDismissHMS marks an HMS (Health Management System) code as dismissed
// for the given printer, suppressing it from outbound status until it clears
// and later re-fires (see HMSDismissTracker.Reconcile).
// Expects JSON body: {"code": "0300-2000-0003-0001"}
func (s *Server) handleDismissHMS(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, fmt.Sprintf("printer %q not found", id))
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if req.Code == "" {
		writeError(w, 400, "code is required")
		return
	}
	s.hmsDismissTracker.Dismiss(id, req.Code)
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// handleCameraStatus returns the health of a printer's camera stream.
// If the stream is OK, returns {"ok": true}. If there's an auth/stream
// error, returns {"ok": false, "error": "..."} so the frontend can
// show a clickable refresh action.
//
// When the stream is down but the frame cache still holds a frame, the
// response also carries "stale": true, "has_frame": true and
// "frame_age_seconds": N. That is the difference between two very different
// messages to the user: "your camera feed is gone" versus "this is the last
// frame we got, N seconds ago, and we cannot get a newer one". The frontend
// keeps showing the picture in the second case.
func (s *Server) handleCameraStatus(w http.ResponseWriter, r *http.Request) {
	if !s.camerasOn() {
		// Distinct from "no camera": the UI must not render a failure notice
		// for a stream this instance was told never to open.
		writeJSON(w, 200, map[string]any{
			"ok": false, "disabled": true,
			"error": "cameras are disabled in this instance (DISABLE_CAMERAS)",
		})
		return
	}

	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, "printer not found")
		return
	}

	streams := p.CameraStreams()
	if len(streams) == 0 {
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}

	for _, cs := range streams {
		if cs.Type == "touchscreen" || cs.Type == "external" {
			continue
		}
		status, errMsg := s.cameraStreamStatus(cs.URL)
		if status {
			continue
		}
		resp := map[string]any{
			"ok":    false,
			"error": errMsg,
		}
		if age, hasFrame := s.cameraFrames.Age(camera.FrameCacheKey(cs.URL)); hasFrame {
			resp["stale"] = true
			resp["has_frame"] = true
			resp["frame_age_seconds"] = int(age.Seconds())
		}
		writeJSON(w, 200, resp)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// cameraStreamStatus checks whether a single camera stream URL is healthy.
// Returns (true, "") on success or (false, errorMessage) on failure.
func (s *Server) cameraStreamStatus(rawURL string) (bool, string) {
	if rawURL == "" {
		return false, "camera URL is not configured"
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return false, fmt.Sprintf("invalid camera URL: %v", err)
	}

	switch parsedURL.Scheme {
	case "rtsps":
		if s.rtspMgr == nil {
			return false, "go2rtc camera service is not available"
		}
		streamKey := camera.RTSPStreamKey(parsedURL)
		if !s.rtspMgr.IsRunning(streamKey) {
			return false, "camera service not started — click Refresh to start"
		}
		if !s.rtspMgr.Healthy(streamKey) {
			return false, "camera service is unresponsive — click Refresh to restart"
		}
		if lastErr := s.rtspMgr.LastError(streamKey); lastErr != nil {
			return false, lastErr.Error()
		}
		return true, ""

	case "bambus":
		if s.cameraMgr == nil {
			return false, "camera service is not available"
		}
		host := parsedURL.Hostname()
		portStr := parsedURL.Port()
		if portStr == "" {
			portStr = "6000"
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return false, fmt.Sprintf("invalid camera port: %s", portStr)
		}
		accessCode := parsedURL.Query().Get("token")
		if accessCode == "" {
			return false, "camera access code is not configured"
		}
		buffer := s.cameraMgr.GetBuffer(host, port, accessCode)
		if buffer == nil {
			return false, "camera buffer not available — click Refresh to restart"
		}
		if buffer.Latest() == nil {
			return false, "camera stream not active — check printer power/LAN mode"
		}
		return true, ""

	case "http", "https":
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Get(rawURL)
		if err != nil {
			return false, fmt.Sprintf("camera stream unreachable: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return false, fmt.Sprintf("camera returned HTTP %d", resp.StatusCode)
		}
		return true, ""

	default:
		return false, fmt.Sprintf("unsupported camera protocol: %s", parsedURL.Scheme)
	}
}

// handleCameraReconnect restarts the go2rtc instance (or clears the error
// state) for a printer's camera stream, giving the user a "refresh" action
// when auth/stream errors have been detected.
func (s *Server) handleCameraReconnect(w http.ResponseWriter, r *http.Request) {
	if !s.camerasOn() {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "disabled": true,
			"error": "cameras are disabled in this instance (DISABLE_CAMERAS)",
		})
		return
	}

	id := r.PathValue("id")
	p, ok := s.getPrinter(id)
	if !ok {
		writeError(w, 404, "printer not found")
		return
	}

	streams := p.CameraStreams()
	if len(streams) == 0 {
		writeJSON(w, 200, map[string]any{
			"status":  "ok",
			"message": "no camera streams to reconnect",
		})
		return
	}

	reconnected := 0
	for _, cs := range streams {
		if cs.Type == "touchscreen" || cs.Type == "external" {
			continue
		}
		if s.reconnectCameraStream(cs.URL) {
			reconnected++
		}
	}

	writeJSON(w, 200, map[string]any{
		"status":       "ok",
		"reconnected":  reconnected,
		"message":     fmt.Sprintf("reconnected %d camera stream(s)", reconnected),
	})
}

// reconnectCameraStream stops and clears the error state for a single
// camera stream URL. The go2rtc instance will be restarted lazily on the
// next frame request.
func (s *Server) reconnectCameraStream(rawURL string) bool {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	// A manual refresh means "try the camera right now", so drop the backoff
	// the frame endpoint put on it after the last failure. Without this the
	// Refresh button would appear to do nothing for a few seconds.
	s.cameraFrames.ClearFailure(camera.FrameCacheKey(rawURL))
	if parsedURL.Scheme != "rtsps" {
		return true
	}
	if s.rtspMgr == nil {
		return false
	}
	streamKey := camera.RTSPStreamKey(parsedURL)
	s.rtspMgr.Stop(streamKey)
	return true
}
