package server

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/chrisjohnson/printer-dashboard/internal/config"
	"github.com/chrisjohnson/printer-dashboard/internal/printers/bambu"
)

// ---------------------------------------------------------------------------
// Handlers — Bambu Lab Cloud (email/password + 2FA)
// ---------------------------------------------------------------------------

// handleOnboardingStart shows the printer type selection page.
func (s *Server) handleOnboardingStart(w http.ResponseWriter, r *http.Request) {
	renderTemplate(w, onboardingStartTemplate, nil)
}

// handleOnboardingBambuLoginPage shows the email/password login form.
func (s *Server) handleOnboardingBambuLoginPage(w http.ResponseWriter, r *http.Request) {
	// Clear any previous onboarding state
	s.onboardingMu.Lock()
	s.onboardingEmail = ""
	s.onboardingToken = ""
	s.onboardingUserID = ""
	s.onboardingDevices = nil
	s.onboardingCloud = nil
	s.onboardingMu.Unlock()

	renderTemplate(w, bambuLoginTemplate, map[string]any{
		"LoginURL": "/onboarding/bambu/login",
	})
}

// handleOnboardingBambuLogin processes the email/password login form.
// If 2FA is required, sends the verification code and redirects to the code page.
// If no 2FA, completes login and redirects to device selection.
func (s *Server) handleOnboardingBambuLogin(w http.ResponseWriter, r *http.Request) {
	email := r.FormValue("email")
	password := r.FormValue("password")
	if email == "" || password == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Email and password are required"})
		return
	}

	// Create a fresh cloud client for this login attempt
	region := "global"
	if s.cfg.BambuAccount != nil && s.cfg.BambuAccount.Region != "" {
		region = s.cfg.BambuAccount.Region
	}
	cloud := bambu.NewBambuCloudClient(region)

	// Try step 1: initial login
	lr, err := cloud.LoginStep1(email, password)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": fmt.Sprintf("Login failed: %v", err)})
		return
	}

	if lr.LoginType == "verifyCode" {
		// 2FA required — send code and show code entry page
		if err := cloud.SendVerificationCode(email); err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": fmt.Sprintf("Failed to send verification code: %v", err)})
			return
		}

		s.onboardingMu.Lock()
		s.onboardingEmail = email
		s.onboardingCloud = cloud
		s.onboardingMu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{
			"success":  true,
			"needCode": true,
			"redirect": "/onboarding/bambu/code",
		})
		return
	}

	// No 2FA needed — login is complete
	s.onboardingMu.Lock()
	s.onboardingToken = cloud.Token()
	s.onboardingUserID = cloud.UserID()
	s.onboardingDevices, _ = cloud.GetDevices()
	s.onboardingCloud = nil
	s.onboardingEmail = ""
	s.onboardingMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"redirect": "/onboarding/bambu/select",
	})
}

// handleOnboardingBambuCodePage shows the 2FA verification code form.
func (s *Server) handleOnboardingBambuCodePage(w http.ResponseWriter, r *http.Request) {
	s.onboardingMu.Lock()
	email := s.onboardingEmail
	s.onboardingMu.Unlock()

	if email == "" {
		http.Redirect(w, r, "/onboarding/bambu", http.StatusFound)
		return
	}

	renderTemplate(w, bambuCodeTemplate, map[string]any{
		"Email":    email,
		"CodeURL":  "/onboarding/bambu/code",
		"LoginURL": "/onboarding/bambu",
	})
}

// handleOnboardingBambuCodeSubmit processes the 2FA verification code.
func (s *Server) handleOnboardingBambuCodeSubmit(w http.ResponseWriter, r *http.Request) {
	code := r.FormValue("code")
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Verification code is required"})
		return
	}

	s.onboardingMu.Lock()
	email := s.onboardingEmail
	cloud := s.onboardingCloud
	s.onboardingMu.Unlock()

	if email == "" || cloud == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "No login in progress — start over"})
		return
	}

	// Complete login with verification code
	if err := cloud.LoginStep2(email, code); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": fmt.Sprintf("Verification failed: %v", err)})
		return
	}

	// Fetch devices
	devices, err := cloud.GetDevices()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": fmt.Sprintf("Failed to fetch devices: %v", err)})
		return
	}

	s.onboardingMu.Lock()
	s.onboardingToken = cloud.Token()
	s.onboardingUserID = cloud.UserID()
	s.onboardingDevices = devices
	s.onboardingCloud = nil // done with the partial client
	s.onboardingMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"redirect": "/onboarding/bambu/select",
	})
}

// handleOnboardingBambuSelect shows the device selection page.
func (s *Server) handleOnboardingBambuSelect(w http.ResponseWriter, r *http.Request) {
	s.onboardingMu.Lock()
	token := s.onboardingToken
	devices := s.onboardingDevices
	userID := s.onboardingUserID
	s.onboardingMu.Unlock()

	if token == "" || devices == nil {
		http.Redirect(w, r, "/onboarding/bambu", http.StatusFound)
		return
	}

	renderTemplate(w, onboardingSelectTemplate, map[string]any{
		"UserID":     userID,
		"Devices":    devices,
		"HasDevices": len(devices) > 0,
	})
}

// handleOnboardingBambuSave saves the config and reloads printers.
func (s *Server) handleOnboardingBambuSave(w http.ResponseWriter, r *http.Request) {
	s.onboardingMu.Lock()
	token := s.onboardingToken
	userID := s.onboardingUserID
	devices := s.onboardingDevices
	s.onboardingMu.Unlock()

	if token == "" || userID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "No token — restart onboarding"})
		return
	}

	// Parse which devices the user selected
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		return
	}
	selectedIDs := r.Form["device_ids"]
	if len(selectedIDs) == 0 {
		// If none explicitly selected, add all
		for _, d := range devices {
			selectedIDs = append(selectedIDs, d.DevID)
		}
	}

	// Map selected device IDs to DeviceInfo
	selectedMap := make(map[string]bambu.DeviceInfo)
	for _, d := range devices {
		selectedMap[d.DevID] = d
	}

	// Build printer entries (append to existing, don't replace)
	existingPrinters := s.cfg.Printers
	if existingPrinters == nil {
		existingPrinters = make([]config.PrinterDef, 0)
	}
	newPrinters := make([]config.PrinterDef, 0)
	for _, id := range selectedIDs {
		dev, ok := selectedMap[id]
		if !ok {
			continue
		}
		// Check if this printer is already configured
		alreadyExists := false
		for _, p := range existingPrinters {
			if p.Serial == dev.DevID {
				alreadyExists = true
				break
			}
		}
		if alreadyExists {
			continue
		}

		// Use the full serial as the printer ID to guarantee uniqueness.
		// Serial numbers are unique identifiers for Bambu devices.
		id := strings.ToLower(dev.DevID)

		newPrinters = append(newPrinters, config.PrinterDef{
			ID:     id,
			Name:   dev.Name,
			Type:   "bambu",
			Serial: dev.DevID,
			Model:  dev.DevModelName, // persist model (e.g. "H2S", "P1S") for camera routing
			// Host and AccessCode are optional — user can add later for camera
		})
	}

	// Merge new printers with existing
	allPrinters := append(existingPrinters, newPrinters...)

	// Update config — but commit nothing until the file write actually lands.
	region := "global"
	if s.cfg.BambuAccount != nil && s.cfg.BambuAccount.Region != "" {
		region = s.cfg.BambuAccount.Region
	}
	prevAccount, prevPrinters := s.cfg.BambuAccount, s.cfg.Printers
	s.cfg.BambuAccount = &config.BambuAccount{
		Token:  token,
		UserID: userID,
		Region: region,
	}
	s.cfg.Printers = allPrinters

	// Write the config file before the token is persisted anywhere.
	//
	// The order used to be the reverse: the token went to disk and the in-memory
	// config was replaced, and only then was the config file written. When that
	// write failed — which it does whenever the bind-mounted config.yaml is not
	// writable by the container's user — the running server was already holding
	// the new credentials while the file on disk still held the dead ones, and
	// the fresh token had gone to a path startup only consults when the config
	// carries no token at all. The wizard showed a red error, the user
	// restarted, and the dashboard was silently back on the expired sign-in it
	// had just been told to repair, with no trace of the login that had worked.
	// So: roll the in-memory change back on failure, and only mirror the token
	// to disk once the config is genuinely committed.
	if err := s.cfg.Save(); err != nil {
		s.cfg.BambuAccount, s.cfg.Printers = prevAccount, prevPrinters
		log.Printf("ERROR saving config: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   fmt.Sprintf("Failed to save config: %v", err),
		})
		return
	}

	// Config is committed; now mirror the token to disk for restarts.
	cloud := bambu.NewBambuCloudClient(region)
	cloud.SetTokenFromLogin(token, userID, region)
	tokenPath := bambu.DefaultTokenPath("") // generic path for token-based accounts
	if s.cfg.BambuAccount != nil && s.cfg.BambuAccount.Email != "" {
		tokenPath = bambu.DefaultTokenPath(s.cfg.BambuAccount.Email)
	}
	cloud.SetTokenFile(tokenPath)
	if err := cloud.SaveToken(); err != nil {
		log.Printf("WARNING: failed to save token to disk: %v", err)
	}

	log.Printf("Config saved with %d new printer(s).", len(newPrinters))

	// Clear onboarding state
	s.onboardingMu.Lock()
	s.onboardingEmail = ""
	s.onboardingToken = ""
	s.onboardingUserID = ""
	s.onboardingDevices = nil
	s.onboardingCloud = nil
	s.onboardingMu.Unlock()

	// Reload config and reconnect printers
	if err := s.reloadConfig(); err != nil {
		log.Printf("ERROR reloading config: %v", err)
		writeJSON(w, http.StatusOK, map[string]any{
			"success":        true,
			"warning":        fmt.Sprintf("Config saved but reload failed: %v. Please restart the server.", err),
			"redirect":       "/",
			"printers_added": len(newPrinters),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":        true,
		"redirect":       "/",
		"printers_added": len(newPrinters),
	})
}

// ---------------------------------------------------------------------------
// Handlers — Snapmaker (local Paxx firmware)
// ---------------------------------------------------------------------------

// handleOnboardingSnapmakerPage shows the manual entry form for Snapmaker U1.
func (s *Server) handleOnboardingSnapmakerPage(w http.ResponseWriter, r *http.Request) {
	renderTemplate(w, snapmakerFormTemplate, nil)
}

// handleOnboardingSnapmakerSave saves a Snapmaker printer config.
func (s *Server) handleOnboardingSnapmakerSave(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	host := strings.TrimSpace(r.FormValue("host"))
	portStr := strings.TrimSpace(r.FormValue("port"))
	accessCode := strings.TrimSpace(r.FormValue("access_code"))

	if name == "" || host == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Name and host are required"})
		return
	}

	port := 80 // default when not specified
	if portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"success": false,
				"error":   fmt.Sprintf("Invalid port %q: must be a number between 1 and 65535", portStr),
			})
			return
		}
		port = p
	}

	// Generate a short ID from the name
	shortID := strings.ToLower(name)
	shortID = strings.ReplaceAll(shortID, " ", "-")
	if len(shortID) > 16 {
		shortID = shortID[:16]
	}

	existingPrinters := s.cfg.Printers
	if existingPrinters == nil {
		existingPrinters = make([]config.PrinterDef, 0)
	}

	newPrinter := config.PrinterDef{
		ID:         shortID,
		Name:       name,
		Type:       "snapmaker",
		Host:       host,
		Port:       port,
		AccessCode: accessCode,
	}

	prevPrinters := s.cfg.Printers
	s.cfg.Printers = append(existingPrinters, newPrinter)

	if err := s.cfg.Save(); err != nil {
		// Same rollback as the Bambu path: a failed write must not leave the
		// running server holding a printer the config file never got, or the
		// dashboard shows a printer that vanishes on the next restart.
		s.cfg.Printers = prevPrinters
		log.Printf("ERROR saving config: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   fmt.Sprintf("Failed to save config: %v", err),
		})
		return
	}

	// Reload config and reconnect printers
	if err := s.reloadConfig(); err != nil {
		log.Printf("ERROR reloading config: %v", err)
		writeJSON(w, http.StatusOK, map[string]any{
			"success":  true,
			"warning":  fmt.Sprintf("Config saved but reload failed: %v. Please restart the server.", err),
			"redirect": "/",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"redirect": "/",
	})
}

// ---------------------------------------------------------------------------
// Templates
// ---------------------------------------------------------------------------

// indexOnboardingTemplate is shown when no printers are configured.
const indexOnboardingTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Printer Dashboard</title>
<style>
  :root {
    --bg-page: #f5f5f7;
    --bg-card: #ffffff;
    --text: #1d1d1f;
    --text-muted: #6e6e73;
    --text-subtle: #8a8a8e;
    --accent: #3b82f6;
    --accent-hover: #2f6fd6;
    --border-subtle: #e5e5ea;
    --shadow-card: 0 1px 3px rgba(0,0,0,.06), 0 1px 2px rgba(0,0,0,.04);
    --radius-control: 8px;
    --radius-card: 12px;
    --radius-pill: 999px;
    --tag-success-bg: #dcfce7;
    --tag-success-text: #15803d;
    --tag-warning-bg: #fef3c7;
    --tag-warning-text: #92400e;
    --tag-error-bg: #fee2e2;
    --tag-error-text: #b91c1c;
    --tag-info-bg: #dbeafe;
    --tag-info-text: #1e40af;
    --tag-neutral-bg: #f1f3f5;
    --tag-neutral-text: #4b5563;
    --tag-neutral-text-secondary: #6b7280;
  }
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body {
    font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
    background: var(--bg-page); color: var(--text); padding: 24px;
    display: flex; justify-content: center; align-items: center; min-height: 100vh;
  }
  .onboarding {
    text-align: center; max-width: 520px;
  }
  h1 { font-size: 1.5rem; font-weight: 700; margin-bottom: 8px; color: var(--text); display: inline-flex; align-items: center; gap: 10px; }
  h1 svg { width: 28px; height: 28px; flex-shrink: 0; color: var(--accent); }
  p { color: var(--text-muted); margin-bottom: 24px; font-size: 1.125rem; }
  .btn {
    display: inline-block; padding: 14px 32px; border-radius: var(--radius-control);
    font-size: 1rem; font-weight: 600; cursor: pointer;
    text-decoration: none; border: none;
    background: var(--accent); color: #fff;
  }
  .btn:hover { background: var(--accent-hover); }
  .step-list { text-align: left; margin: 24px 0; color: var(--text-muted); font-size: 0.875rem; }
  .step-list li { margin: 8px 0; }
</style>
</head>
<body>
<div class="onboarding">
  <h1><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M6 9V2h12v7"/><path d="M6 18H4a2 2 0 0 1-2-2v-5a2 2 0 0 1 2-2h16a2 2 0 0 1 2 2v5a2 2 0 0 1-2 2h-2"/><rect x="6" y="14" width="12" height="8" rx="1"/></svg>Printer Dashboard</h1>
  <p>No printers configured yet. Let's set one up.</p>
  <a href="/onboarding" class="btn">+ Add Your First Printer</a>
</div>
</body>
</html>`

// indexDashboardTemplate is the main dashboard shown when printers are configured.
// Mobile-first responsive layout: single column on small screens, grid on desktop.
// Desktop cards show full detail (layer count, file name, all buttons).
// Mobile cards collapse to essentials (state, progress, temps, pause/cancel).
const indexDashboardTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>Printer Dashboard</title>
  <style>
    :root {
      --bg-page: #f5f5f7;
      --bg-card: #ffffff;
      --text: #1d1d1f;
      --text-muted: #6e6e73;
      --text-subtle: #8a8a8e;
      --accent: #3b82f6;
      --accent-hover: #2f6fd6;
      --border-subtle: #e5e5ea;
      --shadow-card: 0 1px 3px rgba(0,0,0,.06), 0 1px 2px rgba(0,0,0,.04);
      --radius-control: 8px;
      --radius-card: 12px;
      --radius-pill: 999px;
      /* Shared width for the target-temp inputs and the light toggle track,
         so the two control types always read as the same width even if one
         is tweaked later — see input.target / .toggle below. */
      --control-width: 5.5em;
      /* Single source of truth for the gap between notifications. Used by both
         .notice-popover-inner (banner -> first row) and .hms-list (row -> row),
         so the rhythm through the list cannot drift between severities or
         between the two container levels. */
      --notice-gap: 10px;
      --danger: #dc2626;
      --danger-hover: #b91c1c;
      /* Heat-source icon tints (by type) — warm bed, sky nozzle, cool chamber */
      --temp-bed: #f97316;
      --temp-nozzle: #3b82f6;
      --temp-chamber: #14b8a6;
      --tag-success-bg: #dcfce7;
      --tag-success-text: #15803d;
      --tag-warning-bg: #fef3c7;
      --tag-warning-text: #92400e;
      --tag-error-bg: #fee2e2;
      --tag-error-text: #b91c1c;
      --tag-info-bg: #dbeafe;
      --tag-info-text: #1e40af;
      --tag-neutral-bg: #f1f3f5;
      --tag-neutral-text: #4b5563;
      --tag-neutral-text-secondary: #6b7280;
    }
    * { box-sizing: border-box; margin: 0; padding: 0; }
    body {
      font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
      background: var(--bg-page); color: var(--text); padding: 16px;
    }
    h1 { font-size: 1.375rem; font-weight: 700; margin-bottom: 16px; color: var(--text); display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
    h1 .count { color: var(--text-subtle); font-size: 0.8125rem; font-weight: 500; }
    .header-actions { margin-left: auto; display: flex; gap: 8px; }

    /* Printer grid — mobile first: single column.
       Cards deliberately keep the grid default align-items:stretch so every
       cell in a row is exactly as tall as the tallest one: this is meant to
       scale to a large fleet, where ragged heights make the grid unreadable and
       every printer's controls stop lining up. Moving the notices into the bell
       popover is what makes this tolerable — a printer reporting a dozen HMS
       entries no longer changes its own height, let alone the whole row's, so
       the leftover slack on a quiet card just trails below its content instead
       of opening a hole mid-card. */
    .printers { display: grid; grid-template-columns: 1fr; gap: 12px; }

    /* Card — compact on mobile, expands on desktop */
    .card {
      background: var(--bg-card); background-clip: padding-box;
      position: relative; /* containing block for .notice-popover */
      border-radius: var(--radius-card); padding: 12px;
      box-shadow: 0 0 0 1px rgba(0,0,0,.06), var(--shadow-card);
      display: flex; flex-direction: column; gap: 8px;
    }
    /* Everything below the always-visible summary (title, status badge, progress
       bar, camera, transport controls): temps, the job caption, AMS, and
       movement. This is the single node the compact zoom level hides, so the two
       levels differ by exactly one display toggle rather than a pile of
       per-section rules. Notices are deliberately NOT here — they live in the
       header bell's popover so they are reachable at either zoom level. */
    .card-detail {
      display: flex; flex-direction: column; gap: 8px;
      flex: 1 1 auto; min-height: 0;
    }
    body.compact .card-detail { display: none; }
    .card-header {
      display: flex; align-items: center; gap: 8px; flex-wrap: wrap;
    }
    .card-header h2 { font-size: 1rem; font-weight: 700; letter-spacing: -0.01em; }
    .tag {
      display: inline-block; padding: 2px 8px; border-radius: 6px;
      font-size: 0.6875rem; font-weight: 700; text-transform: uppercase;
      letter-spacing: 0.04em;
    }
    .tag.printing { background: var(--tag-success-bg); color: var(--tag-success-text); }
    .tag.paused { background: var(--tag-warning-bg); color: var(--tag-warning-text); }
    .tag.idle { background: var(--tag-neutral-bg); color: var(--tag-neutral-text); }
    .tag.error { background: var(--tag-error-bg); color: var(--tag-error-text); }
    .tag.complete { background: var(--tag-success-bg); color: var(--tag-success-text); }
    .tag.unknown { background: var(--tag-neutral-bg); color: var(--tag-neutral-text); }
    .tag.offline { background: var(--tag-neutral-bg); color: var(--tag-neutral-text-secondary); }

    .card-online { font-size: 0.6875rem; color: var(--text-subtle); margin-left: auto; display: inline-flex; align-items: center; gap: 4px; }
    .card-online.yes { color: var(--tag-success-text); }
    .card-online svg { width: 13px; height: 13px; flex-shrink: 0; }

    /* Notification chip — a bell plus an unread count in the card header,
       YouTube-style. The header is the one region that survives the compact zoom
       level, so without this "this printer has things you haven't read" is
       invisible exactly in the mode used to scan a whole fleet: the status badge
       says ERROR but says nothing about how many entries, and HMS warnings on an
       otherwise-idle printer vanish entirely. Red when anything fatal is present,
       amber when it is warnings only. Always rendered and toggled to
       display:none when empty, so renderCard()/updateCard() agree on shape. */
    .notice-chip {
      display: inline-flex; align-items: center; gap: 4px; flex-shrink: 0;
      border: none; border-radius: var(--radius-pill); cursor: pointer;
      padding: 2px 8px 2px 6px; font: inherit; font-size: 0.6875rem;
      font-weight: 700; line-height: 1.5; font-variant-numeric: tabular-nums;
      background: var(--tag-warning-bg); color: var(--tag-warning-text);
    }
    .notice-chip.has-error { background: var(--tag-error-bg); color: var(--tag-error-text); }
    .notice-chip svg { width: 13px; height: 13px; flex-shrink: 0; }
    .notice-chip:hover { filter: saturate(1.3) brightness(0.96); }
    /* A fatal error shakes the bell repeatedly. A count chip is too quiet for
       the one thing you must not miss, and unlike auto-opening a popover this
       never covers up the card or steals scroll position — it just keeps
       re-asking for attention until it is dealt with.
       A short swing followed by a long pause, rather than a constant wobble:
       the eye re-registers each burst, and a continuous animation is noise.
       transform-origin is the top of the bell so it swings from its mount. */
    .notice-chip.shake { animation: bell-shake 2.8s ease-in-out infinite; transform-origin: 50% 3px; }
    @keyframes bell-shake {
      0%, 22%, 100% { transform: rotate(0deg); }
      4%  { transform: rotate(15deg); }
      8%  { transform: rotate(-13deg); }
      12% { transform: rotate(10deg); }
      16% { transform: rotate(-6deg); }
      20% { transform: rotate(2deg); }
    }
    /* Vestibular safety: the shake is decorative emphasis, so drop it entirely
       rather than toning it down. The chip stays red and keeps its count. */
    @media (prefers-reduced-motion: reduce) {
      .notice-chip.shake { animation: none; }
    }

    .error-banner {
      background: var(--tag-error-bg); color: var(--tag-error-text);
      padding: 8px 12px; border-radius: var(--radius-control);
      font-size: 0.8125rem; line-height: 1.4;
      word-break: break-word;
    }

    /* Out-of-sync styling: the dashboard lost the printer and is showing the
       last state it actually received, not a live one. Amber, not red — the
       printer is not reporting a fault, we have simply gone blind to it, and
       every reading still on the card is the real thing from the last time we
       could see it. The connection dot carries it (amber, filled, no label —
       hover it for the detail), the notice popover spells it out, and a camera
       serving its cached last frame uses the same language (see
       .cam-error.stale). */
    .card-online.stale { color: var(--tag-warning-text); }
    .stale-banner {
      background: var(--tag-warning-bg); color: var(--tag-warning-text);
      padding: 8px 12px; border-radius: var(--radius-control);
      font-size: 0.8125rem; line-height: 1.4;
      word-break: break-word;
    }

    /* Expired cloud sign-in. Red, not amber, and deliberately not sharing the
       .stale-banner box: an outage is somebody else's bad day and clears
       itself, whereas this one sits broken until a human signs in again. Same
       geometry as the banners above so the popover stays evenly spaced; the
       palette and the link are the difference — the link is the fix, not
       another description of the problem. */
    .auth-banner {
      background: var(--tag-error-bg); color: var(--tag-error-text);
      padding: 8px 12px; border-radius: var(--radius-control);
      font-size: 0.8125rem; line-height: 1.4;
      word-break: break-word;
    }
    .auth-banner .auth-fix {
      color: inherit; font-weight: 600; white-space: nowrap;
      text-decoration: underline; text-underline-offset: 2px;
    }
    .auth-banner .auth-fix:hover { text-decoration: none; }
    /* The header dot carries the same distinction at fleet scale: amber means
       "we went blind", red means "we were locked out". */
    .card-online.auth { color: var(--tag-error-text); }

    /* Which transport is actually carrying this printer. On a mixed fleet —
       some units local, some cloud, toggles changing under you — this is the
       first thing you need, and without it "why is that one updating and this
       one not" has no answer on screen. Deliberately quiet: it is context, not
       an alert. */
    .transport-badge {
      font-size: 0.625rem; font-weight: 700; letter-spacing: 0.04em;
      text-transform: uppercase; padding: 2px 6px; border-radius: var(--radius-pill);
      background: var(--tag-neutral-bg); color: var(--tag-neutral-text-secondary);
    }
    .transport-badge.lan { background: var(--tag-success-bg); color: var(--tag-success-text); }

    /* The transport badge belongs with the status dot, not with the state tag:
       the tag says what the printer is DOING (printing, idle, error) while the
       dot and badge together say how the dashboard is REACHING it. Grouping
       them keeps that distinction readable at a glance. The group carries the
       auto margin so it works whether or not a transport is reported — a
       Snapmaker has only one path and shows no badge. */
    .card-status-group {
      margin-left: auto; display: inline-flex;
      align-items: center; gap: 8px;
    }
    .card-status-group .card-online { margin-left: 0; }

    /* Cloud credentials are dead but the printer is live over LAN. Blue, not
       red or amber: nothing is broken and nothing is frozen, one capability
       (reaching this printer from off-network) is gone until someone signs in.
       Using it rather than escalating the outage banner is the whole point. */
    .cloud-banner {
      background: var(--tag-info-bg); color: var(--tag-info-text);
      padding: 8px 12px; border-radius: var(--radius-control);
      font-size: 0.8125rem; line-height: 1.4;
      word-break: break-word;
    }
    .cloud-banner .auth-fix {
      color: inherit; font-weight: 600; white-space: nowrap;
      text-decoration: underline; text-underline-offset: 2px;
    }

    /* HMS (Health Management System) rows — one per hms_errors/hms_warnings
       entry, replacing the old single-string warning-banner (see K-075).
       .hms-list is the always-in-DOM container (mirrors .error-banner's
       hidden-via-display:none-rather-than-omitted pattern) so renderCard()
       and updateCard() agree on shape. Each .hms-row is styled by severity
       using the same tag error and warning variables as .tag.error /
       .tag.paused, so HMS severity coloring matches the rest of the card. */
    .hms-list {
      /* Uses the same --notice-gap as .notice-popover-inner so the spacing
         between two adjacent HMS rows is provably identical to the spacing
         between the error banner and the first row — one shared value rather
         than two that happen to match. Even spacing regardless of severity is
         the point: at 8px two rows sharing one severity colour read as a single
         merged shape, because the gap is the only thing separating two otherwise
         identical rounded backgrounds. */
      display: flex; flex-direction: column; gap: var(--notice-gap);
    }
    .hms-row {
      display: flex; align-items: center; justify-content: space-between;
      gap: 8px; padding: 8px 12px; border-radius: var(--radius-control);
      font-size: 0.8125rem; line-height: 1.4;
    }
    .hms-row .hms-text { word-break: break-word; }
    .hms-row.hms-error {
      background: var(--tag-error-bg); color: var(--tag-error-text);
    }
    .hms-row.hms-warning {
      background: var(--tag-warning-bg); color: var(--tag-warning-text);
    }
    .hms-row .hms-dismiss {
      /* Sized as a touch target, not a text link: this is the control you reach
         for on a phone while standing at the printer, so it clears the ~44px
         minimum and drops the 0.75 opacity that made it easy to miss against a
         coloured row. Given a visible border so its bounds are legible rather
         than implied by a hover state that never fires on touch. */
      flex-shrink: 0; cursor: pointer;
      display: inline-flex; align-items: center; justify-content: center;
      min-width: 44px; min-height: 44px; padding: 8px 14px;
      border: 1px solid currentColor; background: rgba(255,255,255,.55);
      color: inherit; font: inherit; font-size: 0.9375rem; font-weight: 700;
      border-radius: var(--radius-control);
    }
    .hms-row .hms-dismiss:hover { background: rgba(255,255,255,.9); }
    /* The HMS code is a diagnostic identifier, not the actionable part of the
       row — dim it and keep it on one line so the human-readable message stays
       what you scan first, and a long code never breaks mid-token. */
    .hms-row .hms-code { opacity: 0.6; font-size: 0.92em; white-space: nowrap; }
    /* The one honest sentence about what Dismiss does, rendered under the rows
       whenever there is a dismissible row to explain. Deliberately not a banner:
       it is context, not a fault, so it takes no severity colour and no bell
       count. It lives inside .hms-list rather than beside it so renderCard() and
       updateCard() — which replaces that container's innerHTML wholesale — can
       never disagree about whether it is present (the K-053 drift class). */
    .hms-note {
      padding: 2px 2px 0; font-size: 0.75rem; line-height: 1.35;
      opacity: 0.62; text-align: left;
    }

    /* Notice popover — the dropdown the header bell opens, holding the error
       banner and every HMS row. Notices used to sit inline in the card body;
       moving them here keeps the card itself to a stable, scannable shape no
       matter how many entries a printer reports, and gives one obvious place to
       read and dismiss them from either zoom level.
       Positioned by JS (top/left/right/max-height) rather than in CSS because
       both its offset and its height limit are relative to the card's own box,
       which flex layout decides at runtime. max-height is set to exactly the
       distance from just under the header down to the card's bottom padding
       edge, so the popover grows with its content and only starts scrolling
       once it would have overflowed the cell — which is the whole point of
       anchoring it to the cell rather than the viewport. */
    .notice-popover {
      position: absolute; z-index: 30; display: none;
      background: var(--bg-card); border: 1px solid var(--border-subtle);
      border-radius: var(--radius-card); padding: 8px;
      box-shadow: 0 6px 24px rgba(0,0,0,.18), 0 2px 6px rgba(0,0,0,.10);
      overflow-y: auto; overscroll-behavior: contain; scrollbar-width: thin;
    }
    .notice-popover.open { display: block; }
    .notice-popover-inner { display: flex; flex-direction: column; gap: var(--notice-gap); }
    .notice-popover-inner > * { flex-shrink: 0; }
    .notice-popover-head {
      /* Readable at arm's length, not a fine-print caption: the previous
         0.6875rem uppercase/subtle treatment was a label, but this is the only
         heading inside a scrollable list and it needs to survive a phone screen.
         padding-bottom is the breathing room before the first notification --
         --notice-gap only spaces siblings inside .notice-popover-inner, so the
         head-to-first-row distance has to come from here. */
      display: flex; align-items: center; justify-content: space-between;
      gap: 12px; font-size: 1.0625rem; font-weight: 700;
      letter-spacing: 0.01em; color: var(--text);
      padding: 4px 2px 14px;
    }
    .notice-popover-head .notice-close {
      /* 44px tap target with a much larger glyph -- the old 1.15rem × inside a
         ~20px box was a fingernail hit on mobile. Negative margins keep the
         enlarged target from inflating the header box itself. */
      flex-shrink: 0; border: none; background: none; cursor: pointer;
      color: inherit; font: inherit; font-size: 1.9rem; font-weight: 400;
      line-height: 1;
      display: inline-flex; align-items: center; justify-content: center;
      width: 44px; height: 44px; margin: -10px -10px -10px 0;
      border-radius: var(--radius-control);
    }
    .notice-popover-head .notice-close:hover { background: rgba(0,0,0,0.07); }

    /* Progress bar — always visible */
    .progress-section { margin: 4px 0; }
    .progress-bar { background: var(--border-subtle); height: 6px; border-radius: var(--radius-pill); overflow: hidden; }
    .progress-bar .fill { background: var(--accent); height: 100%; border-radius: var(--radius-pill); }
    .progress-text { font-size: 0.8125rem; color: var(--text-muted); display: flex; justify-content: space-between; gap: 8px; margin-top: 4px; }

    /* Temperature row — compact on mobile, expanded on desktop */
    .temps {
      display: flex; flex-direction: column; gap: 4px;
      font-size: 0.75rem; color: var(--text-muted);
      padding: 4px 0;
    }
    .temps .label { color: var(--text-subtle); font-weight: 500; display: flex; align-items: center; gap: 4px; }
    .temps .val { color: var(--text); font-weight: 600; font-variant-numeric: tabular-nums; }
    /* Editable target-temp input — soft pill, faint border, accent focus ring. */
    input.target {
      width: var(--control-width); padding: 3px 8px;
      font-size: inherit; font-family: inherit; font-weight: 600;
      color: var(--accent); text-align: center;
      background: #f6f8fc; border: 1px solid var(--border-subtle);
      border-radius: var(--radius-pill); outline: none;
      font-variant-numeric: tabular-nums; -moz-appearance: textfield;
    }
    input.target:hover { border-color: #c7d2e8; }
    input.target:focus { border-color: var(--accent); box-shadow: 0 0 0 3px rgba(59,130,246,.18); background: #fff; }
    input.target::-webkit-outer-spin-button, input.target::-webkit-inner-spin-button { -webkit-appearance: none; margin: 0; }
    .temp-row { display: flex; justify-content: space-between; align-items: center; width: 100%; gap: 8px; padding: 2px 0; }
    .temps .label { gap: 7px; }
    .temp-icon { width: 24px; height: 24px; display: inline-flex; align-items: center; justify-content: center; flex-shrink: 0; line-height: 1; color: var(--text-muted); }
    .temp-icon svg { width: 24px; height: 24px; flex-shrink: 0; display: block; }
    .temp-icon.bed { color: var(--temp-bed); }
    .temp-icon.nozzle { color: var(--temp-nozzle); }
    .temp-icon.chamber { color: var(--temp-chamber); }
    .temp-values { display: flex; gap: 8px; align-items: center; }

    /* Light toggle row — styled like a temp-row but with a CSS switch that
       matches the width/pill shape of input.target above it. The on/off
       label lives on the sliding thumb itself (.thumb), not a separate
       static span, so it reads as one "pressed" state at a glance. */
    .light-row { display: flex; justify-content: space-between; align-items: center; width: 100%; gap: 8px; padding: 2px 0; }
    /* iOS-style toggle switch (pure CSS, no JS library). Track width is tied
       to --control-width (same var as input.target) so the two control
       types can never visually drift apart. */
    .toggle { position: relative; width: var(--control-width); height: 22px; display: inline-block; flex-shrink: 0; }
    .toggle input { opacity: 0; width: 0; height: 0; position: absolute; }
    /* Off state: dimmed/desaturated grey track — deliberately distinct from
       input.target's pale-blue resting look, so "off" reads as "inactive"
       rather than just "unfocused". */
    .toggle .slider {
      position: absolute; inset: 0; display: flex; align-items: center;
      background: #e3e4e8; border: 1px solid var(--border-subtle);
      border-radius: var(--radius-pill); transition: background 0.2s, border-color 0.2s;
      cursor: pointer;
    }
    .toggle .thumb {
      position: absolute; top: 2px; left: 2px;
      width: calc(50% - 2px); height: calc(100% - 4px);
      display: flex; align-items: center; justify-content: center;
      background: #fff; border-radius: var(--radius-pill);
      color: var(--text-muted); font-weight: 600; font-size: 0.75em;
      font-variant-numeric: tabular-nums; text-transform: lowercase;
      box-shadow: 0 1px 2px rgba(0,0,0,.15);
      transition: transform 0.2s, color 0.2s;
      pointer-events: none;
    }
    .toggle input:checked + .slider { background: var(--accent); border-color: var(--accent); }
    .toggle input:checked + .slider .thumb { transform: translateX(100%); color: var(--accent); }

    /* Job meta — filename and layer count sharing ONE desktop-only line.
       These used to be two separate always-rendered rows, which meant a
       printer with no job and no layer data carried two stacked blank lines
       of dead space between its controls and its notices. One line halves
       that and reads as a single tidy caption instead. The container is still
       always rendered (with a blank non-breaking space when there is nothing
       to say) so its height is reserved from first paint and a later WS
       update swapping in a real filename never changes card height. */
    .job-meta {
      display: none; font-size: 0.75rem; color: var(--text-subtle);
      white-space: nowrap; overflow: hidden; text-overflow: ellipsis;
    }
    .job-meta .meta-sep { margin: 0 6px; opacity: 0.55; }

    /* Controls — always visible but less buttons on mobile */
    .controls { display: flex; gap: 8px; flex-wrap: wrap; }
    .controls button {
      flex: 1; min-width: 0;
      background: var(--accent); color: #fff; border: 1px solid var(--accent);
      padding: 9px 14px; border-radius: var(--radius-control); cursor: pointer;
      font-size: 0.8125rem; font-weight: 700;
      display: inline-flex; align-items: center; justify-content: center; gap: 6px;
      line-height: 1;
    }
    .controls button svg { width: 18px; height: 18px; flex-shrink: 0; }
    .controls button:hover:not(:disabled) { background: var(--accent-hover); border-color: var(--accent-hover); }
    /* Disabled controls go neutral outline instead of a faded solid fill.
       On an idle printer three of the four controls are unavailable at once,
       and four pale-tinted solid buttons read as "all of these are live" —
       flattening the inactive ones to grey outlines makes the one or two
       actually actionable buttons pop without moving anything around. */
    .controls button:disabled {
      background: #f4f5f7; border-color: var(--border-subtle);
      color: var(--text-subtle); cursor: not-allowed;
    }
    .controls button.danger { background: var(--danger); border-color: var(--danger); color: #fff; }
    .controls button.danger:hover:not(:disabled) { background: var(--danger-hover); border-color: var(--danger-hover); }
    .controls button.danger:disabled { background: #f4f5f7; border-color: var(--border-subtle); color: var(--text-subtle); }
    /* Resume is hidden on mobile (rarely needed one-handed); skip needs a
       confirmation modal now (see .skip-modal below) rather than firing
       immediately, so it's safe — and useful — to show on mobile too. */
    .btn-resume { display: none; }

    /* Layer info now lives inside .job-meta above (see its comment); the
       .layer-info class is kept on its span so it stays selectable/styled
       independently if a per-part tweak is ever wanted. */

    .add-printer {
      display: inline-block; padding: 8px 16px;
      background: var(--accent); color: #fff; border-radius: var(--radius-control);
      text-decoration: none; font-size: 0.8125rem; font-weight: 600;
    }
    .add-printer:hover { background: var(--accent-hover); }

    /* Semantic-zoom switch — a sliding switch, not a button, because it is a
       two-state view setting and a switch shows which of the two you are on.
       Putting the word inside the thumb (as an earlier revision did) turned the
       thumb into a giant white lozenge that filled half the track and read as a
       text input. So the label lives outside on the left, and the track holds a
       round knob carrying the active icon with the inactive icon sitting faintly
       on the side the knob is not on. The knob is opaque, so it covers the icon
       it lands on and the JS swaps its glyph — one moving icon rather than two
       competing ones.
       Checked means compact, so the default detailed view is the resting/off
       state and "compact view" is what you switch on. */
    .zoom-switch { display: inline-flex; align-items: center; gap: 9px; }
    .zoom-switch .zs-label {
      font-size: 0.8125rem; font-weight: 600; color: var(--text-muted);
      min-width: 4.6em; text-align: right;
    }
    .zoom-toggle { position: relative; display: inline-block; flex-shrink: 0;
      width: 62px; height: 30px; }
    .zoom-toggle input { position: absolute; opacity: 0; width: 0; height: 0; }
    .zoom-toggle .slider {
      position: absolute; inset: 0; display: flex; align-items: center;
      justify-content: space-between; padding: 0 8px; box-sizing: border-box;
      background: #e3e4e8; border: 1px solid var(--border-subtle);
      border-radius: var(--radius-pill); cursor: pointer;
      transition: background 0.2s, border-color 0.2s;
    }
    .zoom-toggle .zs-ic { display: inline-flex; color: var(--text-subtle);
      transition: color 0.2s; }
    .zoom-toggle .zs-ic svg { width: 15px; height: 15px; }
    .zoom-toggle .thumb {
      position: absolute; top: 2px; left: 2px; width: 24px; height: 24px;
      display: flex; align-items: center; justify-content: center;
      background: #fff; border-radius: var(--radius-pill); color: var(--text-muted);
      box-shadow: 0 1px 3px rgba(0,0,0,.22);
      transition: transform 0.2s, color 0.2s; pointer-events: none;
    }
    .zoom-toggle .thumb svg { width: 15px; height: 15px; }
    .zoom-toggle input:checked + .slider { background: var(--accent); border-color: var(--accent); }
    .zoom-toggle input:checked + .slider .zs-ic { color: rgba(255,255,255,.8); }
    .zoom-toggle input:checked + .slider .thumb { transform: translateX(32px); color: var(--accent); }
    .zoom-toggle input:focus-visible + .slider { outline: 2px solid var(--accent); outline-offset: 2px; }
    /* Phones: the header has the title, status, bell, zoom switch and Add Printer
       all competing for one line, so the label drops and the switch keeps its
       size — the knob icon alone says which level you are on. */
    @media (max-width: 767px) {
      .zoom-switch .zs-label { display: none; }
    }

    /* ─── Desktop (>=768px) ─── */
    @media (min-width: 768px) {
      body { padding: 24px; }
      h1 { font-size: 1.5rem; }
      .printers { grid-template-columns: repeat(auto-fill, minmax(500px, 1fr)); gap: 16px; }
      .card { padding: 16px; gap: 8px; }
      .card-header h2 { font-size: 1.125rem; }
      .temps { font-size: 0.8125rem; gap: 8px 20px; }
      .job-meta { display: block; }
      .btn-resume { display: inline-block; }
      .progress-bar { height: 8px; }
    }

    /* Camera section */
    .camera-section {
      display: flex; gap: 8px; margin: 8px 0;
      overflow: hidden; align-items: stretch;
    }
    .camera-slot {
      flex: 1; position: relative; min-width: 0; min-height: 220px;
      background: #0a0a0a; border-radius: var(--radius-card); overflow: hidden;
      border: 1px solid var(--border-subtle);
      display: flex; flex-direction: column;
      visibility: hidden;
    }
    .camera-slot img {
      width: 100%; aspect-ratio: 3/2; object-fit: contain;
      display: block; background: #000; flex-shrink: 0;
    }
    .camera-slot img.touchscreen-img {
      width: 100%; object-fit: contain;
      display: block; background: #000;
    }
    .camera-nav {
      display: flex; align-items: center; justify-content: space-between;
      padding: 4px 8px; background: #f1f3f5; flex-shrink: 0;
    }
    .camera-nav button {
      background: var(--bg-card); border: 1px solid var(--border-subtle); color: var(--text-muted);
      border-radius: var(--radius-control); cursor: pointer; padding: 1px 10px;
      font-size: 1rem; line-height: 1.4;
      display: inline-flex; align-items: center; justify-content: center;
    }
    .camera-nav button svg { width: 20px; height: 20px; flex-shrink: 0; display: block; }
    .camera-nav button:hover { background: #e9ebee; border-color: #d0d0d6; }
    .camera-nav .cam-label { font-size: 0.6875rem; color: var(--text-subtle); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
    /* Single-feed printers get no prev/next — there is nothing to flip to, and
       two dead arrows made the caption read as a broken carousel control.
       renderCard() omits the buttons entirely for one stream; this just recentres
       the lone label, which .camera-nav's space-between would otherwise pin left. */
    .camera-nav.solo { justify-content: center; }
    .cam-error {
      display: flex; align-items: center; justify-content: space-between;
      gap: 8px; padding: 8px 12px; background: var(--tag-error-bg); color: var(--tag-error-text);
      font-size: 0.8125rem; line-height: 1.4; word-break: break-word;
      border-radius: var(--radius-control); margin: 4px 8px 0 8px;
    }
    .cam-error .cam-error-msg { flex: 1; }
    .cam-refresh-btn {
      background: var(--tag-error-text); color: var(--tag-error-bg);
      border: none; border-radius: var(--radius-control); cursor: pointer;
      padding: 4px 10px; font-size: 0.75rem; line-height: 1.2;
      flex-shrink: 0;
    }
    .cam-refresh-btn:hover { background: var(--tag-error-text); opacity: 0.85; }
    .cam-refresh-btn:disabled { opacity: 0.5; cursor: default; }
    .camera-placeholder {
      display: flex; align-items: center; justify-content: center;
      width: 100%; min-height: 80px;
      background: #f1f3f5; border-radius: var(--radius-card);
      border: 1px solid var(--border-subtle);
      color: var(--text-muted); font-size: 0.75rem; font-style: italic;
      padding: 16px;
    }
    .cam-error {
      display: none; align-items: center; justify-content: center;
      width: 100%; aspect-ratio: 3/2;
      background: #f1f3f5; border-radius: var(--radius-card);
      color: var(--tag-error-text); font-size: 0.8125rem;
    }
    /* Out-of-sync camera: the stream is down but the server still has a frame
       to serve, so the image stays up and the notice becomes a thin strip
       under it instead of a box replacing the whole feed. Amber, matching the
       card's out-of-sync language. */
    .cam-error.stale {
      width: auto; aspect-ratio: auto; margin: 4px 8px 0 8px;
      justify-content: space-between;
      background: var(--tag-warning-bg); color: var(--tag-warning-text);
    }
    .cam-error.stale .cam-refresh-btn {
      background: var(--tag-warning-text); color: var(--tag-warning-bg);
    }
    /* ─── Wide desktop (>=1200px) ─── */
    @media (min-width: 1200px) {
      .printers { grid-template-columns: repeat(auto-fill, minmax(600px, 1fr)); }
      .card { padding: 20px; }
      .temps { font-size: 0.875rem; gap: 8px 28px; }
    }
    .empty-message { color: var(--text-muted); padding: 20px; }
    .empty-message a { color: var(--accent); }
    .error-message { color: var(--tag-error-text); padding: 20px; }

    /* Skip-object confirmation modal */
    .skip-modal {
      position: fixed; inset: 0; z-index: 1000;
      display: flex; align-items: center; justify-content: center;
    }
    .skip-modal-overlay {
      position: absolute; inset: 0; background: rgba(0,0,0,.5);
    }
    .skip-modal-content {
      position: relative; background: var(--bg-card); border-radius: var(--radius-card);
      max-width: 400px; width: calc(100% - 32px); padding: 20px;
      box-shadow: 0 4px 24px rgba(0,0,0,.2);
    }
    .skip-modal-content h3 { margin: 0 0 8px; font-size: 1.0625rem; }
    .skip-modal-content p { margin: 0 0 12px; color: var(--text-muted); font-size: 0.875rem; }
    .skipped-list { max-height: 160px; overflow-y: auto; margin-bottom: 12px; }
    .skipped-count { margin: 0; font-size: 0.8125rem; color: var(--text-subtle); }
    .skip-modal-actions { display: flex; gap: 8px; justify-content: flex-end; }
    .skip-modal-actions button {
      padding: 9px 16px; border-radius: var(--radius-control); border: 1px solid transparent;
      font-size: 0.8125rem; font-weight: 700; cursor: pointer;
    }
    .btn-skip-confirm { background: var(--accent); color: #fff; }
    .btn-skip-confirm:hover { background: var(--accent-hover); }
    .btn-skip-cancel { background: var(--bg-card); border-color: var(--border-subtle); color: var(--text-muted); }
    .btn-skip-cancel:hover { background: #e9ebee; }
    .skipped-badge {
      font-size: 0.75rem; color: var(--text-subtle); cursor: pointer;
      background: none; border: none; padding: 0; text-align: left;
    }
    @media (max-width: 767px) {
      .skip-modal-content {
        width: 100%; height: 100%; max-width: none; border-radius: 0;
        display: flex; flex-direction: column; justify-content: center;
      }
      .skip-modal-actions button { min-height: 44px; }
    }

    /* Movement pad — step-size selector + X/Y/Z jog buttons + Home All.
       Laid out as a labeled 3x3 grid (mirroring a physical jog pad: Y+ above
       Y-, X-/X+ either side, Z+/Z- on the far right) rather than reusing
       .controls' flex-wrap row, since a directional pad reads far more
       clearly as a grid than as six same-width buttons in a line. Buttons
       still reuse .controls button's color/sizing rules below so they match
       the rest of the card's button styling instead of inventing a new look. */
     .move-section { display: flex; flex-direction: column; gap: 8px; }
    .move-header { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
    .move-header .label { font-size: 0.75rem; color: var(--text-subtle); font-weight: 600; }
    .step-select {
      padding: 4px 8px; border-radius: var(--radius-control); border: 1px solid var(--border-subtle);
      background: var(--bg-card); color: var(--text); font-size: 0.75rem; font-weight: 600;
    }
    .jog-pad {
      display: grid;
      grid-template-columns: repeat(3, 1fr) 12px repeat(1, 1fr);
      grid-template-rows: repeat(2, 1fr);
      gap: 6px;
    }
    .jog-pad button {
      background: var(--accent); color: #fff; border: 1px solid var(--accent);
      padding: 9px 6px; border-radius: var(--radius-control); cursor: pointer;
      font-size: 0.8125rem; font-weight: 700;
      display: inline-flex; align-items: center; justify-content: center;
    }
    .jog-pad button:hover:not(:disabled) { background: var(--accent-hover); border-color: var(--accent-hover); }
    /* Same neutral-outline treatment as .controls button:disabled above —
       the jog pad is disabled wholesale on any printer that isn't idle, so a
       whole pad of pale solid buttons reads as noise. */
    .jog-pad button:disabled,
    .jog-pad .jog-z-plus:disabled, .jog-pad .jog-z-minus:disabled {
      background: #f4f5f7; border-color: var(--border-subtle);
      color: var(--text-subtle); cursor: not-allowed;
    }
    .jog-pad .jog-spacer { visibility: hidden; }
    .jog-x-minus { grid-column: 1; grid-row: 1 / span 2; }
    .jog-y-plus { grid-column: 2; grid-row: 1; }
    .jog-y-minus { grid-column: 2; grid-row: 2; }
    .jog-x-plus { grid-column: 3; grid-row: 1 / span 2; }
    .jog-z-plus { grid-column: 5; grid-row: 2; background: var(--danger); border-color: var(--danger); }
    .jog-z-minus { grid-column: 5; grid-row: 1; background: var(--danger); border-color: var(--danger); }
    .jog-z-plus:hover:not(:disabled), .jog-z-minus:hover:not(:disabled) { background: var(--danger-hover); border-color: var(--danger-hover); }
    .btn-home-all {
      background: var(--bg-card); color: var(--text); border: 1px solid var(--border-subtle);
      padding: 9px 14px; border-radius: var(--radius-control); cursor: pointer;
      font-size: 0.8125rem; font-weight: 700;
      display: inline-flex; align-items: center; justify-content: center; gap: 6px;
    }
    .btn-home-all:hover:not(:disabled) { background: #e9ebee; border-color: #d0d0d6; }
    .btn-home-all:disabled { color: var(--text-subtle); cursor: not-allowed; }

    /* Collapsible move section — <details> / <summary> styling */
    .move-section-collapsible { }
    .move-section-collapsible summary {
      list-style: none;
      cursor: pointer;
      font-size: 0.75rem;
      color: var(--text-subtle);
      font-weight: 600;
      display: flex;
      align-items: center;
      gap: 4px;
      padding: 2px 0;
      user-select: none;
    }
    .move-section-collapsible summary::-webkit-details-marker { display: none; }
    .move-section-collapsible summary::before {
      content: '';
      display: inline-block;
      width: 0;
      height: 0;
      border-left: 4px solid var(--text-subtle);
      border-top: 3px solid transparent;
      border-bottom: 3px solid transparent;
      transition: transform 0.15s;
    }
    .move-section-collapsible[open] summary::before {
      transform: rotate(90deg);
    }
    .move-section-collapsible > .move-section { display: flex; flex-direction: column; gap: 8px; }
    /* AMS + collapsible movement section, grouped so they stay adjacent, and
       pinned to the bottom of the cell. They are the optional/secondary
       controls, so lining them up on a baseline across a row of printers is more
       useful than letting them float directly under the temps of whichever card
       happens to be shortest.
       This auto margin is safe now that notices live in the bell popover: there
       is no competing flex-grow region for it to steal slack from. (When the
       notices were inline, .info-stack was the flexible region and an auto margin
       here consumed all positive free space before flex-grow could run, opening
       a hole mid-card.) */
    .bottom-sections { display: flex; flex-direction: column; gap: 8px; margin-top: auto; }

    /* AMS (Automatic Material System) section */
    /* .toolhead-section is the Snapmaker U1 sibling: four feeder channels,
       one per toolhead, rendered with the very same tray/slot classes below so
       the two printers' filament panels look like one feature. It gets its own
       class only so the DOM can tell them apart — never for styling. */
    .ams-section, .toolhead-section { display: flex; flex-direction: column; gap: 6px; margin: 0; }
    .ams-section .ams-label, .toolhead-section .ams-label {
      font-size: 0.75rem; color: var(--text-subtle); font-weight: 600;
      display: flex; align-items: center; gap: 6px;
    }
    .ams-units { display: flex; flex-wrap: wrap; gap: 8px; }
    .ams-unit {
      display: flex; flex-direction: column; gap: 4px;
      background: #f5f5f7; border-radius: var(--radius-control);
      padding: 6px 8px; flex: 1; min-width: 100px;
    }
    .ams-unit-id {
      font-size: 0.6875rem; color: var(--text-muted); font-weight: 600;
      text-align: center; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
    }
    .ams-unit-meta {
      font-size: 0.625rem; color: var(--text-subtle); text-align: center; line-height: 1.2;
    }
    .ams-tray-grid { display: grid; grid-template-columns: repeat(4, 1fr); gap: 4px; }
    .ams-tray {
      display: flex; flex-direction: column; align-items: center; gap: 2px;
      background: var(--bg-card); border: 1px solid var(--border-subtle);
      border-radius: 4px; padding: 4px 2px; min-height: 44px;
    }
    .ams-tray.active { border-color: var(--accent); box-shadow: 0 0 0 2px rgba(59,130,246,.2); }
    /* Empty slots carry no information beyond "nothing here", so they recede
       relative to loaded ones — the eye lands on the spools that exist. */
    .ams-tray.empty { opacity: 0.5; }
    .ams-tray.external { border-style: dashed; }
    .ams-color { width: 16px; height: 16px; border-radius: 3px; border: 1px solid rgba(0,0,0,.1); flex-shrink: 0; }
    .ams-color.empty { background: repeating-conic-gradient(45deg, #ccc, #ccc 4px, #e5e5ea 4px, #e5e5ea 8px); }
    .ams-tray-info { display: flex; flex-direction: column; align-items: center; width: 100%; overflow: hidden; }
    .ams-tray-type { font-size: 0.5625rem; font-weight: 600; color: var(--text); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; width: 100%; text-align: center; }
    .ams-tray-remaining { font-size: 0.5625rem; color: var(--text-subtle); white-space: nowrap; }
    /* Per-slot caption above the swatch. AMS slots do not need one (they are
       positional inside "Unit 0"), but a toolhead slot is referred to by name
       — T0..T3 — and the name has to be on the slot it names. */
    .ams-tray-id {
      font-size: 0.5625rem; font-weight: 700; color: var(--text-muted);
      line-height: 1;
    }
    /* A channel mid-load is neither loaded nor empty, and dimming it like an
       empty slot would read as "nothing here" while the feeder is running. */
    .ams-tray.loading { opacity: 0.85; }
    /* A channel reporting a feeder error keeps its swatch — the filament is
       physically there — but says so in the slot's own border, the same accent
       weight the active highlight uses, since both mean "look at this one". */
    .ams-tray.error { border-color: var(--danger); }
    .ams-tray-remaining.error { color: var(--danger); }
    /* Z-axis jog confirmation modal — mirrors .skip-modal exactly (same
       fixed-overlay-plus-centered-card structure) since both are "confirm a
       physically consequential action" dialogs. Kept as a visually distinct
       class rather than reusing .skip-modal directly so each has its own
       per-printer element id without colliding. */
    .zjog-modal {
      position: fixed; inset: 0; z-index: 1000;
      display: flex; align-items: center; justify-content: center;
    }
    .zjog-modal-overlay { position: absolute; inset: 0; background: rgba(0,0,0,.5); }
    .zjog-modal-content {
      position: relative; background: var(--bg-card); border-radius: var(--radius-card);
      max-width: 400px; width: calc(100% - 32px); padding: 20px;
      box-shadow: 0 4px 24px rgba(0,0,0,.2);
    }
    .zjog-modal-content h3 { margin: 0 0 8px; font-size: 1.0625rem; }
    .zjog-modal-content p { margin: 0 0 12px; color: var(--text-muted); font-size: 0.875rem; }
    .zjog-modal-actions { display: flex; gap: 8px; justify-content: flex-end; }
    .zjog-modal-actions button {
      padding: 9px 16px; border-radius: var(--radius-control); border: 1px solid transparent;
      font-size: 0.8125rem; font-weight: 700; cursor: pointer;
    }
    .btn-zjog-confirm { background: var(--danger); color: #fff; }
    .btn-zjog-confirm:hover { background: var(--danger-hover); }
    .btn-zjog-cancel { background: var(--bg-card); border-color: var(--border-subtle); color: var(--text-muted); }
    .btn-zjog-cancel:hover { background: #e9ebee; }
    @media (max-width: 767px) {
      .zjog-modal-content {
        width: 100%; height: 100%; max-width: none; border-radius: 0;
        display: flex; flex-direction: column; justify-content: center;
      }
      .zjog-modal-actions button { min-height: 44px; }
    }
  </style>
</head>
<body>
  <h1>
    Printer Dashboard
    <span class="count" id="printer-count"></span>
    <span class="header-actions">
      <span class="zoom-switch"><span class="zs-label" id="cam-label">Cameras on</span><label class="zoom-toggle" title="Camera streaming"><input type="checkbox" id="cam-toggle" aria-label="Camera streaming" onchange="setCameras(this.checked)"><span class="slider"><span class="zs-ic" id="cam-ic-off"></span><span class="zs-ic" id="cam-ic-on"></span><span class="thumb" id="cam-thumb"></span></span></label></span>
      <span class="zoom-switch"><span class="zs-label" id="vt-label">Detailed</span><label class="zoom-toggle" title="Compact view"><input type="checkbox" id="view-toggle" aria-label="Compact view" onchange="setViewMode(this.checked ? 'compact' : 'detailed')"><span class="slider"><span class="zs-ic" id="vt-ic-detailed"></span><span class="zs-ic" id="vt-ic-compact"></span><span class="thumb" id="vt-thumb"></span></span></label></span>
      <a href="/onboarding" class="add-printer">+ Add Printer</a>
    </span>
  </h1>
  <div class="printers" id="printer-list">
    {{range .SkeletonCards}}
    <div class="card">
      <div class="card-header">
        <h2>&nbsp;</h2>
        <span class="tag unknown">&nbsp;</span>
        <button class="notice-chip" type="button" style="display:none;"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M18 8a6 6 0 0 0-12 0c0 7-3 9-3 9h18s-3-2-3-9"/><path d="M13.73 21a2 2 0 0 1-3.46 0"/></svg><span class="notice-count"></span></button>
        <span class="card-online"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="6"/></svg>Offline</span>
      </div>
      <div class="notice-popover"><div class="notice-popover-inner"><div class="error-banner" style="display:none;"></div><div class="stale-banner" style="display:none;"></div><div class="auth-banner" style="display:none;"></div><div class="cloud-banner" style="display:none;"></div><div class="hms-list"></div></div></div>
      <div class="progress-section">
        <div class="progress-bar"><div class="fill" style="width:0%"></div></div>
        <div class="progress-text"><span>&nbsp;</span><span>&nbsp;</span></div>
      </div>
      <div class="camera-section">
        <div class="camera-slot">
          <div class="cam-error" style="display:none;"><span class="cam-error-msg"></span><button class="cam-refresh-btn" style="display:none;">Refresh</button></div>
          <div class="camera-nav">
            <button class="cam-prev" disabled><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M15 6l-6 6 6 6"/></svg></button>
            <span class="cam-label">&nbsp;</span>
            <button class="cam-next" disabled><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M9 6l6 6-6 6"/></svg></button>
          </div>
        </div>
      </div>
      <div class="controls">
        <button disabled><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><line x1="9" y1="5" x2="9" y2="19"/><line x1="15" y1="5" x2="15" y2="19"/></svg>Pause</button>
        <button class="btn-resume" disabled><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M7 5l11 7-11 7z"/></svg>Resume</button>
        <button class="danger" disabled><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="6" y="6" width="12" height="12" rx="1"/></svg>Cancel</button>
        <button class="btn-skip" disabled><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M5 5l9 7-9 7z"/><line x1="18" y1="5" x2="18" y2="19"/></svg>Skip Object</button>
      </div>
      <div class="card-detail">
      <div class="temps">
        <span class="temp-row">
          <span class="label"><span class="temp-icon bed"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><line x1="4" y1="9" x2="20" y2="9"/><path d="M8 13c-1 1-1 2 0 3s1 2 0 3"/><path d="M12 13c-1 1-1 2 0 3s1 2 0 3"/><path d="M16 13c-1 1-1 2 0 3s1 2 0 3"/></svg></span>Bed:</span>
          <span class="temp-values"><span class="val">--°C</span><input class="target" type="text" inputmode="decimal" value="--" disabled></span>
        </span>
        <span class="temp-row">
          <span class="label"><span class="temp-icon nozzle"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M7 3h10l-1.5 9H8.5z"/><path d="M10.5 12l1.5 6 1.5-6"/><circle cx="18.5" cy="5.5" r="4.5" fill="var(--bg-card)"/><text x="18.5" y="8" text-anchor="middle" font-size="7" font-weight="700" stroke="none" fill="currentColor" font-family="-apple-system,sans-serif">1</text></svg></span>Nozzle 1:</span>
          <span class="temp-values"><span class="val">--°C</span><input class="target" type="text" inputmode="decimal" value="--" disabled></span>
        </span>
        <!-- Chamber row is intentionally UNCONDITIONAL here, unlike
             renderCard() (see its data-chamber comment). SkeletonCards is
             count-only — it has no per-printer data, so there's nothing to
             condition a per-printer HasChamber check on — and loadPrinters()
             replaces this skeleton wholesale via innerHTML on first fetch,
             so this markup only ever reserves layout height for a single
             loading cycle, never lands in the live DOM long enough to be
             wrong for a no-chamber printer. See the sync-trap comment below
             (~renderCard's SVG icon set) for why this one exception is
             narrow and documented rather than "fixed" into matching
             renderCard's conditional. -->
        <span class="temp-row">
          <span class="label"><span class="temp-icon chamber"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="4" y="6" width="16" height="14" rx="1"/><path d="M4 10h16"/></svg></span>Chamber:</span>
          <span class="temp-values"><span class="val">--°C</span><input class="target" type="text" inputmode="decimal" value="--" disabled></span>
        </span>
        <span class="light-row" data-light>
          <span class="label"><span class="temp-icon"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M9 18h6"/><path d="M10 22h4"/><path d="M15.09 14c.18-.98.65-1.74 1.41-2.5A4.65 4.65 0 0 0 18 8 6 6 0 0 0 6 8c0 1 .23 2.23 1.5 3.5A4.61 4.61 0 0 1 8.91 14"/></svg></span>Light</span>
          <span class="temp-values"><label class="toggle"><input type="checkbox"><span class="slider"><span class="thumb">off</span></span></label></span>
        </span>
      </div>
      <div class="job-meta">&nbsp;</div>
      <div class="bottom-sections">
        <div class="ams-section" style="display:none;"></div>
        <!-- Same placeholder shape renderCard() emits for a printer with no
             filament channels, so a card that is still loading and one that has
             landed agree on what updateCard() can find. -->
        <div class="toolhead-section" style="display:none;"></div>
        <details class="move-section-collapsible">
          <summary class="move-section-summary">Movement Controls</summary>
          <div class="move-section" id="move-section-skeleton">
            <div class="move-header">
              <span class="label">Step size</span>
              <select class="step-select">
                <option value="0.1">0.1 mm</option>
                <option value="1">1 mm</option>
                <option value="10">10 mm</option>
                <option value="100">100 mm</option>
              </select>
            </div>
            <div class="jog-pad">
              <button class="jog-x-minus" disabled>X ←</button>
              <button class="jog-y-plus" disabled>Y ↑</button>
              <button class="jog-y-minus" disabled>Y ↓</button>
              <button class="jog-x-plus" disabled>X →</button>
              <span class="jog-spacer"></span>
              <button class="jog-z-minus" disabled>Z ↑</button>
              <button class="jog-z-plus" disabled>Z ↓</button>
            </div>
            <button class="btn-home-all" disabled>Home All</button>
          </div>
        </details>
      </div>
      </div>
    </div>
    {{end}}
  </div>
  <script>
    window._printerCache = {};
    // Set by the server when this instance runs with DISABLE_CAMERAS. Cards
    // then render no camera block at all rather than the "add LAN IP and
    // access code" placeholder, which would blame the operator for a choice
    // this process made deliberately.
    window._camerasEnabled = {{if .CamerasEnabled}}true{{else}}false{{end}};
    window._skippedCounts = {};
    window._jogBusy = {};
    window._wsReconnectDelay = 1000;
    // Fields with an optimistic write in flight, keyed by printer id then
    // field name (e.g. window._pendingFields['p1']['light_on'] === true).
    // mergeWithCache() consults this to avoid letting a WS printer_update
    // clobber an optimistic update with the server's pre-command state
    // while the command that will make it true is still in flight — see
    // toggleLight() below, the origin of this pattern (K-080). Once the
    // owning fetch settles, the caller clears its own entry, so the very
    // next WS update (genuinely newer server state) applies normally.
    window._pendingFields = {};

    // ── Semantic zoom: detailed vs compact cards ───────────────────────────
    // Compact keeps only each card's always-visible summary — title, status
    // badge, progress bar, camera, transport controls — and hides .card-detail,
    // so a whole fleet fits on one screen.
    //
    // Only an explicit click is persisted. A missing stored value means "never
    // chosen" and falls back to a per-device default instead of freezing
    // forever whatever device happened to choose first; that default is compact
    // on phones, where a single column makes the full card taller than the
    // viewport. Applied immediately (not after loadPrinters) so the skeleton
    // cards never flash the detailed layout first.
    var VIEW_MODE_KEY = 'printer-dashboard.view-mode';

    function defaultViewMode() {
      return (window.matchMedia && window.matchMedia('(max-width: 767px)').matches)
        ? 'compact' : 'detailed';
    }

    function readViewMode() {
      try {
        var stored = window.localStorage.getItem(VIEW_MODE_KEY);
        if (stored === 'detailed' || stored === 'compact') return stored;
      } catch (e) { /* private mode / storage disabled — fall back to the default */ }
      return defaultViewMode();
    }

    // Three lines for detailed, two for compact — the glyph that encodes the
    // zoom level, used both on the knob and faintly in the track behind it.
    function svgLines(n) {
      var ys = n === 2 ? [8, 16] : [6, 12, 18];
      var s = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" ' +
        'stroke-width="2" stroke-linecap="round">';
      for (var i = 0; i < ys.length; i++) {
        s += '<line x1="4" y1="' + ys[i] + '" x2="20" y2="' + ys[i] + '"/>';
      }
      return s + '</svg>';
    }

    function applyViewMode(mode) {
      var compact = mode === 'compact';
      document.body.classList.toggle('compact', compact);
      // The switch is a real checkbox, so it is driven rather than listened to:
      // the initial mode comes from storage and may not match the markup default.
      var btn = document.getElementById('view-toggle');
      if (btn) btn.checked = compact;
      var label = document.getElementById('vt-label');
      if (label) label.textContent = compact ? 'Compact' : 'Detailed';
      // The track icons are fixed — three lines on the left, two on the right —
      // and the knob carries whichever one it is currently covering, so the lit
      // glyph always matches the side the knob is on.
      var detailedIc = document.getElementById('vt-ic-detailed');
      var compactIc = document.getElementById('vt-ic-compact');
      var thumb = document.getElementById('vt-thumb');
      if (detailedIc) detailedIc.innerHTML = svgLines(3);
      if (compactIc) compactIc.innerHTML = svgLines(2);
      if (thumb) thumb.innerHTML = svgLines(compact ? 2 : 3);
      // A display:none detail region measures 0, so an open popover's clamp and
      // the bell counts have to be recomputed once it is visible again.
      refreshAllOverlays();
    }

    function setViewMode(mode) {
      try { window.localStorage.setItem(VIEW_MODE_KEY, mode); } catch (e) { /* see readViewMode */ }
      applyViewMode(mode);
    }

    // ── Camera streaming toggle ───────────────────────────────────────────
    // Server-side state, not localStorage: the camera is a printer resource, so
    // "on" has to mean this process actually holds the session, and two tabs
    // must agree rather than each keeping a private opinion. The value arrives
    // with every /api/printers poll, so a flip in one tab lands in the other.
    //
    // Nothing is persisted across a restart on purpose. DISABLE_CAMERAS chooses
    // the starting value only; a dev instance that enabled cameras for a look
    // must not come back tomorrow still holding a single-session camera port.
    function svgCamera(on) {
      return '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" ' +
        'stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' +
        '<path d="M23 7l-7 5 7 5V7z"/>' +
        '<rect x="1" y="5" width="15" height="14" rx="2" ry="2"/>' +
        (on ? '' : '<line x1="2" y1="2" x2="22" y2="22"/>') + '</svg>';
    }

    // Three separate values, because conflating them is what made the first
    // version fail to redraw:
    //   _camerasShown    — what the knob displays (follows the click at once)
    //   _camerasServer   — the last value the server confirmed
    //   _camerasRendered — what the cards were actually built for
    // Cards must be built from _camerasServer, not _camerasShown: only the
    // server can serve a frame, so drawing a camera block for a request that has
    // not landed yet produces exactly the empty box this is meant to avoid.
    function paintCameraSwitch(on) {
      window._camerasShown = on;
      const btn = document.getElementById('cam-toggle');
      if (btn) btn.checked = on;
      const label = document.getElementById('cam-label');
      if (label) label.textContent = on ? 'Cameras on' : 'Cameras off';
      const onIc = document.getElementById('cam-ic-on');
      const offIc = document.getElementById('cam-ic-off');
      const thumb = document.getElementById('cam-thumb');
      if (onIc) onIc.innerHTML = svgCamera(true);
      if (offIc) offIc.innerHTML = svgCamera(false);
      if (thumb) thumb.innerHTML = svgCamera(on);
    }

    // applyCamerasState records a confirmed server value and rebuilds the cards
    // if that means they are now showing the wrong thing. A card only builds a
    // camera block when cameras were on at render time, and updateCard()
    // refreshes an existing block rather than creating one, so a mid-session
    // flip has to rebuild outright or enabling cameras advertises streams into
    // cards with nowhere to put them.
    //
    // aboutToRender is what the caller in loadPrinters() passes: that handler
    // rebuilds every card from _camerasServer a few lines later anyway, so the
    // comparison below would schedule a second full fetch of /api/printers for
    // nothing. It was being passed already and ignored, which meant every page
    // load asked for the fleet twice — and anything that touched the DOM between
    // the two renders (a test injecting a card, or a user mid-selection) was
    // wiped by the second one.
    function applyCamerasState(on, aboutToRender) {
      window._camerasServer = !!on;
      paintCameraSwitch(!!on);
      if (aboutToRender) {
        window._camerasRendered = window._camerasServer;
        return;
      }
      if (window._camerasServer !== window._camerasRendered) loadPrinters();
    }

    let _camerasBusy = false;
    function setCameras(on) {
      // Guard against a re-entrant flip: the switch is driven from the poll as
      // well as from the click, and a slow response must not let the loop stamp
      // the knob back while the user is mid-toggle.
      if (_camerasBusy) return;
      _camerasBusy = true;
      paintCameraSwitch(on); // knob moves immediately; cards wait for the truth

      fetch('/api/cameras', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ enabled: on }),
      })
        .then(function(r) { return r.json().then(function(b) { return { ok: r.ok, b: b }; }); })
        .then(function(res) {
          if (!res.ok) throw new Error((res.b && res.b.error) || ('HTTP ' + res.ok));
          // Trust the server's answer over the click: enabling can partially
          // fail, and the session count is the honest confirmation.
          applyCamerasState(res.b.enabled);
        })
        .catch(function(err) {
          paintCameraSwitch(!on); // revert the knob to reality
          alert('Could not change camera streaming: ' + err.message);
        })
        .finally(function() { _camerasBusy = false; });
    }

    applyViewMode(readViewMode());
    window._camerasServer = window._camerasEnabled !== false;
    paintCameraSwitch(window._camerasServer);

    function mergeWithCache(p) {
      const cached = window._printerCache[p.id] || {};
      const pending = window._pendingFields[p.id] || {};
      const merged = {};
      // Copy all cached values first
      Object.keys(cached).forEach(k => merged[k] = cached[k]);
      // Override with new values (only if they're not null/undefined), but
      // skip fields that have an optimistic write in flight — otherwise a
      // WS push reporting the printer's pre-command state would overwrite
      // the optimistic value before the command has had a chance to land.
      // Also skip homed: false from server when we just homed (cached true)
      // — Paxx firmware doesn't expose homed_axes, so we track it via G28.
      Object.keys(p).forEach(k => {
        if (pending[k]) return;
        if (k === 'homed' && cached[k] === true && p[k] === false) return;
        if (p[k] !== null && p[k] !== undefined) {
          merged[k] = p[k];
        }
      });
      window._printerCache[p.id] = merged;
      return merged;
    }

    // Set an input.target's value only when the user isn't editing it, so
    // a live WS update never clobbers what they're typing. Hoisted to
    // top-level scope (rather than nested inside updateCard) so it's a
    // plain global like the other helpers here, reachable from tests.
    function setTargetInput(row, targetVal) {
      const inp = row.querySelector('.target');
      if (inp && document.activeElement !== inp) inp.value = targetVal;
    }

    // Set a .val span's text only when it actually changed and the user
    // doesn't have it selected, so a live WS update never (a) fires a
    // no-op write on every poll tick or (b) clobbers an in-progress text
    // selection (e.g. the user copying the value) — same intent as
    // setTargetInput above, adapted for a plain span instead of an input.
    function setValText(el, newText) {
      if (!el || el.textContent === newText) return;
      const sel = window.getSelection();
      if (sel && !sel.isCollapsed && el.contains(sel.anchorNode)) return;
      el.textContent = newText;
    }

    function updateCard(p, rebuildCameras) {
      const card = document.getElementById('printer-' + p.id);
      if (!card) { loadPrinters(); return; }

      // Update printer count in header
      const list = Object.keys(window._printerCache);
      document.getElementById('printer-count').textContent =
        list.length + ' printer' + (list.length !== 1 ? 's' : '');

      if (rebuildCameras) {
        // Full rebuild — replace entire card, camera section included
        card.outerHTML = renderCard(p);
        const newCard = document.getElementById('printer-' + p.id);
        if (newCard) {
          // Camera slot is rendered inside the card — no further setup needed
        }
        // Restore the skipped-object badge from the client-side cache
        // (populated by loadPrinters()/confirmSkip()/openSkipModal()) rather
        // than re-fetching — a camera-triggered rebuild has no bearing on
        // skip state, so there's nothing new to fetch.
        setSkippedCount(p.id, window._skippedCounts[p.id] || 0);
        reorderCard(p.id);
        return;
      }

      // ── Normal update: only update non-camera parts of the card ──
      const st = p.state || 'unknown';
      // Mirrors renderCard: a stale status keeps its own state colour and gets
      // the separate amber "out of sync" tag; only a printer with nothing
      // cached goes gray. Keep the two in sync (see K-053's drift warning).
      const stCls = (p.online || p.stale) ? st : 'offline';
      const cmdDisabled = !!p.stale;
      const progress = (p.progress * 100).toFixed(1);
      const timeStr = timeSummary(p);

      // 1. State tag
      const tag = card.querySelector('.tag');
      // Read the previously-rendered state before overwriting it, so we can
      // detect a real "printing"/"paused" -> anything-else transition below
      // (a pause must NOT count as leaving the print session — only the tag
      // text distinguishes that, not the disabled skip button, which is also
      // disabled while paused).
      const prevSt = tag ? tag.textContent : null;
      if (tag) { tag.className = 'tag ' + stCls; tag.textContent = st; }
      const wasActivePrint = prevSt === 'printing' || prevSt === 'paused';
      const isActivePrint = st === 'printing' || st === 'paused';
      if (wasActivePrint && !isActivePrint) {
        // Print session just ended server-side, which already cleared this
        // printer's SkipTracker (see clearSkippedOnPrintEnd) — re-fetch so
        // the badge/modal list reflect that instead of the stale cached count.
        refreshSkippedList(p.id);
      }
      // When a print starts, clear homed state — the printer will move
      // down to the bed and the cached "homed" flag from G28 is no longer
      // valid (Paxx doesn't expose homed_axes to track this).
      if (isActivePrint && !wasActivePrint && window._printerCache[p.id]) {
        window._printerCache[p.id].homed = null;
      }

      // 2. Online indicator: dot only, no label. The tooltip carries the
      // explanation, and must be rewritten on every branch — a card that
      // recovers has to stop advertising the outage it just came back from.
      const onlineEl = card.querySelector('.card-online');
      if (onlineEl) {
        if (p.online) {
          onlineEl.className = 'card-online yes'; onlineEl.innerHTML = svgStatusDot(true); onlineEl.title = 'Online';
        } else if (p.auth_invalid) {
          // Red, not amber: a dropped link waits for the printer, a locked-out
          // dashboard waits for you.
          onlineEl.className = 'card-online auth'; onlineEl.innerHTML = svgStatusDot(true); onlineEl.title = authBannerText(p);
        } else if (p.stale) {
          onlineEl.className = 'card-online stale'; onlineEl.innerHTML = svgStatusDot(true); onlineEl.title = staleText(p);
        } else {
          onlineEl.className = 'card-online'; onlineEl.innerHTML = svgStatusDot(false) + 'Offline'; onlineEl.title = 'Offline';
        }
      }

      // 2b. Out-of-sync notice, inside the notice popover (see
      // noticePopoverHtml). Always in the DOM, so this is a toggle, never a
      // rebuild — and the text is rebuilt each update so "last seen" keeps
      // advancing rather than freezing at the moment the card first noticed.
      // refreshCardOverlays() below re-counts the bell, which is what makes the
      // notice reachable at all: the chip is hidden at zero.
      const staleEl = card.querySelector('.stale-banner');
      // Suppressed when the auth banner is showing the same outage with a named
      // cause and a link — see noticePopoverHtml.
      toggleBanner(staleEl, !!p.stale && !p.auth_invalid, (p.stale && !p.auth_invalid) ? staleText(p) : '');
      // Keep the sort tier honest: a print can fail (or a standing fault clear)
      // without the card ever being re-rendered.
      card.dataset.printFailed = p.print_failed ? '1' : '0';
      toggleAuthBanner(card.querySelector('.auth-banner'), p);
      toggleCloudBanner(card.querySelector('.cloud-banner'), p);
      syncTransportBadge(card, p);

      // 3. Progress bar fill
      const fill = card.querySelector('.progress-bar .fill');
      if (fill) fill.style.width = progress + '%';

      // 4. Progress text (percent + time)
      const pt = card.querySelector('.progress-text');
      if (pt) pt.innerHTML = '<span>' + progress + '%</span><span>' + timeStr + '</span>';

      // 5. Temperatures — update each temp-row in place
      const temps = card.querySelector('.temps');
      if (temps) {
        const bed = p.bed_temp !== null ? p.bed_temp.toFixed(1) : '?';
        const bedT = p.bed_target_temp !== null ? p.bed_target_temp.toFixed(1) : '--';
        const nozzle = p.nozzle_temp !== null ? p.nozzle_temp.toFixed(1) : '?';
        const nozzleT = p.nozzle_target_temp !== null ? p.nozzle_target_temp.toFixed(1) : '--';
        const chamberVal = p.chamber_temp !== null ? p.chamber_temp.toFixed(1) : '\u2014';

        const rows = temps.querySelectorAll('.temp-row');
        // Row 0: bed
        if (rows[0]) {
          setValText(rows[0].querySelector('.val'), bed + '\u00b0C');
          setTargetInput(rows[0], bedT);
        }
        // Row 1: nozzle 1
        if (rows[1]) {
          setValText(rows[1].querySelector('.val'), nozzle + '\u00b0C');
          setTargetInput(rows[1], nozzleT);
        }
        // Rows 2+: extra nozzles (skip index 0)
        let extraIdx = 2;
        (p.nozzle_temps || []).forEach(function(nt) {
          if (nt.index === 0) return;
          if (rows[extraIdx]) {
            const actualStr = nt.actual !== null ? nt.actual.toFixed(1) : '?';
            const targetStr = nt.target !== null ? nt.target.toFixed(1) : '?';
            setValText(rows[extraIdx].querySelector('.val'), actualStr + '\u00b0C');
            setTargetInput(rows[extraIdx], targetStr);
          }
          extraIdx++;
        });
        // Chamber row \u2014 looked up directly via the data-chamber marker
        // (see renderCard) rather than positionally, since renderCard omits
        // this row entirely for printers with no chamber heater. A
        // positional rows[rows.length - 1] lookup would otherwise silently
        // stomp the last *nozzle* row's value on no-chamber printers.
        // No-op gracefully when the row isn't present.
        const chamberRow = temps.querySelector('.temp-row[data-chamber]');
        if (chamberRow) {
          setValText(chamberRow.querySelector('.val'), chamberVal + '\u00b0C');
          setTargetInput(chamberRow, p.chamber_target_temp != null ? p.chamber_target_temp.toFixed(1) : '--');
        }
      }

      // 6+7. Job meta (filename + layer) — the container is always present
      // (see renderCard), and the whole line is rebuilt from the shared
      // jobMetaHtml() helper so a job starting/finishing never changes the
      // card's height and the two render paths can't drift. jobMetaHtml()
      // escapes internally; don't wrap it again here.
      const jobMetaEl = card.querySelector('.job-meta');
      if (jobMetaEl) jobMetaEl.innerHTML = jobMetaInnerHtml(p);

      // 8. Error banner — always present in the DOM (see renderCard); entering
      // or leaving error state is real new information, so unlike filename/
      // layer-info it's allowed to change card height here. Uses the shared
      // toggleBanner() helper so this stays in sync with renderCard()'s
      // bannerHtml() (see K-053 for the documented history of these two
      // paths drifting apart — don't repeat that here).
      const errorEl = card.querySelector('.error-banner');
      toggleBanner(errorEl, showErrorBanner(p), p.error_msg);

      // 8b. HMS rows — one row per (already server-filtered)
      // hms_errors/hms_warnings entry (dismissible) plus one per advisory
      // (not dismissible), independent of error state. Built via
      // the shared hmsRowsHtml() helper — same one renderCard() uses for its
      // initial markup — so the two paths can't drift (see K-053 for the
      // documented history of exactly this class of drift, and how
      // bannerHtml()/toggleBanner() above already guard against it for the
      // plain error banner). The whole list is small, so on each update we
      // just replace its innerHTML wholesale rather than diffing rows.
      const hmsListEl = card.querySelector('.hms-list');
      if (hmsListEl) hmsListEl.innerHTML = hmsRowsHtml(p.id, p.hms_errors || [], p.hms_warnings || [], p.advisories || []);
      // Re-measure the stack now that the banner and rows are settled: it may
      // have gone from empty to non-empty (or vice versa), and it may now
      // overflow the cap and need its scroll affordance showing.
      refreshCardOverlays(card);

      // 8c. AMS section — one shared amsHtml() helper builds the full
      // markup (same precedent as hmsRowsHtml() above); replace
      // innerHTML wholesale since the section is small and may change
      // structure (active tray highlight, external spool, empty slots).
      var amsEl = card.querySelector('.ams-section');
      if (amsEl) {
        var amsHtmlStr = amsHtml(p);
        if (amsHtmlStr) {
          amsEl.innerHTML = amsHtmlStr;
        } else {
          // No AMS data — hide the section
          amsEl.style.display = 'none';
        }
      }

      // 8d. Toolhead filament section (Snapmaker U1) — same shared-helper
      // precedent as 8c, via toolheadHtml(), so neither path can drift.
      // Replaced by outerHTML rather than filled by innerHTML so the card ends
      // up holding exactly the markup renderCard() would have produced for this
      // status — one .toolhead-section, no nested duplicate — which is what
      // makes the render/update agreement case in the Playwright suite mean
      // something. Hiding (not removing) the empty case keeps an element for
      // the next update to fill in, so a spool that appears later shows up
      // without a full card re-render.
      var thEl = card.querySelector('.toolhead-section');
      if (thEl) {
        var thHtml = toolheadHtml(p);
        if (thHtml) {
          thEl.outerHTML = thHtml;
        } else {
          thEl.style.display = 'none';
        }
      }

      // 9. Control buttons

      const pauseBtn = card.querySelector('button[onclick*="pause"]');
      const resumeBtn = card.querySelector('button[onclick*="resume"]');
      const cancelBtn = card.querySelector('button[onclick*="cancel"]');
      const skipBtn = card.querySelector('.btn-skip');
      if (pauseBtn) pauseBtn.disabled = st !== 'printing' || cmdDisabled;
      if (resumeBtn) resumeBtn.disabled = st !== 'paused' || cmdDisabled;
      if (cancelBtn) cancelBtn.disabled = (st !== 'printing' && st !== 'paused') || cmdDisabled;
      if (skipBtn) skipBtn.disabled = st !== 'printing' || cmdDisabled;

      // 9b. Movement-pad buttons (jog X/Y/Z + Home All) — enabled only when
      // online and in a movement-safe state, same condition
      // moveSectionHtml() used at initial render (see its comment: this is a
      // UX mirror of the backend's real requireMovementSafe gate, not the
      // safety-critical layer itself). Shares canMove() with
      // renderCard()/moveSectionHtml() so the two cannot drift — this is
      // exactly the "K-053-class" drift this file's comments warn about
      // elsewhere.
      const moveDisabled = !canMove(p);
      const moveSection = card.querySelector('.move-section');
      if (moveSection) {
        moveSection.querySelectorAll('.jog-pad button, .btn-home-all').forEach(function(btn) {
          btn.disabled = moveDisabled;
        });
      }

      // 10. Light toggle — update the CSS switch state from data-light row.
      const lightRow = card.querySelector('[data-light]');
      if (lightRow) {
        const toggle = lightRow.querySelector('.toggle input');
        if (toggle) { toggle.checked = p.light_on === true; toggle.disabled = cmdDisabled; }
        const thumb = lightRow.querySelector('.toggle .thumb');
        if (thumb) thumb.textContent = p.light_on === true ? 'on' : p.light_on === false ? 'off' : '\u2014';
      }

      reorderCard(p.id);
    }

    function reorderCard(printerId) {
      const container = document.getElementById('printer-list');
      if (!container) return;
      const card = document.getElementById('printer-' + printerId);
      if (!card) return;

      // Three-tier priority matching server-side sort: error → running →
      // finished/idle. Keep in step with printerSortPriority in server.go.
      //
      // The old version let any unrecognised state fall through to "active",
      // which is how a finished print outranked a running one: "complete" was
      // treated as active and then won the A-Z tiebreak.
      //
      // lockedOut demotes a printer the dashboard is locked out of: it reads
      // state 'error' but the fault is ours, not the printer's, and it is
      // permanent until someone signs in again, so it must not hold the top
      // slot above every print actually running. Matches printerSortPriority.
      function sortPriority(s, lockedOut, printFailed) {
        if (lockedOut) return 3;
        if (s === 'error') return printFailed ? 0 : 2;
        if (s === 'printing' || s === 'paused') return 1;
        return 3;
      }

      // Read from the DOM rather than a status object, the same way the state
      // tag is, so a card updated by any path sorts consistently.
      function isLockedOut(c) {
        const el = c.querySelector('.auth-banner');
        return !!el && el.style.display !== 'none';
      }

      const tag = card.querySelector('.tag');
      const state = tag ? tag.textContent.trim() : '';
      const cardPriority = sortPriority(state, isLockedOut(card), card.dataset.printFailed === '1');
      const cardName = (card.querySelector('h2') || {}).textContent || '';

      const siblings = Array.from(container.querySelectorAll('.card'));
      // Find the correct insertion point: printer faults first, then running,
      // then finished/idle/locked-out. Alphabetical within each tier.
      let insertBefore = null;
      for (const sib of siblings) {
        if (sib === card) continue;
        const sibTag = sib.querySelector('.tag');
        const sibState = sibTag ? sibTag.textContent.trim() : '';
        const sibPriority = sortPriority(sibState, isLockedOut(sib), sib.dataset.printFailed === '1');
        const sibName = (sib.querySelector('h2') || {}).textContent || '';

        if (cardPriority < sibPriority) { insertBefore = sib; break; }
        if (cardPriority === sibPriority && cardName.toLowerCase() < sibName.toLowerCase()) { insertBefore = sib; break; }
      }

      // Skip the DOM move entirely if the card is already in the correct
      // position. insertBefore/appendChild detach-and-reinsert the node even
      // when the resulting position is unchanged, which collapses any active
      // Selection anchored inside it (e.g. a user selecting text in a .val
      // span) — same intent as setValText/setTargetInput above, applied to
      // card position instead of a value.
      if (insertBefore) {
        if (card.nextElementSibling !== insertBefore) {
          container.insertBefore(card, insertBefore);
        }
      } else {
        // Move to end if no earlier sibling fits
        if (container.lastElementChild !== card) {
          container.appendChild(card);
        }
      }
    }

    function loadPrinters() {
      fetch('/api/printers')
        .then(r => {
          if (!r.ok) throw new Error('Failed to load printers');
          return r.json();
        })
        .then(data => {
          const container = document.getElementById('printer-list');
          const count = document.getElementById('printer-count');
          const list = data.printers || [];
          // Keep the header switch honest about server state. Skipped while a
          // toggle request is in flight so a slow response cannot stamp the knob
          // back mid-click; the response handler applies the authoritative value.
          if (typeof data.cameras_enabled === 'boolean' && !_camerasBusy) {
            applyCamerasState(data.cameras_enabled, true);
          }
          count.textContent = list.length + ' printer' + (list.length !== 1 ? 's' : '');
          if (list.length === 0) {
            container.innerHTML = '<p class="empty-message">No printers configured. <a href="/onboarding">Add one</a>.</p>';
            return;
          }
          // Populate cache with full response
          list.forEach(function(p) {
            window._printerCache[p.id] = p;
          });
          // What the rendered cards were built to show, so a camera-state change
          // can tell "already drawn this way" from "needs a rebuild".
          window._camerasRendered = !!window._camerasServer;
          container.innerHTML = list.map(renderCard).join('');
          // renderCard() can only decide .has-notices from data; .is-
          // overflowing needs real measured layout, so it's applied here.
          refreshAllOverlays();
          // Populate each card's skipped-object badge from the server —
          // renderCard() itself has no skipped-count data to draw from, so
          // this is a follow-up fetch per printer once the card exists.
          list.forEach(function(p) { refreshSkippedList(p.id); });
          // Start periodic refresh for camera frames. The browser keeps the
          // old frame visible while the new one loads, so no flicker.
          // Always retry every image — even errored ones. The onerror
          // handler does NOT hide the image (no display:none), so the last
          // good frame stays visible during transient failures. The 2s
          // interval keeps retrying until the next frame loads successfully
          // and replaces it seamlessly.
          if (!window._camInterval) {
            window._camInterval = setInterval(function() {
              document.querySelectorAll('.camera-slot img[data-frame-url]').forEach(function(img) {
                img.src = img.getAttribute('data-frame-url') + '&_t=' + Date.now();
              });
            }, 2000);
          }
          // Periodic camera health check: if the camera stream is failing
          // (e.g. auth token expired), surface the error with a refresh button.
          if (!window._camHealthInterval && window._camerasServer) {
            window._camHealthInterval = setInterval(function() {
              document.querySelectorAll('.camera-slot[data-type="internal"]').forEach(function(slot) {
                const printerId = slot.id.replace(/^cam-/, '').replace(/-\d+$/, '');
                checkCameraStatus(printerId, slot);
              });
            }, 5000);
          }
          // Keep the "last seen …" wording honest while the tab sits open. Coarse
          // units, so half a minute is plenty; see refreshNoticeAges.
          if (!window._noticeAgeInterval) {
            window._noticeAgeInterval = setInterval(refreshNoticeAges, 30000);
          }
          // Initial health check.
          list.forEach(function(p) {
            const slot = document.getElementById('cam-' + p.id + '-0');
            if (slot && slot.getAttribute('data-type') === 'internal') {
              checkCameraStatus(p.id, slot);
            }
          });
        })
        .catch(() => {
          document.getElementById('printer-list').innerHTML = '<p class="error-message">Error loading printers.</p>';
        });
    }

    function checkCameraStatus(printerId, slot) {
      var img = slot.querySelector('img');
      // Skip if already showing an error.
      var errorDiv = slot.querySelector('.cam-error');
      if (!errorDiv) return;
      fetch('/api/printers/' + encodeURIComponent(printerId) + '/camera-status')
        .then(r => r.json())
        .then(data => {
          if (data.ok) {
            errorDiv.style.display = 'none';
            errorDiv.className = 'cam-error';
            errorDiv.querySelector('.cam-error-msg').textContent = '';
            errorDiv.querySelector('.cam-refresh-btn').style.display = 'none';
            if (img) img.style.display = 'block';
          } else {
            // Two very different failures. If the server still has a frame to
            // serve, the feed is out of sync, not gone: keep the picture on
            // screen and say how old it is. Only with nothing cached does the
            // notice replace the image as a hard error.
            var cached = !!data.stale && !!data.has_frame;
            var msgEl = errorDiv.querySelector('.cam-error-msg');
            var btnEl = errorDiv.querySelector('.cam-refresh-btn');
            if (msgEl) {
              msgEl.textContent = cached
                ? ('Camera out of sync \u2014 last frame ' + frameAgeText(data.frame_age_seconds))
                : (data.error || 'Camera stream unavailable');
            }
            if (btnEl) {
              btnEl.style.display = 'inline-block';
              btnEl.onclick = function() {
                btnEl.disabled = true;
                btnEl.textContent = 'Refreshing…';
                fetch('/api/printers/' + encodeURIComponent(printerId) + '/camera-reconnect', {method: 'POST'})
                  .then(r => r.json())
                  .then(() => {
                    btnEl.disabled = false;
                    btnEl.textContent = 'Refresh';
                    // Re-check after reconnect.
                    setTimeout(function() { checkCameraStatus(printerId, slot); }, 2000);
                  })
                  .catch(() => {
                    btnEl.disabled = false;
                    btnEl.textContent = 'Refresh';
                  });
              };
            }
            errorDiv.className = 'cam-error' + (cached ? ' stale' : '');
            errorDiv.style.display = 'flex';
            errorDiv.style.alignItems = 'center';
            errorDiv.style.justifyContent = 'space-between';
            // The last good frame stays visible while out of sync — that is
            // the entire point of the server caching it.
            if (img) img.style.display = cached ? 'block' : 'none';
          }
        })
        .catch(() => {
          // Network error — leave the camera image as-is, don't show error.
        });
    }

    // ── Inline SVG icon set (Lucide/Heroicons stroke style) ──
    // Each returns a fixed viewBox="0 0 24 24" <svg> string that inherits its
    // color via currentColor and is sized by CSS (.temp-icon svg / button svg).
    // The skeleton markup (server-rendered first paint) inlines the SAME strings
    // literally so it matches renderCard byte-for-byte — keep them in sync.
    // One narrow, deliberate exception: the skeleton's chamber .temp-row is
    // always present (unconditional), while renderCard's is conditional on
    // p.has_chamber (see its data-chamber comment). SkeletonCards has no
    // per-printer data to condition on, and loadPrinters() replaces the
    // skeleton wholesale via innerHTML on the first fetch, so the mismatch
    // only ever exists for a single loading cycle before real per-printer
    // markup takes over — it's not a shape drift that updateCard() or a
    // later renderCard() call could ever observe. Don't "fix" this into a
    // bigger change (e.g. threading per-printer capability into
    // SkeletonCards) without a reason beyond byte-for-byte purity.
    const _svgOpen = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">';
    // Heated bed: a flat platform bar with heat waves rising beneath it.
    function svgBed() {
      return _svgOpen +
        '<line x1="4" y1="9" x2="20" y2="9"/>' +
        '<path d="M8 13c-1 1-1 2 0 3s1 2 0 3"/>' +
        '<path d="M12 13c-1 1-1 2 0 3s1 2 0 3"/>' +
        '<path d="M16 13c-1 1-1 2 0 3s1 2 0 3"/>' +
        '</svg>';
    }
    // Nozzle: a downward-narrowing extruder tip with a numbered badge so
    // nozzle 1/2/3 are unambiguous even at 14px.
    function svgNozzle(idx) {
      return _svgOpen +
        '<path d="M7 3h10l-1.5 9H8.5z"/>' +
        '<path d="M10.5 12l1.5 6 1.5-6"/>' +
        '<circle cx="18.5" cy="5.5" r="4.5" fill="var(--bg-card)"/>' +
        '<text x="18.5" y="8" text-anchor="middle" font-size="7" font-weight="700" stroke="none" fill="currentColor" font-family="-apple-system,sans-serif">' + idx + '</text>' +
        '</svg>';
    }
    // Chamber: an enclosure/box outline (the print enclosure). Not a heat source.
    function svgChamber() {
      return _svgOpen +
        '<rect x="4" y="6" width="16" height="14" rx="1"/>' +
        '<path d="M4 10h16"/>' +
        '</svg>';
    }
    function svgPause() {
      return _svgOpen + '<line x1="9" y1="5" x2="9" y2="19"/><line x1="15" y1="5" x2="15" y2="19"/></svg>';
    }
    function svgResume() {
      return _svgOpen + '<path d="M7 5l11 7-11 7z"/></svg>';
    }
    function svgCancel() {
      return _svgOpen + '<rect x="6" y="6" width="12" height="12" rx="1"/></svg>';
    }
    function svgSkip() {
      return _svgOpen + '<path d="M5 5l9 7-9 7z"/><line x1="18" y1="5" x2="18" y2="19"/></svg>';
    }
    function svgChevron(dir) {
      return dir === 'left'
        ? _svgOpen + '<path d="M15 6l-6 6 6 6"/></svg>'
        : _svgOpen + '<path d="M9 6l6 6-6 6"/></svg>';
    }
    // Online status dot: filled circle when online, hollow ring when offline.
    function svgStatusDot(online) {
      return online
        ? _svgOpen.replace('fill="none"', 'fill="currentColor"') + '<circle cx="12" cy="12" r="6"/></svg>'
        : _svgOpen + '<circle cx="12" cy="12" r="6"/></svg>';
    }
    // Bell icon for the header notification chip.
    function svgBell() {
      return _svgOpen +
        '<path d="M18 8a6 6 0 0 0-12 0c0 7-3 9-3 9h18s-3-2-3-9"/>' +
        '<path d="M13.73 21a2 2 0 0 1-3.46 0"/>' +
        '</svg>';
    }
    // Light bulb icon for the chamber light toggle.
    function svgLight() {
      return _svgOpen +
        '<path d="M9 18h6"/>' +
        '<path d="M10 22h4"/>' +
        '<path d="M15.09 14c.18-.98.65-1.74 1.41-2.5A4.65 4.65 0 0 0 18 8 6 6 0 0 0 6 8c0 1 .23 2.23 1.5 3.5A4.61 4.61 0 0 1 8.91 14"/>' +
        '</svg>';
    }

    // Editable target-temp input. Keeps the .target class so updateCard's
    // selector still finds it. On change, POSTs to the backend to set the
    // target temperature.
    function targetInput(printerId, sensor, value) {
      return '<input class="target" type="text" inputmode="decimal"' +
        ' value="' + escapeHtml(String(value)) + '"' +
        ' onchange="setTargetTemp(\'' + escapeJsString(printerId) + '\',\'' + escapeJsString(sensor) + '\',this.value)">';
    }

    // Set a new target temperature. POSTs to the backend and the live WS
    // update will reflect the new target once the printer acknowledges it.
    function setTargetTemp(printerId, sensor, value) {
      var temp = parseInt(value, 10);
      if (isNaN(temp) || temp < 0 || temp > 350) {
        console.log('setTargetTemp: invalid temperature', value);
        return;
      }
      var endpoint = '/api/printers/' + printerId + '/';
      if (sensor === 'bed') endpoint += 'bed-temp';
      else if (sensor === 'chamber') endpoint += 'chamber-temp';
      else endpoint += 'nozzle-temp'; // nozzle, nozzle1, nozzle2, etc.
      fetch(endpoint, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ temp: temp })
      }).then(function(r) { return r.json(); })
        .then(function(d) { if (d.error) console.error('setTargetTemp error:', d.error); })
        .catch(function(e) { console.error('setTargetTemp network error:', e); });
    }


    // AMS (Automatic Material System) section HTML — one shared helper used
    // by both renderCard() and updateCard() so the two paths never drift
    // (see K-053 for the documented history of exactly this class of drift).
    // Returns an empty string when there are no AMS units.
    function amsHtml(p) {
      var units = p.ams_units || [];
      if (units.length === 0) { return ''; }
      var activeTrayID = p.active_tray_id;

      var html = '<div class="ams-section" data-ams>' +
        '<div class="ams-label">AMS</div>';

      units.forEach(function(unit) {
        html += '<div class="ams-unit">';
        html += '<div class="ams-unit-id">Unit ' + unit.id + '</div>';

        // Humidity/temp meta — only on H2S AMS 2 Pro (P1S AMS 1 sends empty strings)
        if (unit.humidity !== '' || unit.temp !== '') {
          var meta = '';
          if (unit.humidity !== '') {
            meta += 'Humidity: ';
            if (unit.humidity_raw !== '') {
              // H2S AMS 2 Pro / X1: full humidity % available
              meta += unit.humidity + ' (' + unit.humidity_raw + '%)';
            } else {
              // P1S AMS 1: humidity index only (0–5 scale)
              meta += unit.humidity + '/5';
            }
          }
          if (unit.temp && unit.temp !== '' && parseFloat(unit.temp) !== 0) {
            if (meta) meta += ' / ';
            meta += unit.temp + '°C';
          }
          html += '<div class="ams-unit-meta">' + escapeHtml(meta) + '</div>';
        }

        html += '<div class="ams-tray-grid">';

        var trays = unit.trays || [];
        // Always render 4 slots (0–3). If the backend didn't send a slot,
        // show an empty placeholder.
        for (var i = 0; i < 4; i++) {
          var tray = null;
          for (var j = 0; j < trays.length; j++) { if (trays[j].index === i) { tray = trays[j]; break; } }

          // Compute global tray ID: (unitID * 4) + slotIndex
          var globalID = (unit.id * 4) + i;
          var isActive = globalID === activeTrayID;
          var cls = 'ams-tray';
          if (isActive) cls += ' active';

          if (!tray || (!tray.loaded && !tray.type)) {
            // Empty slot — .empty dims it so loaded spools read first
            html += '<div class="' + cls + ' empty">' +
              '<div class="ams-color empty"></div>' +
              '<div class="ams-tray-info"><div class="ams-tray-type">Empty</div></div>' +
              '</div>';
          } else {
            // Loaded tray — color swatch from RRGGBBAA hex
            var colorHex = tray.color ? '#' + tray.color.replace(/^#/, '') : '';
            var colorClass = tray.color ? 'ams-color' : 'ams-color empty';
            html += '<div class="' + cls + '">' +
              '<div class="' + colorClass + '"' + (colorHex ? ' style="background-color:' + colorHex + ';">' : '>') + '</div>' +
              '<div class="ams-tray-info">' +
              '<div class="ams-tray-type">' + escapeHtml(tray.type || 'Unknown') + '</div>' +
              (tray.remain >= 0 ? '<div class="ams-tray-remaining">' + Math.round((tray.remain / 1000) * 100) + '%</div>' : '') +
              '</div></div>';
          }
        }

        html += '</div></div>'; // close ams-tray-grid, ams-unit
      });

      // External spool tile (tray_now=254)
      if (activeTrayID === 254) {
        html += '<div class="ams-unit">' +
          '<div class="ams-unit-id">External</div>' +
          '<div class="ams-tray-grid">' +
          '<div class="ams-tray active external">' +
          '<div class="ams-color empty"></div>' +
          '<div class="ams-tray-info"><div class="ams-tray-type">External Spool</div></div>' +
          '</div>' +
          '<div class="ams-tray"><div class="ams-color empty"></div><div class="ams-tray-info"><div class="ams-tray-type">—</div></div></div>' +
          '<div class="ams-tray"><div class="ams-color empty"></div><div class="ams-tray-info"><div class="ams-tray-type">—</div></div></div>' +
          '<div class="ams-tray"><div class="ams-color empty"></div><div class="ams-tray-info"><div class="ams-tray-type">—</div></div></div>' +
          '</div></div>';
      }

      html += '</div>'; // close ams-section
      return html;
    }

    // U1 toolhead filament section HTML — the Snapmaker sibling of amsHtml()
    // above. A sibling rather than a variant because the grouping genuinely
    // differs: the U1 has one feeder channel per toolhead, not AMS units of
    // four trays, so there is no unit tier to render. Every visual piece
    // (grid, tray, swatch, empty styling, active highlight) is the same CSS.
    //
    // Like amsHtml(), this is one shared helper used by both renderCard() and
    // updateCard() so the two paths cannot drift (see K-053), and it returns an
    // empty string when the printer reported no channels at all.
    //
    // The channel-state test is a substring match, not a table of exact values:
    // the vendor's feeder state machine is only partly documented, and what a
    // live U1 was actually observed to report is load_finish / wait_insert /
    // unload_finish. Anything unrecognised falls through to the plain
    // loaded/empty rendering instead of being guessed at.
    function toolheadHtml(p) {
      var heads = p.toolheads || [];
      if (!heads.length) { return ''; }
      var active = (typeof p.active_toolhead === 'number') ? p.active_toolhead : -1;
      var loadingRe = /(feeding|prepare|homing|picking|heating|extruding|flushing)/i;
      var colorRe = /^[0-9a-fA-F]{6}([0-9a-fA-F]{2})?$/;

      var html = '<div class="toolhead-section" data-toolheads>' +
        '<div class="ams-label">Toolheads</div>' +
        '<div class="ams-unit"><div class="ams-tray-grid">';

      // Always four slots: T0-T3 exist on this machine whether or not the
      // printer had anything to say about each one, and a slot the driver never
      // filled is an empty channel, not a missing one.
      for (var i = 0; i < 4; i++) {
        var t = null;
        for (var j = 0; j < heads.length; j++) { if (heads[j].index === i) { t = heads[j]; break; } }

        var loading = !!(t && t.channel && loadingRe.test(t.channel));
        var errored = !!(t && t.error);
        var empty = !t || (!t.loaded && !loading && !errored);

        var cls = 'ams-tray';
        if (t && active === i) cls += ' active';
        if (empty) cls += ' empty';
        else if (errored) cls += ' error';
        else if (loading) cls += ' loading';

        html += '<div class="' + cls + '" data-toolhead="' + i + '">' +
          '<div class="ams-tray-id">T' + i + '</div>';

        if (empty) {
          // Same treatment as an empty AMS tray: the checkerboard swatch and a
          // dimmed slot, so the channels that do have filament read first.
          html += '<div class="ams-color empty"></div>' +
            '<div class="ams-tray-info"><div class="ams-tray-type">Empty</div></div>';
        } else {
          // The driver normalises colours to 6-or-8 hex digits; re-checking here
          // keeps a hand-pushed status from smuggling markup into a style
          // attribute, which is the same reason the swatch is not built by
          // string-concatenating the raw value.
          var raw = t.color ? String(t.color).replace(/^#/, '') : '';
          var colorHex = colorRe.test(raw) ? '#' + raw : '';
          var colorClass = colorHex ? 'ams-color' : 'ams-color empty';
          // A loaded channel whose material the RFID tag did not name is still a
          // loaded channel — say "Unknown", not "Empty".
          var name = loading ? 'Loading…'
            : (t.material ? escapeHtml(t.material) : (t.loaded ? 'Unknown' : 'Empty'));
          var sub = errored
            ? '<div class="ams-tray-remaining error" title="' + escapeHtml(t.channel || '') + '">Error: ' + escapeHtml(t.error) + '</div>'
            : (!loading && t.sub_type ? '<div class="ams-tray-remaining">' + escapeHtml(t.sub_type) + '</div>' : '');
          html += '<div class="' + colorClass + '"' + (colorHex ? ' style="background-color:' + colorHex + ';">' : '>') + '</div>' +
            '<div class="ams-tray-info">' +
            '<div class="ams-tray-type">' + name + '</div>' + sub +
            '</div>';
        }
        html += '</div>'; // close ams-tray
      }

      html += '</div></div>'; // close ams-tray-grid, ams-unit
      html += '</div>'; // close toolhead-section
      return html;
    }

    // The "out of sync" line: when the dashboard last actually heard from the
    // printer, plus the transport error that ended it. Rendered whenever the
    // server flags a status stale — the readings on the card are real, they
    // are just not current, and saying when they were current is the whole
    // point of showing them.
    //
    // How long ago, in coarse units. This used to be toLocaleTimeString(),
    // which prints a clock time: a printer that went dark eight days ago was
    // labelled "last seen 1:21:26 PM", reading as though it happened minutes
    // ago. Understating the age of frozen data is the one thing this label must
    // not do, because the age is how you tell a blip from an outage.
    function lastSeenText(ms) {
      if (!ms) return 'never reached';
      var secs = Math.round((Date.now() - ms) / 1000);
      if (secs < 0) secs = 0; // server/browser clock skew must not read as "in the future"
      if (secs < 60) return 'last seen ' + secs + 's ago';
      if (secs < 3600) return 'last seen ' + Math.floor(secs / 60) + 'm ago';
      if (secs < 86400) return 'last seen ' + Math.floor(secs / 3600) + 'h ' + Math.floor((secs % 3600) / 60) + 'm ago';
      var days = Math.floor(secs / 86400);
      return 'last seen ' + days + (days === 1 ? ' day ago' : ' days ago');
    }

    function staleText(p) {
      return 'Out of sync \u2014 ' + lastSeenText(p.last_update) + (p.stale_reason ? (' \u00b7 ' + p.stale_reason) : '');
    }

    // A dead cloud credential gets its own banner instead of reusing the
    // out-of-sync one, and it is worth being precise about why, because the two
    // look almost alike and behave nothing alike:
    //
    //   * An outage is somebody else's problem and resolves itself. An expired
    //     sign-in never resolves itself — only a human signing in again does.
    //     Saying "out of sync" for that is how a dead token sat unnoticed for
    //     eight days on real hardware.
    //   * It needs a link, and bannerHtml()/toggleBanner() are text-only by
    //     design (one escapes into markup, the other assigns textContent), so
    //     this has to own its own innerHTML.
    //
    // The stale banner is suppressed while this one shows: same fact, and two
    // banners stacked in a popover is noise.
    function authBannerText(p) {
      return 'Bambu Lab sign-in has expired' +
        (p.last_update ? (' \u2014 ' + lastSeenText(p.last_update)) : '') +
        '. The printer is probably fine; the dashboard just cannot see it any more.';
    }

    function authBannerInner(p) {
      return '<span>' + escapeHtml(authBannerText(p)) + '</span> ' +
        '<a class="auth-fix" href="/onboarding/bambu">Reconnect Bambu account</a>';
    }

    function authBannerHtml(p) {
      if (!p.auth_invalid) return '<div class="auth-banner" style="display:none;"></div>';
      return '<div class="auth-banner">' + authBannerInner(p) + '</div>';
    }

    function toggleAuthBanner(el, p) {
      if (!el) return;
      if (p.auth_invalid) {
        el.innerHTML = authBannerInner(p);
        el.style.display = '';
      } else {
        el.innerHTML = '';
        el.style.display = 'none';
      }
    }

    // "last seen 4m ago" is a duration, so it goes out of date on its own — and
    // a printer that has gone silent is precisely the one that will not push
    // another update to re-render the label. Without this a card would freeze
    // at "last seen 0s ago" for the whole life of the tab, which is the same
    // understatement of staleness that lastSeenText exists to avoid.
    function refreshNoticeAges() {
      Object.keys(window._printerCache).forEach(function(id) {
        const card = document.getElementById('printer-' + id);
        const p = window._printerCache[id];
        if (!card || !p) return;
        if (p.auth_invalid) {
          // Keep the sort tier honest: a print can fail (or a standing fault clear)
      // without the card ever being re-rendered.
      card.dataset.printFailed = p.print_failed ? '1' : '0';
      toggleAuthBanner(card.querySelector('.auth-banner'), p);
      toggleCloudBanner(card.querySelector('.cloud-banner'), p);
      syncTransportBadge(card, p);
        } else {
          const staleEl = card.querySelector('.stale-banner');
          if (staleEl && p.stale && staleEl.style.display !== 'none') {
            staleEl.textContent = staleText(p);
          }
        }
      });
    }

    // "via LAN" / "via cloud" — which path is carrying this printer right now.
    function transportBadgeHtml(p) {
      if (!p.transport) return '';
      const cls = p.transport === 'lan' ? 'transport-badge lan' : 'transport-badge';
      var via = p.transport === 'lan' ? 'the local network' : 'Bambu Lab cloud';
      return '<span class="' + cls + '" title="Status arrives via ' + via + '">' + escapeHtml(p.transport) + '</span>';
    }

    // Brings an already-rendered card's transport badge in line with a status
    // payload.
    //
    // renderCard() omits the element entirely for a printer with no transport
    // (a Snapmaker has one path, so a badge would be noise), which used to mean
    // the update paths could only rewrite a badge that was already there — and
    // so a printer whose transport only gets established after the page loaded
    // (the normal case at startup: transport is empty until a session connects,
    // and it changes again when one fails over) stayed badge-less until a reload.
    // Creating it here is what makes updateCard() agree with renderCard().
    function syncTransportBadge(card, p) {
      const group = card.querySelector('.card-status-group');
      if (!group) return;
      const badgeEl = group.querySelector('.transport-badge');
      if (!p.transport) {
        if (badgeEl) badgeEl.remove();
        return;
      }
      if (badgeEl) {
        badgeEl.textContent = p.transport;
        badgeEl.className = p.transport === 'lan' ? 'transport-badge lan' : 'transport-badge';
        return;
      }
      // Same position renderCard() puts it: first in the group, dot after it.
      group.insertAdjacentHTML('afterbegin', transportBadgeHtml(p));
    }

    // Cloud credential is dead but the printer is streaming locally.
    function cloudDegradedText(p) {
      return 'Bambu Lab sign-in has expired. This printer is still live over the ' +
        'local network; only remote (off-network) access is unavailable.';
    }

    function cloudBannerInner(p) {
      return '<span>' + escapeHtml(cloudDegradedText(p)) + '</span> ' +
        '<a class="auth-fix" href="/onboarding/bambu">Reconnect Bambu account</a>';
    }

    function cloudBannerHtml(p) {
      if (!p.cloud_degraded) return '<div class="cloud-banner" style="display:none;"></div>';
      return '<div class="cloud-banner">' + cloudBannerInner(p) + '</div>';
    }

    function toggleCloudBanner(el, p) {
      if (!el) return;
      if (p.cloud_degraded) {
        el.innerHTML = cloudBannerInner(p);
        el.style.display = '';
      } else {
        el.innerHTML = '';
        el.style.display = 'none';
      }
    }

    function renderCard(p) {
      const st = p.state || 'unknown';
      // A stale status keeps its own state colour (a printer that went
      // unreachable mid-print is still shown as printing, because it almost
      // certainly is) and gets the separate amber "out of sync" tag. Only a
      // genuinely offline printer with nothing cached goes gray.
      const stCls = (p.online || p.stale) ? st : 'offline';
      // While out of sync every command is a guess: the state on screen is a
      // snapshot, and the backend rejects commands to an offline printer
      // anyway (see requireMovementSafe). Better to grey them out than to let
      // the user press Cancel on a printer the dashboard cannot see.
      const cmdDisabled = !!p.stale;
      const progress = (p.progress * 100).toFixed(1);
      const timeStr = timeSummary(p);

      // Temperatures — null-safe with '---' fallback
      const bed = p.bed_temp !== null ? p.bed_temp.toFixed(1) : '?';
      const bedT = p.bed_target_temp !== null ? p.bed_target_temp.toFixed(1) : '--';
      const nozzle = p.nozzle_temp !== null ? p.nozzle_temp.toFixed(1) : '?';
      const nozzleT = p.nozzle_target_temp !== null ? p.nozzle_target_temp.toFixed(1) : '--';
      const chamberVal = p.chamber_temp !== null ? p.chamber_temp.toFixed(1) : '\u2014';
      const chamberT = p.chamber_target_temp != null ? p.chamber_target_temp.toFixed(1) : '--';

      // Online indicator: a dot, no label. Amber means "out of sync" — the
      // printer may well be running fine, it is the dashboard that cannot see
      // it — and the detail lives in the tooltip instead of taking a slot in
      // the header. Filled, like the online dot: unlike a plain offline card,
      // there is real data behind this one.
      const onlineDot = p.online
        ? '<span class="card-online yes" title="Online">' + svgStatusDot(true) + '</span>'
        : (p.auth_invalid
            // Red, not amber: a dropped link waits for the printer, a
            // locked-out dashboard waits for you.
            ? '<span class="card-online auth" title="' + escapeHtml(authBannerText(p)) + '">' + svgStatusDot(true) + '</span>'
            : (p.stale
                ? '<span class="card-online stale" title="' + escapeHtml(staleText(p)) + '">' + svgStatusDot(true) + '</span>'
                : '<span class="card-online" title="Offline">' + svgStatusDot(false) + 'Offline</span>'));

      // Notice popover — the plain error banner plus one dismissible HMS row per
      // (already server-filtered) hms_errors/hms_warnings entry, behind the
      // header bell rather than inline in the card body.
      //
      // The banner is shown when state is "error" and error_msg is non-empty,
      // and suppressed when it would only restate an HMS row (see
      // showErrorBanner()). Both it and .hms-list are always present in the DOM
      // (hidden rather than omitted) so renderCard() and updateCard() agree on
      // shape and a later WS update can refresh them while the popover is closed.
      // Built via the shared noticePopoverHtml()/hmsRowsHtml() helpers so this
      // can't drift from updateCard()'s copy (see K-053 for the documented
      // history of exactly this class of drift, and bannerHtml()/toggleBanner()
      // above for the existing guard on the plain error banner). Errors continue
      // to use error-banner/error_msg unchanged; HMS is a separate,
      // non-blocking, per-entry-dismissible channel.
      const noticePopover = noticePopoverHtml(p);

      // Sort tier needs to know whether an error is a dead job or a standing
      // fault, and reorderCard reads the DOM rather than a status object (same
      // reason it reads the state tag), so the distinction is stamped on the
      // card itself.
      return '<div class="card" id="printer-' + p.id + '" data-print-failed="' + (p.print_failed ? '1' : '0') + '">' +
        '<div class="card-header">' +
          '<h2>' + escapeHtml(p.name) + '</h2>' +
          '<span class="tag ' + stCls + '">' + st + '</span>' +
          noticeChipHtml(p) +
          '<span class="card-status-group">' + transportBadgeHtml(p) + onlineDot + '</span>' +
        '</div>' +
        noticePopover +
        '<div class="progress-section">' +
          '<div class="progress-bar"><div class="fill" style="width:' + progress + '%"></div></div>' +
          '<div class="progress-text"><span>' + progress + '%</span><span>' + timeStr + '</span></div>' +
        '</div>' +
        // Camera section — above temps, with placeholder when no streams
        (function() {
          if (!window._camerasServer) return '';
          const streams = p.camera_streams || [];
          if (streams.length === 0) {
            // Placeholder with reason based on printer type
            let reason = 'No camera feeds available.';
            if (p.type === 'bambu') {
              reason = 'Camera: add LAN IP and access code in printer settings.';
            } else if (p.type === 'snapmaker') {
              reason = 'Camera: ensure printer is reachable and has a webcam configured.';
            }
            return '<div class="camera-section" id="cam-section-' + p.id + '"><div class="camera-placeholder">' + reason + '</div></div>';
          }
          if (!window._cameraSlots) window._cameraSlots = {};
          if (window._cameraSlots[p.id] === undefined) window._cameraSlots[p.id] = 0;
          const idx = window._cameraSlots[p.id] % streams.length;
          const stream = streams[idx];
          const label = escapeHtml(stream.label);
          const rawUrl = stream.url;
          const interactiveUrl = escapeHtml(rawUrl.replace('/screen/snapshot', '/screen/'));
          const snapshotUrl = escapeHtml(rawUrl);
          const isTouchscreen = stream.type === 'touchscreen';
          let html = '<div class="camera-slot" id="cam-' + p.id + '-0" data-type="' + escapeHtml(stream.type) + '">';
          if (isTouchscreen) {
            // Touchscreen: use frame endpoint (buffered) to avoid progressive
            // rendering. Link opens the raw interactive screen in a new tab.
            var rawCameraUrl = rawUrl;
            var m = rawUrl.match(/[?&]url=([^&]+)/);
            if (m) rawCameraUrl = decodeURIComponent(m[1]);
            var frameUrl = '/api/camera/frame?url=' + encodeURIComponent(rawCameraUrl);
            html += '<a href="' + interactiveUrl + '" target="_blank" rel="noopener" title="Open touchscreen in new tab">';
            html += '<img src="' + frameUrl + '&_t=' + Date.now() + '" class="touchscreen-img" alt="' + label + '" loading="lazy" onload="this.closest(\'.camera-slot\').style.visibility=\'visible\'" onerror="this.closest(\'.camera-slot\').style.visibility=\'visible\';">';
            html += '</a>';
          } else {
            // Single frame with periodic refresh: no MJPEG streaming.
            // /api/camera/frame returns a single complete JPEG (or placeholder)
            // which the browser fully decodes before firing onload, so there
            // is never a blank/flash rendering frame. The setInterval refreshes
            // the src every 2s with a cache-busting param; the browser keeps
            // the old frame visible until the new one is decoded.
            // rawUrl is the proxied URL; extract the raw camera URL from it.
            var rawCameraUrl = rawUrl;
            var m = rawUrl.match(/[?&]url=([^&]+)/);
            if (m) rawCameraUrl = decodeURIComponent(m[1]);
            var frameUrl = '/api/camera/frame?url=' + encodeURIComponent(rawCameraUrl);
            html += '<img id="cam-' + p.id + '" src="' + frameUrl + '&_t=' + Date.now() + '" alt="' + label + '" style="display:block;width:100%;object-fit:contain;background:#000;" onload="this.closest(\'.camera-slot\').style.visibility=\'visible\';" onerror="this.closest(\'.camera-slot\').style.visibility=\'visible\';" data-frame-url="' + escapeHtml(frameUrl) + '">';
          }
          html += '<div class="cam-error" style="display:none;"><span class="cam-error-msg"></span><button class="cam-refresh-btn" title="Refresh camera" style="display:none;">Refresh</button></div>';
          // Prev/next only exist when there is actually something to flip to.
          // Two dead arrows on a single-feed printer read as a broken carousel
          // control, so the nav collapses to just the centred label.
          const multiCam = streams.length > 1;
          html += '<div class="camera-nav' + (multiCam ? '' : ' solo') + '">';
          if (multiCam) html += '<button class="cam-prev" onclick="cameraFlip(\'' + escapeJsString(p.id) + '\',-1)">' + svgChevron('left') + '</button>';
          html += '<span class="cam-label">' + label + '</span>';
          if (multiCam) html += '<button class="cam-next" onclick="cameraFlip(\'' + escapeJsString(p.id) + '\',1)">' + svgChevron('right') + '</button>';
          html += '</div></div>';
          return '<div class="camera-section" id="cam-section-' + p.id + '">' + html + '</div>';
        })() +
        // Control buttons — moved below camera for better layout
        '<div class="controls">' +
          '<button onclick="cmd(\'' + escapeJsString(p.id) + '\',\'pause\')" ' + (st !== 'printing' || cmdDisabled ? 'disabled' : '') + '>' + svgPause() + 'Pause</button>' +
          '<button onclick="cmd(\'' + escapeJsString(p.id) + '\',\'resume\')" class="btn-resume" ' + (st !== 'paused' || cmdDisabled ? 'disabled' : '') + '>' + svgResume() + 'Resume</button>' +
          '<button onclick="cmd(\'' + escapeJsString(p.id) + '\',\'cancel\')" class="danger" ' + ((st !== 'printing' && st !== 'paused') || cmdDisabled ? 'disabled' : '') + '>' + svgCancel() + 'Cancel</button>' +
          '<button onclick="openSkipModal(\'' + escapeJsString(p.id) + '\')" class="btn-skip" ' + (st !== 'printing' || cmdDisabled ? 'disabled' : '') + '>' + svgSkip() + 'Skip Object</button>' +
        '</div>' +
        // Everything below the always-visible summary lives in one wrapper, so
        // the compact zoom level is a single display:none rather than a list of
        // per-section rules that a future section could silently escape.
        '<div class="card-detail">' +
        '<div class="temps">' +
        // Bed row
          '<span class="temp-row">' +
            '<span class="label"><span class="temp-icon bed">' + svgBed() + '</span>Bed:</span>' +
            '<span class="temp-values"><span class="val">' + bed + '°C</span>' + targetInput(p.id, 'bed', bedT) + '</span>' +
          '</span>' +
        // Primary nozzle (tool0)
          '<span class="temp-row">' +
            '<span class="label"><span class="temp-icon nozzle">' + svgNozzle(1) + '</span>Nozzle 1:</span>' +
            '<span class="temp-values"><span class="val">' + nozzle + '°C</span>' + targetInput(p.id, 'nozzle', nozzleT) + '</span>' +
          '</span>' +
        // Extra nozzles (tool1+)
          (p.nozzle_temps || []).filter(function(nt) { return nt.index > 0; }).map(function(nt) {
            const actualStr = nt.actual !== null ? nt.actual.toFixed(1) : '?';
            const targetStr = nt.target !== null ? nt.target.toFixed(1) : '?';
            return '<span class="temp-row">' +
              '<span class="label"><span class="temp-icon nozzle">' + svgNozzle(nt.index + 1) + '</span>Nozzle ' + (nt.index + 1) + ':</span>' +
              '<span class="temp-values"><span class="val">' + actualStr + '°C</span>' + targetInput(p.id, 'nozzle' + nt.index, targetStr) + '</span>' +
            '</span>';
          }).join('') +
          // Chamber — only rendered for printers with a chamber heater
          // (p.has_chamber). ChamberTemp being null is not a reliable
          // signal (it just means "not reported this cycle"), so the
          // server-side HasChamber capability flag drives this instead.
          // The data-chamber marker lets updateCard() look this row up
          // directly rather than positionally.
          (p.has_chamber ?
            '<span class="temp-row" data-chamber>' +
              '<span class="label"><span class="temp-icon chamber">' + svgChamber() + '</span>Chamber:</span>' +
              '<span class="temp-values"><span class="val">' + chamberVal + '°C</span>' + targetInput(p.id, 'chamber', chamberT) + '</span>' +
            '</span>'
          : '') +
          // Light toggle — CSS switch in the temps section (not a button).
          // The data-light marker lets updateCard() find it directly.
          '<span class="light-row" data-light>' +
            '<span class="label"><span class="temp-icon">' + svgLight() + '</span>Light</span>' +
            '<span class="temp-values"><label class="toggle"><input type="checkbox" onchange="toggleLight(\'' + escapeJsString(p.id) + '\')" ' + (p.light_on === true ? 'checked' : '') + (cmdDisabled ? ' disabled' : '') + '><span class="slider"><span class="thumb">' + (p.light_on === true ? 'on' : p.light_on === false ? 'off' : '\u2014') + '</span></span></label></span>' +
          '</span>' +
        '</div>' +
        jobMetaHtml(p) +
        // AMS section — always in DOM (empty string when no AMS units) so
        // renderCard()/updateCard() agree on shape. The data-ams marker
        // lets updateCard() find/replace it directly.
        '<div class="bottom-sections">' +
        amsHtml(p) +
        // Toolhead filament section (U1) — like the AMS block above it, always
        // present in the DOM, as a hidden placeholder when this printer has no
        // channels to show, so renderCard() and updateCard() agree on the
        // card's shape and updateCard() always has an element to fill in.
        (toolheadHtml(p) || '<div class="toolhead-section" style="display:none;"></div>') +
        '<details class="move-section-collapsible">' +
        '<summary class="move-section-summary">Movement Controls</summary>' +
        moveSectionHtml(p) +
      '</details>' +
      '</div>' +
      '</div>' +
        '<button class="skipped-badge" id="skipped-badge-' + p.id + '" onclick="openSkipModal(\'' + escapeJsString(p.id) + '\')" style="display:none;"></button>' +
        skipModalHtml(p.id) +
        zJogModalHtml(p.id) +
      '</div>';
    }

    // movementSafeStates mirrors the backend's movementSafeStates map in
    // server.go: the printer states in which a jog or a homing sequence is
    // physically safe. "complete" is included because a finished print has
    // already parked the toolhead — it is physically the same situation as
    // "idle" — and Bambu P1-series delta reports routinely omit gcode_state,
    // which leaves State latched at "complete" for as long as the printer
    // sits between prints. Keep the two lists in sync.
    const MOVEMENT_SAFE_STATES = ['idle', 'complete'];

    // canMove reports whether jog/Home All should be enabled for a printer.
    // Single source of truth shared by moveSectionHtml() (initial render) and
    // updateCard() (live updates) so the two can't drift.
    function canMove(p) {
      return !!p.online && MOVEMENT_SAFE_STATES.indexOf(p.state || 'unknown') !== -1;
    }

    // Movement pad: step-size selector + X/Y/Z jog buttons + Home All.
    // Buttons are enabled only when the printer is online and in a
    // movement-safe state (moving the toolhead mid-print risks crashing it
    // into the print) — mirrors the st !== 'printing' disabled-ternary
    // convention already used for pause/resume/cancel/skip above, gated on
    // moveDisabled here instead.
    // This is a UX nicety only: the backend's requireMovementSafe is the
    // real enforcement (see server.go), so the exact disabled condition here
    // doesn't need to be perfectly authoritative — just a reasonable mirror.
    function moveSectionHtml(p) {
      const moveDisabled = !canMove(p);
      const dis = moveDisabled ? 'disabled' : '';
      const safeId = escapeJsString(p.id);
      return '<div class="move-section" id="move-section-' + p.id + '">' +
        '<div class="move-header">' +
          '<span class="label">Step size</span>' +
          '<select class="step-select" id="step-select-' + p.id + '">' +
            '<option value="0.1">0.1 mm</option>' +
            '<option value="1">1 mm</option>' +
            '<option value="10">10 mm</option>' +
            '<option value="100">100 mm</option>' +
          '</select>' +
        '</div>' +
        '<div class="jog-pad">' +
          '<button class="jog-x-minus" onclick="jog(\'' + safeId + '\',\'x\',-1)" ' + dis + '>X &#8592;</button>' +
          '<button class="jog-y-plus" onclick="jog(\'' + safeId + '\',\'y\',1)" ' + dis + '>Y &#8593;</button>' +
          '<button class="jog-y-minus" onclick="jog(\'' + safeId + '\',\'y\',-1)" ' + dis + '>Y &#8595;</button>' +
          '<button class="jog-x-plus" onclick="jog(\'' + safeId + '\',\'x\',1)" ' + dis + '>X &#8594;</button>' +
          '<span class="jog-spacer"></span>' +
          '<button class="jog-z-minus" onclick="jog(\'' + safeId + '\',\'z\',-1)" ' + dis + '>Z &#8593;</button>' +
          '<button class="jog-z-plus" onclick="jog(\'' + safeId + '\',\'z\',1)" ' + dis + '>Z &#8595;</button>' +
        '</div>' +
        '<button class="btn-home-all" onclick="homeAll(\'' + safeId + '\')" ' + dis + '>Home All</button>' +
      '</div>';
    }

    // Skip-object confirmation modal markup for one printer card. Always
    // rendered (hidden via display:none) alongside the card, mirroring the
    // always-in-DOM pattern used by the error/warning banners above — it's
    // fixed-positioned, so its place in the DOM tree doesn't matter for
    // layout, only that it exists once per printer.
    function skipModalHtml(id) {
      var safeId = escapeJsString(id);
      return '<div class="skip-modal" id="skip-modal-' + id + '" style="display:none">' +
        '<div class="skip-modal-overlay" onclick="closeSkipModal(\'' + safeId + '\')"></div>' +
        '<div class="skip-modal-content">' +
          '<h3>Skip Object</h3>' +
          '<p>Skip the current object? This cannot be undone for this print.</p>' +
          '<div class="skipped-list" id="skipped-list-' + id + '"></div>' +
          '<div class="skip-modal-actions">' +
            '<button class="btn-skip-confirm" onclick="confirmSkip(\'' + safeId + '\')">Skip Object</button>' +
            '<button class="btn-skip-cancel" onclick="closeSkipModal(\'' + safeId + '\')">Cancel</button>' +
          '</div>' +
        '</div>' +
      '</div>';
    }

    // Z-axis jog confirmation modal markup for one printer card. Mirrors
    // skipModalHtml() exactly (always-in-DOM, hidden via display:none,
    // overlay-click-to-cancel) since both are "confirm before a physically
    // consequential action" dialogs. The message text, button text, and
    // button onclick are all filled in by openZJogModal() right before the
    // modal is shown, since the delta/body/homed state is only known at
    // click time.
    function zJogModalHtml(id) {
      var safeId = escapeJsString(id);
      return '<div class="zjog-modal" id="zjog-modal-' + id + '" style="display:none">' +
        '<div class="zjog-modal-overlay" onclick="closeZJogModal(\'' + safeId + '\')"></div>' +
        '<div class="zjog-modal-content">' +
          '<h3 id="zjog-modal-title-' + id + '">Move Z axis?</h3>' +
          '<p id="zjog-modal-text-' + id + '"></p>' +
          '<div class="zjog-modal-actions">' +
            '<button class="btn-zjog-confirm" id="zjog-modal-confirm-' + id + '">Move Z</button>' +
            '<button class="btn-zjog-cancel" onclick="closeZJogModal(\'' + safeId + '\')">Cancel</button>' +
          '</div>' +
        '</div>' +
      '</div>';
    }

    function formatTime(sec) {
      const h = Math.floor(sec / 3600);
      const m = Math.floor((sec % 3600) / 60);
      return h + 'h ' + m + 'm';
    }

    // How long ago the server last got a camera frame, in the coarse units a
    // "last frame …" label wants. Unknown age reads as unknown rather than as
    // "0s ago", which would falsely imply a fresh frame.
    function frameAgeText(secs) {
      if (secs === null || secs === undefined || secs < 0) return 'unknown age';
      if (secs < 60) return secs + 's ago';
      if (secs < 3600) return Math.floor(secs / 60) + 'm ago';
      return Math.floor(secs / 3600) + 'h ' + Math.floor((secs % 3600) / 60) + 'm ago';
    }

    // Build the time text shown beside the percentage, as "remaining / total".
    //
    // The numbers come from the driver, never from a guess: Bambu reports
    // remaining_time (mc_remaining_time) plus an elapsed_time the server
    // measures itself, so its total is the two summed; Snapmaker/Moonraker
    // reports elapsed_time (print_duration) plus a total_time parsed from the
    // slicer estimate the app embeds in the G-code filename, and derives
    // remaining from those. Hence, in order of preference:
    //   remaining + total    ->  remaining / total
    //   remaining only       ->  remaining / (remaining + elapsed)
    //   total only           ->  (total - elapsed) / total
    //   elapsed only         ->  the bare elapsed time, with no total claimed
    //   nothing              ->  nothing to show
    // An elapsed_time of 0 always means "unknown" (a driver that never saw the
    // job start, e.g. right after a dashboard restart mid-print), never "just
    // started" — so that case degrades to the bare remaining time instead of a
    // meaningless "1h 20m / 1h 20m".
    //
    // There used to be a fifth rule here that extrapolated a total as
    // elapsed / progress when only elapsed was known. It was wrong in the
    // direction that matters: progress is coarse and lags early in a long job,
    // so a 16h 33m print displayed "17h 43m / 19h 59m" at 2.4% — a number no
    // slicer ever produced, which read as the dashboard lying. Showing the
    // honest elapsed time with no total is better than an invented total.
    function timeSummary(p) {
      const remaining = p.remaining_time > 0 ? p.remaining_time : 0;
      const elapsed = p.elapsed_time > 0 ? p.elapsed_time : 0;
      const total = p.total_time > 0 ? p.total_time : 0;
      if (remaining > 0) {
        if (total > 0) return formatTime(remaining) + ' / ' + formatTime(total);
        return elapsed > 0
          ? formatTime(remaining) + ' / ' + formatTime(remaining + elapsed)
          : formatTime(remaining);
      }
      if (total > 0) {
        return formatTime(Math.max(0, total - elapsed)) + ' / ' + formatTime(total);
      }
      if (elapsed > 0) return formatTime(elapsed);
      return '';
    }

    function escapeHtml(s) {
      if (!s) return '';
      return s.replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;');
    }

    // Escape a value for safe embedding inside a single-quoted JS string
    // literal that itself sits inside an HTML attribute (e.g. onchange="...").
    // Must neutralize both the JS string-literal boundary (backslash, single
    // quote) and the HTML attribute boundary (&, <, >, ") — values here (like
    // printer id / sensor name) are not guaranteed quote/backslash-free.
    function escapeJsString(s) {
      if (!s) return '';
      return escapeHtml(String(s).replace(/\\/g,'\\\\').replace(/'/g,"\\'"));
    }

    // Builds one HTML banner element string. Shared by renderCard()'s plain
    // error-banner so it stays consistent across the initial render (see
    // K-053 for the documented history of this class of drift — HMS rows
    // below follow the same shared-helper precedent via hmsRowsHtml()).
    // Always emits the element (hidden via display:none when not visible)
    // rather than omitting it, so renderCard()/updateCard() agree on shape
    // and a later WS update can find + toggle it without a full card rebuild.
    function bannerHtml(cls, visible, text) {
      return '<div class="' + cls + '"' + (visible ? '' : ' style="display:none;"') + '>' + escapeHtml(text || '') + '</div>';
    }

    // Shows/hides an already-in-DOM banner element and sets its text. Used
    // by the error-banner toggle logic in updateCard().
    //
    // The text goes through textContent, not innerHTML, so it must NOT be
    // escaped first — escaping it would render a literal "&quot;" wherever a
    // driver's message contains a quoted URL, which is exactly what a Go
    // http error looks like ("Get \"http://host/api\": context deadline
    // exceeded"). bannerHtml() escapes because it builds a markup string;
    // this path builds none.
    function toggleBanner(el, visible, text) {
      if (!el) return;
      if (visible) {
        el.textContent = text || '';
        el.style.display = '';
      } else {
        el.style.display = 'none';
      }
    }

    // The display text for one HMS entry: the human-readable message with the
    // raw code appended in parens, or just the code when no message was found.
    // Mirrors the Go-side hmsEntrySummary() in bambu/parser.go exactly (same
    // preference, same format) — that function is what builds ErrorMsg when
    // HMS is the only thing tripping the error state, so keeping this byte-
    // identical is what makes hmsErrorSummary() a reliable dedupe test.
    function hmsEntryText(entry) {
      return entry.message ? (entry.message + ' (' + entry.code + ')') : entry.code;
    }

    // Rebuilds the exact ErrorMsg the Bambu backend composes when HMS errors
    // are the only thing in the error state (see client.go's handleReport:
    // it joins each hms_errors entry's hmsEntrySummary with "; "). Used by
    // showErrorBanner() to detect that the plain error banner would merely
    // restate the dismissible HMS rows below it.
    function hmsErrorSummary(errors) {
      return (errors || []).map(hmsEntryText).join('; ');
    }

    // Whether the plain error banner has anything unique to say.
    //
    // The banner and the HMS rows are two independent channels that often
    // carry the same text: when HMS is the only thing tripping state=error,
    // the backend sets ErrorMsg to the joined HMS error summaries, so the
    // banner rendered the first fatal entry a second time — an undismissable
    // duplicate of the dismissible row right below it. Suppress the banner in
    // exactly that case and let the HMS rows carry it. Every other error
    // source (print_error=…, MQTT connect/disconnect, Snapmaker poll
    // failures) has no matching HMS row, so it keeps the banner as before.
    function showErrorBanner(p) {
      if ((p.state || 'unknown') !== 'error' || !p.error_msg) return false;
      // A rejected credential surfaces as State="error" when the printer has
      // never reported anything (there is no last-known-good to freeze), and
      // the driver puts the same sentence in ErrorMsg that the auth banner is
      // already rendering with a link attached. Two red banners for one cause
      // is noise, and the one without the fix in it is the worse one to keep.
      if (p.auth_invalid) return false;
      const errors = p.hms_errors || [];
      if (errors.length && hmsErrorSummary(errors) === p.error_msg) return false;
      return true;
    }

    // The inner content of the job-meta line (filename · Layer n / m). Parts
    // that have no data are omitted entirely rather than rendered as a
    // placeholder, so a printer with neither shows one blank reserved line
    // instead of two dashes or a lone leading separator. Split from the wrapper
    // so updateCard() can refresh just the inside of the existing element.
    // Shared by renderCard() and updateCard() so the two paths agree on shape.
    function jobMetaInnerHtml(p) {
      const parts = [];
      if (p.current_file) parts.push('<span class="filename">' + escapeHtml(p.current_file) + '</span>');
      if (p.total_layers > 0) parts.push('<span class="layer-info">Layer ' + p.current_layer + ' / ' + p.total_layers + '</span>');
      return parts.length ? parts.join('<span class="meta-sep">\u00b7</span>') : '\u00a0';
    }

    function jobMetaHtml(p) {
      return '<div class="job-meta">' + jobMetaInnerHtml(p) + '</div>';
    }

    // Builds the notice popover for one card: the (possibly hidden) error
    // banner, the (possibly hidden) out-of-sync banner, and the HMS row list,
    // behind the header bell. Notices no longer
    // sit inline — the card body keeps its stable shape and the entries are read
    // from here at either zoom level. Always rendered (hidden until opened) so
    // renderCard() and updateCard() agree on shape, and so updateCard() can
    // refresh its contents while it is closed. Shared-helper precedent as
    // bannerHtml()/hmsRowsHtml() (see K-053).
    //
    // The out-of-sync notice sits here rather than inline in the card body for
    // the same reason the error banner does: compact zoom hides the body, and an
    // outage is exactly the kind of thing you need to see when scanning a whole
    // fleet at arm's length. The header dot goes amber too, and the bell counts
    // this as one of its notifications (see refreshNoticeChip).

    // Advisories are passed through to hmsRowsHtml() alongside errors and
    // warnings: they render as non-dismissible .hms-row entries, so the bell's
    // DOM-derived count picks them up without any extra bookkeeping here.
    function noticePopoverHtml(p) {
      return '<div class="notice-popover" id="notices-' + escapeJsString(p.id) + '">' +
        '<div class="notice-popover-head"><span>Notifications</span>' +
        '<button class="notice-close" type="button" title="Close" ' +
        'onclick="toggleNotices(\'' + escapeJsString(p.id) + '\', false)">\u00d7</button></div>' +
        '<div class="notice-popover-inner">' +
          bannerHtml('error-banner', showErrorBanner(p), p.error_msg) +
          // The auth banner replaces the generic out-of-sync one: a rejected
          // credential is an outage with a named cause and a fix, so it gets
          // the louder treatment and the link rather than a footnote. Hidden
          // rather than omitted, like every other banner here — if it were left
          // out of the DOM whenever auth_invalid is set, a later update that
          // clears the credential but is still stale would find no element to
          // toggle back on and the notice would be unreachable until a reload.
          bannerHtml('stale-banner', !!p.stale && !p.auth_invalid,
            (p.stale && !p.auth_invalid) ? staleText(p) : '') +
          authBannerHtml(p) +
          cloudBannerHtml(p) +
          '<div class="hms-list">' + hmsRowsHtml(p.id, p.hms_errors || [],
            p.hms_warnings || [], p.advisories || []) + '</div>' +
        '</div></div>';
    }

    // The header bell. Always rendered and hidden when empty, so renderCard()
    // and updateCard() agree on shape (same always-in-DOM precedent as
    // .error-banner). It lives in .card-header because that is the one region
    // compact zoom never hides — without it, "this printer has things you
    // haven't read" is invisible in exactly the mode used to scan a whole fleet.
    function noticeChipHtml(p) {
      return '<button class="notice-chip" type="button" style="display:none;" ' +
        'aria-expanded="false" title="Notifications" ' +
        'onclick="toggleNotices(\'' + escapeJsString(p.id) + '\')">' +
        svgBell() + '<span class="notice-count"></span></button>';
    }

    // Recomputes the chip from what is actually in the card's DOM rather than
    // from p, so a Dismiss click that removes a row directly (no re-render)
    // still leaves the count correct.
    function refreshNoticeChip(card) {
      const chip = card.querySelector('.notice-chip');
      if (!chip) return;
      const banner = card.querySelector('.error-banner');
      const bannerShown = !!banner && banner.style.display !== 'none';
      // An outage is a notice but not a fault: it counts toward the bell, and
      // deliberately does NOT count toward the fatal test below, so the chip stays
      // quiet amber rather than going red and shaking over a Wi-Fi dropout.
      const staleEl = card.querySelector('.stale-banner');
      const staleShown = !!staleEl && staleEl.style.display !== 'none';
      // The expired-sign-in notice. It replaces the out-of-sync banner rather
      // than stacking next to it, so the two can never double-count one outage.
      const authEl = card.querySelector('.auth-banner');
      const authShown = !!authEl && authEl.style.display !== 'none';
      // Cloud-dead-but-LAN-live: counts as a notice, and like a plain outage it
      // is deliberately NOT fatal, so the bell stays quiet blue rather than red.
      const cloudEl = card.querySelector('.cloud-banner');
      const cloudShown = !!cloudEl && cloudEl.style.display !== 'none';
      const rows = card.querySelectorAll('.hms-row');
      const count = (bannerShown ? 1 : 0) + (staleShown ? 1 : 0) + (authShown ? 1 : 0) + (cloudShown ? 1 : 0) + rows.length;
      const label = chip.querySelector('.notice-count');
      if (label) label.textContent = count;
      chip.style.display = count > 0 ? '' : 'none';
      // Fatal beats warning: red, and shaking, only when something fatal is
      // present. Warnings alone get the quiet amber chip.
      const fatal = bannerShown || !!card.querySelector('.hms-row.hms-error');
      // A dead credential stops the whole integration working, so it earns the
      // red bell — but it is a standing condition, not an event, so it does not
      // join the shake. A bell that wobbles forever is noise by day two.
      chip.classList.toggle('has-error', fatal || authShown);
      chip.classList.toggle('shake', fatal);
      chip.setAttribute('aria-label', count + (count === 1 ? ' notification' : ' notifications'));
    }

    // Opens/closes a card's notice popover.
    //
    // Positioning is measured here rather than expressed in CSS because both the
    // offset and the height limit are relative to the card's own box, whose size
    // flex layout only settles at runtime. top sits just under the header and
    // max-height is exactly the distance left down to the card's bottom padding
    // edge, so the popover grows with its content and only starts scrolling once
    // it would have overflowed the cell — which is the whole point of anchoring it
    // to the cell rather than the viewport. left/right reuse the card's own
    // padding so the popover lines up with the card's content column at every
    // breakpoint (padding changes at >=1200px).
    function positionNoticePopover(card, pop) {
      const cardRect = card.getBoundingClientRect();
      const header = card.querySelector('.card-header');
      const headerRect = header ? header.getBoundingClientRect() : cardRect;
      const cs = window.getComputedStyle(card);
      pop.style.left = cs.paddingLeft;
      pop.style.right = cs.paddingRight;
      pop.style.top = (headerRect.bottom - cardRect.top + 8) + 'px';
      const room = cardRect.bottom - headerRect.bottom
        - (parseFloat(cs.paddingBottom) || 0) - 8;
      pop.style.maxHeight = Math.max(120, Math.floor(room)) + 'px';
    }

    function toggleNotices(printerId, force) {
      var card = document.getElementById('printer-' + printerId);
      if (!card) return;
      var pop = card.querySelector('.notice-popover');
      if (!pop) return;
      var open = (typeof force === 'boolean') ? force : !pop.classList.contains('open');
      // Measured before the class flip: max-height has to be in place while the
      // popover is still display:none, otherwise it first paints full-height.
      if (open) {
        // The age text only refreshes on a server push, and a silent printer
        // pushes nothing, so re-render it at the moment the reader asks.
        refreshNoticeAges();
        positionNoticePopover(card, pop);
      }
      pop.classList.toggle('open', open);
      var chip = card.querySelector('.notice-chip');
      if (chip) chip.setAttribute('aria-expanded', open ? 'true' : 'false');
    }

    // Click anywhere outside a popover closes it; Escape closes all of them.
    // Checked against the chip too so the bell's own click is not immediately
    // undone by the same event reaching the document.
    document.addEventListener('click', function (ev) {
      var t = ev.target;
      if (t && t.closest && (t.closest('.notice-popover') || t.closest('.notice-chip'))) return;
      document.querySelectorAll('.notice-popover.open').forEach(function (pop) {
        pop.classList.remove('open');
        var card = pop.closest('.card');
        var chip = card ? card.querySelector('.notice-chip') : null;
        if (chip) chip.setAttribute('aria-expanded', 'false');
      });
    });
    document.addEventListener('keydown', function (ev) {
      if (ev.key !== 'Escape') return;
      document.querySelectorAll('.notice-popover.open').forEach(function (pop) {
        pop.classList.remove('open');
      });
    });
    // The popover's box is pinned to its card's, so a grid reflow moves or
    // resizes it. Re-measure rather than let it hang past the cell.
    window.addEventListener('resize', function () {
      document.querySelectorAll('.notice-popover.open').forEach(function (pop) {
        var card = pop.closest('.card');
        if (card) positionNoticePopover(card, pop);
      });
    });

    // Per-card derived state that can only be known by inspecting the live DOM
    // rather than the status payload: the bell's count/severity, and keeping an
    // open popover sized to its card.
    function refreshCardOverlays(card) {
      refreshNoticeChip(card);
      var pop = card.querySelector('.notice-popover');
      if (pop && pop.classList.contains('open')) positionNoticePopover(card, pop);
    }

    function refreshAllOverlays() {
      document.querySelectorAll('.card').forEach(refreshCardOverlays);
    }

    // The two sentences that make dismissal honest, in one place so the button
    // tooltip and the popover footnote cannot drift into saying different
    // things. Both state the same fact: dismissal is local to this dashboard.
    var HMS_DISMISS_TITLE = 'Hides this notice on this dashboard only \u2014 the printer ' +
      'keeps reporting it.';
    var HMS_DISMISS_NOTE = 'Dismiss hides the notice here only; it does not clear ' +
      'anything on the printer.';

    // Builds one HMS entry's row markup: severity styling, the entry text
    // (code rendered dimmer than the message via .hms-code), and a Dismiss
    // button carrying enough data (printer id + HMS code) for a click handler
    // to call POST /api/printers/{id}/hms/dismiss.
    //
    // The button's title is load-bearing, not decoration: the Bambu protocol has
    // no command that clears or acknowledges an HMS entry, so dismissal hides
    // the row on this dashboard and nothing more. Without saying so, a user who
    // dismisses a latched maintenance notice and sees it again after a redeploy
    // (or, before the stickiness fix, after the next status push) has no way to
    // tell "the printer is still reporting it" from "my dismissal did not work".
    function hmsRowHtml(printerId, entry, severityCls) {
      const code = '<span class="hms-code">(' + escapeHtml(entry.code) + ')</span>';
      const text = entry.message ? (escapeHtml(entry.message) + ' ' + code) : code;
      return '<div class="hms-row ' + severityCls + '" data-hms-code="' + escapeHtml(entry.code) + '">' +
        '<span class="hms-text">' + text + '</span>' +
        '<button class="hms-dismiss" type="button" title="' + HMS_DISMISS_TITLE + '" data-printer-id="' + escapeHtml(printerId) + '" data-hms-code="' + escapeHtml(entry.code) + '" onclick="dismissHms(\'' + escapeJsString(printerId) + '\',\'' + escapeJsString(entry.code) + '\')">Dismiss</button>' +
      '</div>';
    }

    // Builds one advisory row: same warning styling as an HMS warning (both
    // are non-blocking) but deliberately WITHOUT a Dismiss button. An HMS
    // warning can be acknowledged away; an advisory is a condition the
    // printer re-asserts on every full status push until the underlying
    // problem is actually fixed (a degraded SD card, say), so a Dismiss
    // control would only promise something the server can't honour.
    function advisoryRowHtml(entry) {
      const text = entry.message ? (entry.message + ' (' + entry.code + ')') : entry.code;
      return '<div class="hms-row hms-warning" data-advisory-source="' + escapeHtml(entry.source || '') + '">' +
        '<span class="hms-text">' + escapeHtml(text) + '</span>' +
      '</div>';
    }

    // Builds the full per-entry HMS row list for one printer card: errors
    // first (severity fatal/serious, styled via .hms-error), then warnings
    // (everything else, styled via .hms-warning) — same bucketing the server
    // already applied via hms_errors/hms_warnings (see bambu/parser.go's
    // splitHMS()). Advisories are appended last: they are the same
    // non-blocking class as warnings but arrive outside the printer's health
    // array (see printers.Advisory), so they render after the health events
    // that more directly describe what the printer is doing right now.
    //
    // Single shared helper used by both renderCard() (initial markup, wrapped
    // in the always-in-DOM .hms-list container) and updateCard() (innerHTML
    // replacement of that same container) so the two rendering paths can't
    // drift out of sync (see K-053 for the documented history of exactly this
    // class of drift, and bannerHtml()/toggleBanner() above for the precedent
    // this follows).
    //
    // When there is at least one dismissible row, the helper also emits the
    // one-line note explaining what dismissing one actually does. It counts
    // only errors and warnings, not advisories: an advisory has no Dismiss
    // button to explain (see advisoryRowHtml), so annotating a popover holding
    // nothing else would describe a control that is not there.
    function hmsRowsHtml(printerId, errors, warnings, advisories) {
      const rows = (errors || []).map(function(e) { return hmsRowHtml(printerId, e, 'hms-error'); }).join('') +
        (warnings || []).map(function(e) { return hmsRowHtml(printerId, e, 'hms-warning'); }).join('') +
        (advisories || []).map(function(e) { return advisoryRowHtml(e); }).join('');
      const dismissible = (errors || []).length + (warnings || []).length;
      return dismissible > 0
        ? rows + '<div class="hms-note">' + HMS_DISMISS_NOTE + '</div>'
        : rows;
    }

    function cmd(id, action) {
      fetch('/api/printers/' + id + '/' + action, { method: 'POST' })
        .then(r => r.json())
        .then(d => { if (d.status !== 'ok') alert(d.error || 'Command failed'); })
        .catch(() => alert('Network error'));
    }

    // homeAll sends G28 (home all axes). No confirmation — homing is the
    // safe/recovery action here, not the risky one (see jog()'s Z-axis
    // confirmation below). Mirrors cmd()'s fetch/error-handling shape; the
    // backend responds 409 if the printer isn't idle/online right now (see
    // requireMovementSafe in server.go), which reads as a plain "Command
    // failed: printer is not idle ..." alert here, same as any other
    // rejected command — the UI doesn't try to distinguish 409 from other
    // failures since the message text already explains it.
    //
    // When called with a callback (used by openZJogModal when the printer
    // is not homed), the callback is invoked on success so the caller can
    // proceed (e.g. send the pending jog command).
    function homeAll(id, callback) {
      window._jogBusy[id] = true;
      // Cards are rendered with id="printer-<id>" (see renderCard) — an
      // earlier 'card-' prefix here meant this lookup always returned null, so
      // the buttons silently never disabled while a home was in flight.
      var card = document.getElementById('printer-' + id);
      if (card) {
        card.querySelectorAll('.jog-pad button, .btn-home-all').forEach(function(btn) {
          btn.disabled = true;
        });
      }
      fetch('/api/printers/' + id + '/home', { method: 'POST' })
        .then(r => r.json())
        .then(d => {
          if (d.status !== 'ok') { alert(d.error || 'Command failed'); return; }
          // Paxx firmware doesn't expose homed_axes, so mark as homed
          // immediately on successful G28 — the printer will park at ~9.9mm
          // but is technically homed.
          if (window._printerCache[id]) {
            window._printerCache[id].homed = true;
          }
          if (typeof callback === 'function') callback();
        })
        .catch(() => alert('Network error'))
        .finally(function() {
          window._jogBusy[id] = false;
          window._printerCache[id] && updateCard(window._printerCache[id]);
        });
    }

    // getStepSize reads the currently-selected jog step size (mm) for a
    // printer's movement pad. Falls back to the smallest/most conservative
    // step (0.1mm, the <select>'s first/default option) if the element can't
    // be found for some reason.
    function getStepSize(id) {
      var sel = document.getElementById('step-select-' + id);
      var v = sel ? parseFloat(sel.value) : 0.1;
      return isNaN(v) ? 0.1 : v;
    }

    // jog handles a single jog-pad button click. axis is 'x'|'y'|'z',
    // direction is 1 or -1. X/Y send immediately; Z shows a confirmation
    // dialog first (collision risk — nozzle moving toward the bed/print) via
    // openZJogModal(), mirroring the skip-object modal's confirm-then-fire
    // pattern above.
    function jog(id, axis, direction) {
      if (window._jogBusy[id]) return; // don't queue while homing/moving
      const delta = getStepSize(id) * direction;
      const body = { x: 0, y: 0, z: 0 };
      body[axis] = delta;
      if (axis === 'z') {
        var cache = window._printerCache[id];
        var isHomed = cache ? cache.homed : null;
        if (isHomed === true) {
          // Printer is confirmed homed — move directly, no modal.
          sendJog(id, body);
          return;
        }
        openZJogModal(id, delta, body);
        return;
      }
      sendJog(id, body);
    }

    // sendJog POSTs the jog request. The backend cannot confirm the toolhead
    // physically finished moving (no firmware ack) — a 200 here only means
    // the command was accepted and sent, not that the move completed. Errors
    // (400 invalid request, 409 not idle/online) surface via alert(), same
    // convention as cmd()/homeAll() above.
    //
    // Special case: if the error contains "Must home" (e.g. Paxx/Snapmaker
    // firmware requires a physical Z home after power cycle), update the
    // cache to homed=false and offer homing instead of a raw alert.
    function sendJog(id, body) {
      window._jogBusy[id] = true;
      var card = document.getElementById('printer-' + id);
      if (card) {
        card.querySelectorAll('.jog-pad button, .btn-home-all').forEach(function(btn) {
          btn.disabled = true;
        });
      }
      fetch('/api/printers/' + id + '/jog', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
      }).then(function(r) { return r.json(); })
        .then(function(d) {
          if (d.status !== 'ok') {
            if (d.error && d.error.indexOf('Must home') !== -1) {
              // Klipper rejected the jog — printer needs a physical home.
              // Update cache so the next Z-jog offers homing first.
              if (!window._printerCache[id]) window._printerCache[id] = {};
              window._printerCache[id].homed = false;
              updateCard(window._printerCache[id]);
              openZJogModal(id, body.z || body.x || body.y, body);
            } else {
              alert(d.error || 'Command failed');
            }
          }
        })
        .catch(function() { alert('Network error'); })
        .finally(function() {
          window._jogBusy[id] = false;
          window._printerCache[id] && updateCard(window._printerCache[id]);
        });
    }

    // openZJogModal fills in the confirmation message for this specific move
    // and shows the Z-jog modal. The confirm button's onclick is (re)wired
    // here rather than baked into zJogModalHtml() at render time, since the
    // delta/body/homed state is only known now, at click time.
    //
    // When the printer is homed: shows a warning and proceeds directly to
    // jog on confirm (existing behavior).
    // When NOT homed: offers to run homing first; the confirm button becomes
    // "Run Homing" and calls homeAll() before sendJog().
    // When homed state is unknown (null): shows a warning but proceeds
    // directly to jog on confirm (conservative — don't block users
    // unnecessarily when we can't determine the state).
    function openZJogModal(id, delta, body) {
      var modal = document.getElementById('zjog-modal-' + id);
      if (!modal) return;
      var text = document.getElementById('zjog-modal-text-' + id);
      var title = document.getElementById('zjog-modal-title-' + id);
      var confirmBtn = document.getElementById('zjog-modal-confirm-' + id);

      var cache = window._printerCache[id];
      var isHomed = cache ? cache.homed : null;
      var needsHoming = isHomed === false;

      if (needsHoming) {
        // Printer is known to be unhomed — offer homing first.
        if (title) title.textContent = 'Printer not homed';
        if (text) text.textContent = 'Move Z by ' + delta + 'mm, but the printer is not homed. Run homing first?';
        if (confirmBtn) confirmBtn.textContent = 'Run Homing';
        if (confirmBtn) {
          confirmBtn.onclick = function() {
            closeZJogModal(id);
            homeAll(id, function() { sendJog(id, body); });
          };
        }
      } else {
        // Homed or unknown — show standard warning and send jog on confirm.
        if (title) title.textContent = 'Move Z axis?';
        if (text) text.textContent = 'Move Z by ' + delta + 'mm? This can crash the nozzle into the bed or the print if not homed correctly.';
        if (confirmBtn) confirmBtn.textContent = 'Move Z';
        if (confirmBtn) {
          confirmBtn.onclick = function() {
            closeZJogModal(id);
            sendJog(id, body);
          };
        }
      }
      modal.style.display = 'flex';
    }

    function closeZJogModal(id) {
      var modal = document.getElementById('zjog-modal-' + id);
      if (modal) modal.style.display = 'none';
    }

    // openSkipModal shows the skip-object confirmation modal and refreshes
    // its skipped-objects list from the server (rather than trusting the
    // client-side cache, since another client/tab may have skipped objects
    // in the meantime).
    function openSkipModal(id) {
      var modal = document.getElementById('skip-modal-' + id);
      if (!modal) return;
      modal.style.display = 'flex';
      refreshSkippedList(id);
    }

    function closeSkipModal(id) {
      var modal = document.getElementById('skip-modal-' + id);
      if (modal) modal.style.display = 'none';
    }

    // confirmSkip fires the existing fire-and-forget skip endpoint, then
    // updates the badge from the response's authoritative skipped_count
    // rather than issuing a second round-trip to re-fetch the list.
    function confirmSkip(id) {
      closeSkipModal(id);
      fetch('/api/printers/' + id + '/skip', { method: 'POST' })
        .then(function(r) { return r.json(); })
        .then(function(d) {
          if (d.status !== 'ok') { alert(d.error || 'Command failed'); return; }
          setSkippedCount(id, d.skipped_count);
        })
        .catch(function() { alert('Network error'); });
    }

    // refreshSkippedList fetches the skipped-objects list for id and
    // populates both the modal's list and the card's skipped-count badge.
    function refreshSkippedList(id) {
      fetch('/api/printers/' + id + '/skipped')
        .then(function(r) { return r.json(); })
        .then(function(d) {
          var objects = d.objects || [];
          var listEl = document.getElementById('skipped-list-' + id);
          if (listEl) {
            listEl.innerHTML = '<p class="skipped-count">' +
              escapeHtml(objects.length + ' object' + (objects.length !== 1 ? 's' : '') + ' skipped so far') +
              '</p>';
          }
          setSkippedCount(id, objects.length);
        })
        .catch(function() {});
    }

    // setSkippedCount updates the cache and the card's skipped-count badge
    // (hidden entirely when count is 0, so a printer that's never had an
    // object skipped shows nothing extra below its controls).
    function setSkippedCount(id, count) {
      window._skippedCounts[id] = count;
      var badge = document.getElementById('skipped-badge-' + id);
      if (!badge) return;
      if (count > 0) {
        badge.textContent = count + ' object' + (count !== 1 ? 's' : '') + ' skipped';
        badge.style.display = '';
      } else {
        badge.style.display = 'none';
      }
    }

    function toggleLight(printerId) {
      var cached = window._printerCache[printerId];
      if (!cached) return;
      var currentlyOn = cached.light_on === true;
      var newOn = !currentlyOn;

      // Optimistic UI: immediately toggle the visual state
      var card = document.getElementById('printer-' + printerId);
      if (card) {
        var toggle = card.querySelector('[data-light] .toggle input');
        if (toggle) toggle.checked = newOn;
        var thumb = card.querySelector('[data-light] .toggle .thumb');
        if (thumb) thumb.textContent = newOn ? 'on' : 'off';
      }

      // Also update the cache itself — not just the DOM. mergeWithCache()
      // treats _printerCache as the source of truth for re-renders (see
      // connectWebSocket()'s printer_update handler and updateCard()), so
      // if a WS push carrying the printer's pre-toggle light state arrives
      // while this fetch is still in flight, it would otherwise merge on
      // top of a stale cached light_on and snap the toggle back before the
      // command even lands. Mark light_on "pending" for this printer too —
      // the driver only learns the real new state after a round trip to the
      // physical printer, so a WS push during that window carries a
      // concrete-but-stale light_on (not an omitted field), which
      // mergeWithCache() would otherwise happily apply. Marking it pending
      // makes mergeWithCache() skip that field until this fetch settles, at
      // which point the flag clears and the next genuine WS update (e.g.
      // the driver catching up, or a real change from elsewhere) applies
      // normally — so we only suppress the specific in-flight race, not
      // future updates.
      cached.light_on = newOn;
      window._pendingFields[printerId] = window._pendingFields[printerId] || {};
      window._pendingFields[printerId].light_on = true;

      fetch('/api/printers/' + printerId + '/light', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ on: newOn })
      }).then(function(r) { return r.json(); })
        .then(function(d) {
          if (d.error) {
            // Revert optimistic update — both DOM and cache
            cached.light_on = currentlyOn;
            if (card) {
              var toggle = card.querySelector('[data-light] .toggle input');
              if (toggle) toggle.checked = currentlyOn;
              var thumb = card.querySelector('[data-light] .toggle .thumb');
              if (thumb) thumb.textContent = currentlyOn ? 'on' : 'off';
            }
            alert('Light control failed: ' + d.error);
          }
        })
        .catch(function(e) {
          // Revert on network error — both DOM and cache
          cached.light_on = currentlyOn;
          if (card) {
            var toggle = card.querySelector('[data-light] .toggle input');
            if (toggle) toggle.checked = currentlyOn;
            var thumb = card.querySelector('[data-light] .toggle .thumb');
            if (thumb) thumb.textContent = currentlyOn ? 'on' : 'off';
          }
          alert('Network error controlling light');
        })
        .finally(function() {
          // Whether the command succeeded or failed, it's no longer in
          // flight — resume normal merge behavior for light_on so the next
          // WS update (the driver's authoritative post-command state) is
          // no longer suppressed.
          if (window._pendingFields[printerId]) {
            delete window._pendingFields[printerId].light_on;
          }
        });
    }

    // Dismiss one HMS row. POSTs to the backend (which records the dismissal
    // and filters the code out of future hms_errors/hms_warnings — see
    // K-075) and, on success, optimistically hides just that row so the UI
    // reacts immediately rather than waiting for the next poll/WS
    // updateCard(). This is a one-shot DOM hide, not a persistent client
    // cache: the server is the source of truth, and the next updateCard()
    // rebuild of .hms-list will already omit the dismissed entry, so there
    // is nothing to reconcile here later. Mirrors toggleLight()'s
    // fetch/JSON-body/error-handling shape above.
    function dismissHms(printerId, code) {
      fetch('/api/printers/' + printerId + '/hms/dismiss', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ code: code })
      }).then(function(r) { return r.json(); })
        .then(function(d) {
          if (d.error) {
            // The row stays put, which on its own is indistinguishable from a
            // click that never registered — the user just presses it again. Say
            // why it failed, same convention as cmd()/homeAll()/sendJog().
            alert(d.error);
            console.error('dismissHms error:', d.error);
            return;
          }
          var card = document.getElementById('printer-' + printerId);
          var rows = card ? card.querySelectorAll('.hms-row') : [];
          for (var i = 0; i < rows.length; i++) {
            if (rows[i].getAttribute('data-hms-code') === code) { rows[i].remove(); break; }
          }
          // The footnote explains the Dismiss buttons, so drop it once the last
          // dismissible row is gone rather than leaving an explanation of a
          // control nobody can reach. Advisory rows have no data-hms-code and
          // are deliberately not counted here. updateCard() rebuilds the list
          // from the server's next push anyway; this only covers the gap.
          if (card && !card.querySelector('.hms-row[data-hms-code]')) {
            var note = card.querySelector('.hms-note');
            if (note) note.remove();
          }
          // Removing a row can take the stack back under the scroll cap (or to
          // empty), so re-measure to drop the fade / the wrapper itself.
          if (card) refreshCardOverlays(card);
        })
        .catch(function(e) {
          alert('Could not reach the dashboard server — the warning was not dismissed.');
          console.error('dismissHms network error:', e);
        });
    }

    window._cameraSlots = window._cameraSlots || {};

    function cameraFlip(printerId, dir) {
      const p = window._printerCache[printerId];
      if (!p) return;
      const streams = p.camera_streams || [];
      if (streams.length === 0) return;
      if (window._cameraSlots[printerId] === undefined) window._cameraSlots[printerId] = 0;
      window._cameraSlots[printerId] = (window._cameraSlots[printerId] + dir + streams.length) % streams.length;
      updateCard(p, true);
    }

    function connectWebSocket() {
      const protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
      const wsUrl = protocol + '//' + location.host + '/ws';
      const ws = new WebSocket(wsUrl);

      ws.onmessage = function(event) {
        const msg = JSON.parse(event.data);
        if (msg.type === 'printer_update') {
          const merged = mergeWithCache(msg.printer);
          updateCard(merged);
        }
      };

      ws.onclose = function() {
        setTimeout(function() {
          // On reconnect, re-fetch full state to make sure we're in sync
          loadPrinters();
          connectWebSocket();
        }, window._wsReconnectDelay);
        window._wsReconnectDelay = Math.min(window._wsReconnectDelay * 2, 30000);
      };

      ws.onopen = function() {
        window._wsReconnectDelay = 1000; // Reset on successful connection
      };
    }

    loadPrinters();
    connectWebSocket();

    // Touchscreen image refresh — poll every 3 seconds for live feel
    setInterval(function() {
        document.querySelectorAll('.camera-slot img.touchscreen-img').forEach(function(img) {
            var src = img.src;
            src = src.replace(/([?&])_t=\d+/, '$1_t=' + Date.now());
            if (src.indexOf('_t=') === -1) {
                src += (src.indexOf('?') === -1 ? '?' : '&') + '_t=' + Date.now();
            }
            img.src = src;
        });
    }, 3000);
  </script>
</body>
</html>`

// ---------------------------------------------------------------------------
// Templates — Onboarding Start
// ---------------------------------------------------------------------------

// onboardingStartTemplate is the printer type selection page.
const onboardingStartTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Add Printer</title>
<style>
  :root {
    --bg-page: #f5f5f7;
    --bg-card: #ffffff;
    --text: #1d1d1f;
    --text-muted: #6e6e73;
    --text-subtle: #8a8a8e;
    --accent: #3b82f6;
    --accent-hover: #2f6fd6;
    --border-subtle: #e5e5ea;
    --shadow-card: 0 1px 3px rgba(0,0,0,.06), 0 1px 2px rgba(0,0,0,.04);
    --radius-control: 8px;
    --radius-card: 12px;
    --radius-pill: 999px;
    --tag-success-bg: #dcfce7;
    --tag-success-text: #15803d;
    --tag-warning-bg: #fef3c7;
    --tag-warning-text: #92400e;
    --tag-error-bg: #fee2e2;
    --tag-error-text: #b91c1c;
    --tag-info-bg: #dbeafe;
    --tag-info-text: #1e40af;
    --tag-neutral-bg: #f1f3f5;
    --tag-neutral-text: #4b5563;
    --tag-neutral-text-secondary: #6b7280;
  }
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body {
    font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
    background: var(--bg-page); color: var(--text); padding: 40px 24px;
  }
  .container { max-width: 600px; margin: 0 auto; }
  h1 { font-size: 1.5rem; font-weight: 700; margin-bottom: 4px; color: var(--text); }
  .subtitle { color: var(--text-muted); margin-bottom: 24px; }
  .option {
    background: var(--bg-card); border: 1px solid var(--border-subtle); border-radius: var(--radius-card);
    padding: 16px; margin-bottom: 12px; cursor: pointer;
    display: block; text-decoration: none; color: inherit;
    box-shadow: var(--shadow-card);
  }
  .option:hover { border-color: var(--accent); }
  .option h3 { font-size: 1.125rem; font-weight: 700; margin-bottom: 4px; }
  .option p { color: var(--text-muted); font-size: 0.875rem; }
  .option .tag {
    display: inline-block; background: var(--tag-success-bg); color: var(--tag-success-text);
    padding: 2px 8px; border-radius: 6px; font-size: 0.75rem; font-weight: 700;
    margin-left: 8px; vertical-align: middle;
  }
  .option .tag-coming {
    display: inline-block; background: var(--tag-warning-bg); color: var(--tag-warning-text);
    padding: 2px 8px; border-radius: 6px; font-size: 0.75rem; font-weight: 700;
    margin-left: 8px; vertical-align: middle;
  }
  .back { display: inline-block; margin-top: 16px; color: var(--accent); text-decoration: none; }
  .back:hover { text-decoration: underline; }
</style>
</head>
<body>
<div class="container">
  <h1>+ Add Printer</h1>
  <p class="subtitle">Select your printer type to get started.</p>

  <a href="/onboarding/bambu" class="option">
    <div>
      <h3>Bambu Lab (Cloud) <span class="tag">Recommended</span></h3>
      <p>Connect via Bambu Cloud. Works with P1S, A1, X1, H2S and all Bambu printers.
      No LAN mode or developer mode required. Uses your Bambu Lab account email and password.</p>
    </div>
  </a>

  <a href="/onboarding/snapmaker" class="option">
    <div>
      <h3>Snapmaker U1 (Local) <span class="tag-coming">Beta</span></h3>
      <p>Connect to a Snapmaker U1 running Paxx firmware on your local network.
      Enter the IP address, port, and access code manually.</p>
    </div>
  </a>

  <a href="/" class="back">← Back to dashboard</a>
</div>
</body>
</html>`

// ---------------------------------------------------------------------------
// Templates — Bambu Login (email/password)
// ---------------------------------------------------------------------------

// bambuLoginTemplate is the email/password login form for Bambu Cloud.
const bambuLoginTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Bambu Lab — Sign In</title>
<style>
  :root {
    --bg-page: #f5f5f7;
    --bg-card: #ffffff;
    --text: #1d1d1f;
    --text-muted: #6e6e73;
    --text-subtle: #8a8a8e;
    --accent: #3b82f6;
    --accent-hover: #2f6fd6;
    --border-subtle: #e5e5ea;
    --shadow-card: 0 1px 3px rgba(0,0,0,.06), 0 1px 2px rgba(0,0,0,.04);
    --radius-control: 8px;
    --radius-card: 12px;
    --radius-pill: 999px;
    --tag-success-bg: #dcfce7;
    --tag-success-text: #15803d;
    --tag-warning-bg: #fef3c7;
    --tag-warning-text: #92400e;
    --tag-error-bg: #fee2e2;
    --tag-error-text: #b91c1c;
    --tag-info-bg: #dbeafe;
    --tag-info-text: #1e40af;
    --tag-neutral-bg: #f1f3f5;
    --tag-neutral-text: #4b5563;
    --tag-neutral-text-secondary: #6b7280;
  }
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body {
    font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
    background: var(--bg-page); color: var(--text); padding: 40px 24px;
    display: flex; justify-content: center;
  }
  .container { max-width: 460px; width: 100%; }
  h1 { font-size: 1.5rem; font-weight: 700; margin-bottom: 4px; color: var(--text); display: inline-flex; align-items: center; gap: 10px; }
  h1 svg { width: 26px; height: 26px; flex-shrink: 0; color: var(--accent); }
  .subtitle { color: var(--text-muted); margin-bottom: 24px; }
  .card {
    background: var(--bg-card); border: 1px solid var(--border-subtle); border-radius: var(--radius-card);
    padding: 24px; margin-bottom: 16px;
    box-shadow: var(--shadow-card);
  }
  .card label { display: block; margin-bottom: 6px; color: var(--text); font-size: 0.875rem; font-weight: 500; }
  .card input[type="email"],
  .card input[type="password"] {
    width: 100%; padding: 12px; background: var(--bg-card); color: var(--text);
    border: 1px solid var(--border-subtle); border-radius: var(--radius-control);
    font-size: 1rem; margin-bottom: 16px;
  }
  .card input:focus { outline: none; border-color: var(--accent); }
  .card input[type="email"]:hover,
  .card input[type="password"]:hover {
    border-color: var(--accent-hover);
  }
  .btn {
    display: inline-block; padding: 14px 32px; border-radius: var(--radius-control);
    font-size: 1rem; font-weight: 600; cursor: pointer;
    text-decoration: none; border: none;
    width: 100%;
  }
  .btn-primary { background: var(--accent); color: #fff; }
  .btn-primary:hover { background: var(--accent-hover); }
  .btn-primary:disabled { opacity: 0.4; cursor: not-allowed; }
  .btn-secondary { background: var(--bg-card); color: var(--text); border: 1px solid var(--border-subtle); }
  .btn-secondary:hover { background: #f1f3f5; }
  .status {
    display: none; padding: 16px; border-radius: var(--radius-control); margin-top: 16px;
    font-weight: 500; text-align: center;
  }
  .status.error { display: block; background: var(--tag-error-bg); color: var(--tag-error-text); }
  .status.info { display: block; background: var(--tag-info-bg); color: var(--tag-info-text); }
  .back { display: inline-block; margin-top: 16px; color: var(--accent); text-decoration: none; }
  .back:hover { text-decoration: underline; }
</style>
</head>
<body>
<div class="container">
  <h1><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="7.5" cy="15.5" r="4.5"/><path d="M10.7 12.3 21 2"/><path d="m17 5 3 3"/><path d="m14 8 3 3"/></svg>Sign in to Bambu Lab</h1>
  <p class="subtitle">Enter your Bambu Lab account credentials. If 2FA is enabled, we'll ask for a verification code next.</p>

  <div class="card">
    <form id="loginForm">
      <label for="email">Email</label>
      <input type="email" id="email" name="email" placeholder="you@example.com" required autocomplete="email">

      <label for="password">Password</label>
      <input type="password" id="password" name="password" placeholder="Your Bambu Lab password" required autocomplete="current-password">

      <button type="submit" class="btn btn-primary" id="submitBtn">Sign In</button>
    </form>
    <div id="status" class="status"></div>
  </div>

  <a href="/onboarding" class="back">← Back to printer selection</a>
</div>

<script>
document.getElementById('loginForm').addEventListener('submit', async function(e) {
  e.preventDefault();
  const btn = document.getElementById('submitBtn');
  const status = document.getElementById('status');
  btn.disabled = true;
  btn.textContent = 'Signing in...';
  status.className = 'status info';
  status.textContent = 'Contacting Bambu Cloud...';

  const form = new FormData(this);
  try {
    const res = await fetch('{{.LoginURL}}', { method: 'POST', body: form });
    const d = await res.json();
    if (d.success && d.needCode) {
      window.location.href = d.redirect;
    } else if (d.success) {
      window.location.href = d.redirect;
    } else {
      status.className = 'status error';
      status.textContent = d.error || 'Login failed. Check your credentials.';
      btn.disabled = false;
      btn.textContent = 'Sign In';
    }
  } catch (err) {
    status.className = 'status error';
    status.textContent = 'Network error: ' + err.message;
    btn.disabled = false;
    btn.textContent = 'Sign In';
  }
});
</script>
</body>
</html>`

// ---------------------------------------------------------------------------
// Templates — Bambu 2FA Code
// ---------------------------------------------------------------------------

// bambuCodeTemplate is the 2FA verification code entry page.
const bambuCodeTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Bambu Lab — Verification Code</title>
<style>
  :root {
    --bg-page: #f5f5f7;
    --bg-card: #ffffff;
    --text: #1d1d1f;
    --text-muted: #6e6e73;
    --text-subtle: #8a8a8e;
    --accent: #3b82f6;
    --accent-hover: #2f6fd6;
    --border-subtle: #e5e5ea;
    --shadow-card: 0 1px 3px rgba(0,0,0,.06), 0 1px 2px rgba(0,0,0,.04);
    --radius-control: 8px;
    --radius-card: 12px;
    --radius-pill: 999px;
    --tag-success-bg: #dcfce7;
    --tag-success-text: #15803d;
    --tag-warning-bg: #fef3c7;
    --tag-warning-text: #92400e;
    --tag-error-bg: #fee2e2;
    --tag-error-text: #b91c1c;
    --tag-info-bg: #dbeafe;
    --tag-info-text: #1e40af;
    --tag-neutral-bg: #f1f3f5;
    --tag-neutral-text: #4b5563;
    --tag-neutral-text-secondary: #6b7280;
  }
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body {
    font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
    background: var(--bg-page); color: var(--text); padding: 40px 24px;
    display: flex; justify-content: center;
  }
  .container { max-width: 460px; width: 100%; }
  h1 { font-size: 1.5rem; font-weight: 700; margin-bottom: 4px; color: var(--text); display: inline-flex; align-items: center; gap: 10px; }
  h1 svg { width: 26px; height: 26px; flex-shrink: 0; color: var(--accent); }
  .subtitle { color: var(--text-muted); margin-bottom: 24px; }
  .card {
    background: var(--bg-card); border: 1px solid var(--border-subtle); border-radius: var(--radius-card);
    padding: 24px; margin-bottom: 16px;
    box-shadow: var(--shadow-card);
  }
  .card label { display: block; margin-bottom: 6px; color: var(--text); font-size: 0.875rem; font-weight: 500; }
  .card input[type="text"] {
    width: 100%; padding: 12px; background: var(--bg-card); color: var(--text);
    border: 1px solid var(--border-subtle); border-radius: var(--radius-control);
    font-size: 1.5rem; text-align: center; letter-spacing: 8px;
    margin-bottom: 16px; font-family: monospace;
  }
  .card input:focus { outline: none; border-color: var(--accent); }
  .card input[type="text"]:hover {
    border-color: var(--accent-hover);
  }
  .btn {
    display: inline-block; padding: 14px 32px; border-radius: var(--radius-control);
    font-size: 1rem; font-weight: 600; cursor: pointer;
    text-decoration: none; border: none;
    width: 100%;
  }
  .btn-primary { background: var(--accent); color: #fff; }
  .btn-primary:hover { background: var(--accent-hover); }
  .btn-primary:disabled { opacity: 0.4; cursor: not-allowed; }
  .status {
    display: none; padding: 16px; border-radius: var(--radius-control); margin-top: 16px;
    font-weight: 500; text-align: center;
  }
  .status.error { display: block; background: var(--tag-error-bg); color: var(--tag-error-text); }
  .status.info { display: block; background: var(--tag-info-bg); color: var(--tag-info-text); }
  .back { display: inline-block; margin-top: 16px; color: var(--accent); text-decoration: none; }
  .back:hover { text-decoration: underline; }
  .email-info { color: var(--tag-success-text); font-size: 0.875rem; font-weight: 600; margin-bottom: 16px; text-align: center; }
</style>
</head>
<body>
<div class="container">
  <h1><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="4" width="20" height="16" rx="2"/><path d="m2 7 10 6 10-6"/></svg>Verification Code Sent</h1>
  <p class="subtitle">Check your inbox (and spam) for the 6-digit code.</p>
  <div class="email-info">Sent to: <strong>{{.Email}}</strong></div>

  <div class="card">
    <form id="codeForm">
      <label for="code">Verification Code</label>
      <input type="text" id="code" name="code" placeholder="000000" maxlength="6" inputmode="numeric" pattern="[0-9]*" autocomplete="one-time-code">

      <button type="submit" class="btn btn-primary" id="submitBtn">Verify Code</button>
    </form>
    <div id="status" class="status"></div>
  </div>

  <a href="{{.LoginURL}}" class="back">← Start over (different account)</a>
</div>

<script>
document.getElementById('codeForm').addEventListener('submit', async function(e) {
  e.preventDefault();
  const btn = document.getElementById('submitBtn');
  const status = document.getElementById('status');
  const code = document.getElementById('code').value.trim();
  if (!code || code.length < 4) {
    status.className = 'status error';
    status.textContent = 'Please enter the full verification code.';
    return;
  }
  btn.disabled = true;
  btn.textContent = 'Verifying...';
  status.className = 'status info';
  status.textContent = 'Completing login...';

  try {
    const res = await fetch('{{.CodeURL}}', {
      method: 'POST',
      headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: 'code=' + encodeURIComponent(code)
    });
    const d = await res.json();
    if (d.success) {
      window.location.href = d.redirect;
    } else {
      status.className = 'status error';
      status.textContent = d.error || 'Verification failed.';
      btn.disabled = false;
      btn.textContent = 'Verify Code';
    }
  } catch (err) {
    status.className = 'status error';
    status.textContent = 'Network error: ' + err.message;
    btn.disabled = false;
    btn.textContent = 'Verify Code';
  }
});
</script>
</body>
</html>`

// ---------------------------------------------------------------------------
// Templates — Device Selection
// ---------------------------------------------------------------------------

// onboardingSelectTemplate shows bound printers and lets user pick which to add.
const onboardingSelectTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Connect Bambu Lab — Select Printers</title>
<style>
  :root {
    --bg-page: #f5f5f7;
    --bg-card: #ffffff;
    --text: #1d1d1f;
    --text-muted: #6e6e73;
    --text-subtle: #8a8a8e;
    --accent: #3b82f6;
    --accent-hover: #2f6fd6;
    --border-subtle: #e5e5ea;
    --shadow-card: 0 1px 3px rgba(0,0,0,.06), 0 1px 2px rgba(0,0,0,.04);
    --radius-control: 8px;
    --radius-card: 12px;
    --radius-pill: 999px;
    --tag-success-bg: #dcfce7;
    --tag-success-text: #15803d;
    --tag-warning-bg: #fef3c7;
    --tag-warning-text: #92400e;
    --tag-error-bg: #fee2e2;
    --tag-error-text: #b91c1c;
    --tag-info-bg: #dbeafe;
    --tag-info-text: #1e40af;
    --tag-neutral-bg: #f1f3f5;
    --tag-neutral-text: #4b5563;
    --tag-neutral-text-secondary: #6b7280;
  }
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body {
    font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
    background: var(--bg-page); color: var(--text); padding: 40px 24px;
    display: flex; justify-content: center;
  }
  .container { max-width: 600px; width: 100%; }
  h1 { font-size: 1.5rem; font-weight: 700; margin-bottom: 4px; color: var(--text); display: inline-flex; align-items: center; gap: 10px; }
  h1 svg { width: 26px; height: 26px; flex-shrink: 0; color: var(--accent); }
  .subtitle { color: var(--text-muted); margin-bottom: 24px; }
  .printer-item {
    background: var(--bg-card); border: 1px solid var(--border-subtle); border-radius: var(--radius-card);
    padding: 16px; margin-bottom: 12px;
    display: flex; align-items: center; gap: 12px;
    box-shadow: var(--shadow-card);
  }
  .printer-item:hover { border-color: #d0d0d6; }
  .printer-item input[type="checkbox"] {
    width: 20px; height: 20px; accent-color: var(--accent); flex-shrink: 0;
  }
  .printer-info { flex: 1; }
  .printer-info .name { font-weight: 600; font-size: 1rem; }
  .printer-info .detail { color: var(--text-muted); font-size: 0.8125rem; margin-top: 2px; }
  .printer-info .online { display: inline-block; padding: 1px 6px; border-radius: 6px; font-size: 0.75rem; font-weight: 700; }
  .printer-info .online.yes { background: var(--tag-success-bg); color: var(--tag-success-text); }
  .printer-info .online.no { background: var(--tag-neutral-bg); color: var(--tag-neutral-text-secondary); }
  .btn {
    display: inline-block; padding: 14px 32px; border-radius: var(--radius-control);
    font-size: 1rem; font-weight: 600; cursor: pointer;
    text-decoration: none; border: none;
  }
  .btn-primary { background: var(--accent); color: #fff; width: 100%; }
  .btn-primary:hover { background: var(--accent-hover); }
  .btn-primary:disabled { opacity: 0.4; cursor: not-allowed; }
  .empty { color: var(--text-muted); text-align: center; padding: 40px; }
  .back { display: inline-block; margin-top: 16px; color: var(--accent); text-decoration: none; }
  .back:hover { text-decoration: underline; }
  .status {
    display: none; padding: 16px; border-radius: var(--radius-control); margin-top: 16px;
    font-weight: 500; text-align: center;
  }
  .status.saving { display: block; background: var(--tag-info-bg); color: var(--tag-info-text); }
  .status.done { display: block; background: var(--tag-success-bg); color: var(--tag-success-text); }
  .status.error { display: block; background: var(--tag-error-bg); color: var(--tag-error-text); }
  .user-badge { color: #15803d; font-size: 0.8125rem; font-weight: 600; margin-bottom: 16px; }
</style>
</head>
<body>
<div class="container">
  <h1><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M22 11.08V12a10 10 0 1 1-5.93-9.14"/><path d="m9 11 3 3L22 4"/></svg>Signed In</h1>
  <p class="subtitle">
    Select the printers to add to your dashboard.
    {{if .HasDevices}}
      <span style="color:#15803d;font-weight:600;">{{len .Devices}} printer(s) found on your account.</span>
    {{end}}
  </p>
  <div class="user-badge">User ID: {{.UserID}}</div>

  <form id="selectForm" action="/onboarding/bambu/save" method="POST">
    {{if .HasDevices}}
      {{range .Devices}}
      <div class="printer-item">
        <input type="checkbox" name="device_ids" value="{{.DevID}}" id="dev-{{.DevID}}" checked>
        <div class="printer-info">
          <div class="name">
            <label for="dev-{{.DevID}}">{{.Name}}</label>
            <span class="online {{if .Online}}yes{{else}}no{{end}}">
              {{if .Online}}Online{{else}}Offline{{end}}
            </span>
          </div>
          <div class="detail">
            Serial: {{.DevID}} &nbsp;|&nbsp; Model: {{.DevProductName}}
          </div>
        </div>
      </div>
      {{end}}

      <div style="margin-top: 8px; color: var(--text-muted); font-size: 0.8125rem;">
        You can add LAN IP and access code later for camera access.
      </div>

      <button type="submit" class="btn btn-primary" style="margin-top: 24px;">
        + Add Selected Printers
      </button>
    {{else}}
      <div class="empty">
        <p>No printers are bound to this Bambu account.</p>
        <p style="margin-top: 8px; font-size: 0.875rem;">
          Make sure you've added printers to your account in Bambu Handy or Bambu Studio.
        </p>
        <p style="margin-top: 16px;">
          The token is still saved — you can add printers later by editing config.yaml.
        </p>
      </div>
    {{end}}
  </form>

  <div id="status" class="status"></div>

  <a href="/onboarding/bambu" class="back">← Back to sign in</a>
</div>

<script>
document.getElementById('selectForm')?.addEventListener('submit', function(e) {
  e.preventDefault();
  const status = document.getElementById('status');
  status.className = 'status saving';
  status.textContent = 'Saving configuration and connecting printers...';

  const form = e.target;
  const formData = new FormData(form);

  fetch(form.action, {
    method: 'POST',
    body: formData
  }).then(r => r.json()).then(d => {
    if (d.success) {
      status.className = 'status done';
      status.textContent = d.printers_added + ' printer(s) added! Redirecting...';
      setTimeout(() => { window.location.href = d.redirect; }, 1500);
    } else {
      status.className = 'status error';
      status.textContent = 'Error: ' + d.error;
    }
  }).catch(e => {
    status.className = 'status error';
    status.textContent = 'Network error: ' + e.message;
  });
});
</script>
</body>
</html>`

// ---------------------------------------------------------------------------
// Templates — Snapmaker Form
// ---------------------------------------------------------------------------

// snapmakerFormTemplate is the manual entry form for Snapmaker U1.
const snapmakerFormTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Add Snapmaker U1</title>
<style>
  :root {
    --bg-page: #f5f5f7;
    --bg-card: #ffffff;
    --text: #1d1d1f;
    --text-muted: #6e6e73;
    --text-subtle: #8a8a8e;
    --accent: #3b82f6;
    --accent-hover: #2f6fd6;
    --border-subtle: #e5e5ea;
    --shadow-card: 0 1px 3px rgba(0,0,0,.06), 0 1px 2px rgba(0,0,0,.04);
    --radius-control: 8px;
    --radius-card: 12px;
    --radius-pill: 999px;
    --tag-success-bg: #dcfce7;
    --tag-success-text: #15803d;
    --tag-warning-bg: #fef3c7;
    --tag-warning-text: #92400e;
    --tag-error-bg: #fee2e2;
    --tag-error-text: #b91c1c;
    --tag-info-bg: #dbeafe;
    --tag-info-text: #1e40af;
    --tag-neutral-bg: #f1f3f5;
    --tag-neutral-text: #4b5563;
    --tag-neutral-text-secondary: #6b7280;
  }
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body {
    font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
    background: var(--bg-page); color: var(--text); padding: 40px 24px;
    display: flex; justify-content: center;
  }
  .container { max-width: 460px; width: 100%; }
  h1 { font-size: 1.5rem; font-weight: 700; margin-bottom: 4px; color: var(--text); display: inline-flex; align-items: center; gap: 10px; }
  h1 svg { width: 26px; height: 26px; flex-shrink: 0; color: var(--accent); }
  .subtitle { color: var(--text-muted); margin-bottom: 24px; }
  .card {
    background: var(--bg-card); border: 1px solid var(--border-subtle); border-radius: var(--radius-card);
    padding: 24px; margin-bottom: 16px;
    box-shadow: var(--shadow-card);
  }
  .card label { display: block; margin-bottom: 6px; color: var(--text); font-size: 0.875rem; font-weight: 500; }
  .card input[type="text"],
  .card input[type="number"] {
    width: 100%; padding: 12px; background: var(--bg-card); color: var(--text);
    border: 1px solid var(--border-subtle); border-radius: var(--radius-control);
    font-size: 1rem; margin-bottom: 16px;
  }
  .card input:focus { outline: none; border-color: var(--accent); }
  .card input[type="text"]:hover,
  .card input[type="number"]:hover {
    border-color: var(--accent-hover);
  }
  .card .hint { color: var(--text-muted); font-size: 0.75rem; margin-top: -12px; margin-bottom: 16px; }
  .btn {
    display: inline-block; padding: 14px 32px; border-radius: var(--radius-control);
    font-size: 1rem; font-weight: 600; cursor: pointer;
    text-decoration: none; border: none;
    width: 100%;
  }
  .btn-primary { background: var(--accent); color: #fff; }
  .btn-primary:hover { background: var(--accent-hover); }
  .btn-primary:disabled { opacity: 0.4; cursor: not-allowed; }
  .status {
    display: none; padding: 16px; border-radius: var(--radius-control); margin-top: 16px;
    font-weight: 500; text-align: center;
  }
  .status.error { display: block; background: var(--tag-error-bg); color: var(--tag-error-text); }
  .status.info { display: block; background: var(--tag-info-bg); color: var(--tag-info-text); }
  .back { display: inline-block; margin-top: 16px; color: var(--accent); text-decoration: none; }
  .back:hover { text-decoration: underline; }
</style>
</head>
<body>
<div class="container">
  <h1><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M14.7 6.3a1 1 0 0 0 0 1.4l1.6 1.6a1 1 0 0 0 1.4 0l3.77-3.77a6 6 0 0 1-7.94 7.94l-6.91 6.91a2.12 2.12 0 0 1-3-3l6.91-6.91a6 6 0 0 1 7.94-7.94l-3.76 3.76z"/></svg>Add Snapmaker U1</h1>
  <p class="subtitle">Enter the network details for your Snapmaker U1 running Paxx firmware.</p>

  <div class="card">
    <form id="snapmakerForm">
      <label for="name">Printer Name</label>
      <input type="text" id="name" name="name" placeholder="e.g. Workshop U1" required>
      <div class="hint">A friendly name to identify this printer.</div>

      <label for="host">Host / IP Address</label>
      <input type="text" id="host" name="host" placeholder="e.g. 192.168.1.102" required>
      <div class="hint">The local network address of your Snapmaker U1.</div>

      <label for="port">Port</label>
      <input type="number" id="port" name="port" placeholder="e.g. 80" value="80">
      <div class="hint">The port the printer API listens on (default: 80).</div>

      <label for="access_code">Access Code (optional)</label>
      <input type="text" id="access_code" name="access_code" placeholder="API key if required">
      <div class="hint">If your Paxx firmware requires an API key or access code.</div>

      <button type="submit" class="btn btn-primary" id="submitBtn">+ Add Printer</button>
    </form>
    <div id="status" class="status"></div>
  </div>

  <a href="/onboarding" class="back">← Back to printer selection</a>
</div>

<script>
document.getElementById('snapmakerForm').addEventListener('submit', async function(e) {
  e.preventDefault();
  const btn = document.getElementById('submitBtn');
  const status = document.getElementById('status');
  btn.disabled = true;
  btn.textContent = 'Saving...';
  status.className = 'status info';
  status.textContent = 'Saving configuration...';

  const form = new FormData(this);
  try {
    const res = await fetch('/onboarding/snapmaker/save', { method: 'POST', body: form });
    const d = await res.json();
    if (d.success) {
      status.className = 'status info';
      status.textContent = 'Printer added! Redirecting...';
      setTimeout(() => { window.location.href = '/'; }, 1500);
    } else {
      status.className = 'status error';
      status.textContent = d.error || 'Failed to save.';
      btn.disabled = false;
      btn.textContent = '+ Add Printer';
    }
  } catch (err) {
    status.className = 'status error';
    status.textContent = 'Network error: ' + err.message;
    btn.disabled = false;
    btn.textContent = '+ Add Printer';
  }
});
</script>
</body>
</html>`
