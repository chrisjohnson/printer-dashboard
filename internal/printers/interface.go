package printers

import "context"

// CameraStream represents a camera or display stream for a printer.
type CameraStream struct {
	URL   string `json:"url"`
	Type  string `json:"type"`  // "internal", "external", or "touchscreen"
	Label string `json:"label"` // Human-readable label e.g. "Camera", "Front Camera", "Touchscreen"
}

// PrinterStatus represents the current state of a printer.
type PrinterStatus struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Type              string   `json:"type"` // "bambu" or "snapmaker"
	Online            bool     `json:"online"`
	State             string   `json:"state"` // "idle", "printing", "paused", "error", "complete"
	Progress          float64  `json:"progress"`
	RemainingTime     int      `json:"remaining_time"` // seconds
	// ElapsedTime is how long the current print job has been actively
	// printing, in seconds, with paused time excluded. It exists so the UI can
	// show print-time context when no total is known: neither Bambu's LAN MQTT
	// report nor Moonraker reports a job's total duration, so a driver that
	// has nothing else falls back to showing elapsed time alone (see the
	// frontend's timeSummary()). A driver sets it to 0 when there is no active
	// print or the elapsed time is unknown — notably a Bambu dashboard restart
	// mid-print, where the start time was never observed.
	ElapsedTime int `json:"elapsed_time"`
	// TotalTime is the expected wall-clock duration of the whole current job,
	// in seconds. 0 means unknown — a driver that has no source for it leaves
	// it at 0 rather than guessing.
	//
	// Snapmaker/Moonraker is the driver that populates it: Moonraker itself
	// reports no total, but the Snapmaker app names every G-code file it sends
	// with the slicer's estimate as a trailing "_<XhYm>" token
	// ("Stoner Kit - Body_PETG_16h33m.gcode"), which is the same figure the
	// vendor phone app counts down from. Parsing it beats extrapolating a total
	// from elapsed/progress, which ran ~20% high on long jobs.
	//
	// No omitempty, for the same reason ElapsedTime has none: the browser merges
	// each WebSocket push over the last cached status and only lets a field that
	// is actually present override, so an omitted 0 would leave a finished job's
	// total pinned to the card forever.
	TotalTime int `json:"total_time"`
	CurrentFile       string   `json:"current_file"`
	BedTemp           *float64 `json:"bed_temp"`
	BedTargetTemp     *float64 `json:"bed_target_temp"`
	NozzleTemp        *float64 `json:"nozzle_temp"`
	NozzleTargetTemp  *float64 `json:"nozzle_target_temp"`
	ChamberTemp       *float64 `json:"chamber_temp"`
	ChamberTargetTemp *float64 `json:"chamber_target_temp"`
	// HasChamber is a capability flag: true only for printer models that
	// physically have a chamber heater. It is set unconditionally by the
	// driver at construction (and, for Bambu, re-derived whenever the model
	// becomes known/changes) and is NOT inferred from ChamberTemp — a nil
	// ChamberTemp only means "not reported this cycle", not "no hardware".
	HasChamber   bool `json:"has_chamber"`
	CurrentLayer int  `json:"current_layer"`
	TotalLayers  int  `json:"total_layers"`
	// ErrorMsg describes why State is "error". It is only meaningful while
	// State == "error" — a non-empty ErrorMsg alongside a healthy State means
	// the driver failed to clear it, not that something is wrong.
	ErrorMsg string `json:"error_msg,omitempty"`
	// Stale reports that the readings in this status are last-known-good
	// rather than live: the dashboard can no longer reach the printer, but it
	// kept what the printer said the last time it could, and it is serving
	// that instead of wiping it.
	//
	// This is deliberately NOT the same thing as State == "error". "error"
	// means the printer reported a fault; Stale means the dashboard lost sight
	// of the printer and is showing a frozen picture of it. A printer that was
	// mid-print when the network dropped keeps State == "printing" with
	// Stale == true — the print is almost certainly still running, and
	// claiming otherwise (or blanking the card) throws away the one thing the
	// dashboard is for.
	//
	// Drivers set this only once a hard outage is actually established (see
	// each driver's threshold), never on a single dropped request, so a
	// transient blip leaves the UI untouched.
	Stale bool `json:"stale"`
	// StaleReason is the driver's transport error behind Stale, human-readable
	// and shown next to it. Empty unless Stale is true.
	StaleReason string `json:"stale_reason,omitempty"`
	// LastUpdate is the Unix time in milliseconds of the last successful data
	// refresh from the printer. Zero means the driver has never read anything
	// successfully — that is how a consumer tells "stale but we know
	// something" apart from "no data yet".
	LastUpdate int64 `json:"last_update,omitempty"`
	// Transport names how the dashboard is currently reaching this printer,
	// for drivers that have more than one path: "lan" or "cloud". Empty when
	// the driver has only one (Snapmaker is always local) or before a session
	// is established.
	//
	// This exists because a mixed fleet is not a theoretical concern — some
	// units will be reachable locally and some only through the vendor cloud,
	// and which is which changes when someone flips a toggle or a token
	// expires. Without it, "why is this one updating and that one not" has no
	// answer on screen.
	Transport string `json:"transport,omitempty"`
	// AuthInvalid reports that the dashboard's *credentials* for this printer's
	// cloud account were rejected by the provider, as opposed to the printer or
	// the network being unreachable.
	//
	// The distinction is the whole point: every other transport failure is
	// somebody else's problem (printer off, wifi down, broker hiccup) and
	// resolves itself, whereas a rejected credential never resolves itself —
	// the user has to sign in again. Collapsing the two into one "out of sync"
	// banner is how a dead token ends up looking like a dead printer for days.
	//
	// When true, the driver also sets Stale (the card is showing a frozen
	// picture) and a StaleReason that names the cause and the fix.
	//
	// No omitempty, for the same reason Stale has none: the browser merges each
	// WebSocket push over the last cached status and only lets a field that is
	// actually present override, so an omitted "false" would leave a card stuck
	// on "sign in again" forever after the user had already done so.
	AuthInvalid bool `json:"auth_invalid"`
	// PrintFailed distinguishes *why* a printer is in the error state, which
	// changes what the error is worth to the person looking at the dashboard.
	//
	// true  — a job died: gcode_state came back FAILED, or a print_error arrived
	//         while the print was in an unhealthy state. Filament is stuck in the
	//         nozzle and something needs doing.
	// false — a standing condition on an otherwise idle printer, e.g. a P1S that
	//         reports a degraded SD card every time it is asked and will keep
	//         doing so for weeks while printing perfectly well when told to.
	//
	// Both are "error", but only the first is urgent, and treating them alike
	// meant an unactionable maintenance notice permanently outranked every active
	// print on the fleet. No omitempty: a cleared verdict has to propagate, or
	// mergeWithCache keeps the stale true forever.
	PrintFailed bool `json:"print_failed"`
	// CloudDegraded is the counterpart of AuthInvalid for a driver that has
	// more than one transport: the vendor cloud rejected our account
	// credentials, but this printer is live over the local network, so the
	// readings on screen are current and what is lost is cloud-only capability
	// (reaching the printer from off-network, and the cloud-reported camera
	// address). It is a standing notice, not an outage — flagging it as stale
	// would have the dashboard claim it cannot see a printer it is looking at
	// directly.
	CloudDegraded bool `json:"cloud_degraded"`
	// Advisories holds printer-reported faults that arrive on a channel
	// outside the printer's own state machine, so they are deliberately NOT
	// errors: the printer keeps printing (and finishes successfully) while
	// asserting them. See bambu/client.go's handleReport for which Bambu
	// fields land here and why they must not trip State="error".
	//
	// Vendor-neutral by design (see K-073): the shape carries no Bambu MQTT
	// vocabulary, only a Source tag naming the driver-specific channel it
	// came from.
	Advisories    []Advisory        `json:"advisories,omitempty"`
	PositionZ     float64           `json:"position_z,omitempty"`
	NozzleTemps   []NozzleTempEntry `json:"nozzle_temps,omitempty"`
	CameraStreams []CameraStream    `json:"camera_streams,omitempty"`
	// HMSErrors holds decoded Bambu HMS (Health Management System) events of
	// fatal/serious severity. These independently trip State="error" — see
	// bambu/client.go's handleReport, which folds these into ErrorMsg when
	// nothing else produced an error message.
	//
	// No omitempty, unlike the two above it: the browser merges each WebSocket
	// push over the last cached status and only lets a field that is actually
	// present override (see mergeWithCache() in server/onboarding.go), and
	// mergeWithCache() also skips null. So an omitted or null hms_errors —
	// which is what "nothing left to show" used to serialize to, both when the
	// printer cleared a fault and when the user dismissed the last row — left
	// the previous array in the browser cache, and the next push re-rendered
	// rows the server had already said were gone. That is the resurrection bug
	// behind "I dismissed it and it came straight back": it needed no printer
	// action at all, only the next update. Both keys are therefore always
	// emitted, as an empty array when there is nothing to show.
	HMSErrors []HMSEntry `json:"hms_errors"`
	// HMSWarnings holds decoded Bambu HMS events of common/info/unknown
	// severity — non-blocking, surfaced in the UI but does not affect State.
	// Always serialized, for the same reason as HMSErrors.
	HMSWarnings []HMSEntry `json:"hms_warnings"`
	// HMSExplicitClear is a per-report signal, not latched state: the driver
	// sets it true on the status produced by a report in which the firmware
	// sent an explicit `"hms": []` — the printer's own statement that it has
	// nothing to report. It exists so the server can tell a printer-asserted
	// clear apart from one the dashboard merely inferred (the staleness decay
	// in bambu/client.go, or a delta report that omitted the key), which
	// matters because dismissal reconciliation must only reset on the former.
	//
	// Not serialized: it describes the MQTT report that produced this status,
	// which is a fact about the driver's transport, not about the printer, and
	// the browser has no use for it.
	HMSExplicitClear bool `json:"-"`
	// LightOn reports the chamber light state when known. nil means unknown
	// (not yet reported), true = on, false = off.
	LightOn *bool `json:"light_on,omitempty"`
	// Homed reports whether the printer's axes are homed, when known. nil
	// means unknown (not yet reported, or not supported by this driver —
	// e.g. Snapmaker has no homed-state query wiring today), true = homed,
	// false = not homed.
	Homed *bool `json:"homed,omitempty"`
	// AMSUnits holds per-AMS-unit data for Bambu printers with AMS (Automatic
	// Material System). Each unit contains up to 4 filament slots. Nil for
	// printers without AMS or when no AMS data has been received.
	AMSUnits []AMSUnit `json:"ams_units,omitempty"`
	// ActiveTrayID is the globally-indexed active tray ID for Bambu printers
	// with AMS. Encoded as (ams_id * 4) + tray_id. 254 = external spool,
	// 255 = none. -1 when unknown or not applicable.
	ActiveTrayID int `json:"active_tray_id"`
	// Toolheads is the per-toolhead filament channel for a printer that feeds
	// each toolhead from its own spool — today the Snapmaker U1's four motorised
	// feeder channels. It is the printer-agnostic sibling of AMSUnits: same
	// "what is loaded, in what colour, which one is in use" question, different
	// vendor vocabulary, and one entry per toolhead instead of per AMS tray.
	//
	// Empty (not nil) for a printer with no such channel, and always serialized:
	// the browser merges each WebSocket push over its cached status and lets only
	// a present, non-null field override (see mergeWithCache() in
	// server/onboarding.go), so an omitted or null key would leave a spool the
	// printer has since unloaded on screen forever. Same contract, and the same
	// history, as HMSErrors and AMSUnits above.
	Toolheads []ToolheadFilament `json:"toolheads"`
	// ActiveToolhead indexes into Toolheads for the toolhead the printer is
	// currently using, so the UI can highlight it. -1 when unknown or not
	// applicable (every Bambu status sends -1). Always serialized for the same
	// reason as Toolheads: a toolhead change has to be able to clear the old
	// highlight.
	ActiveToolhead int `json:"active_toolhead"`
}

// ToolheadFilament describes the filament channel of one toolhead on a printer
// that dedicates a feeder channel to each toolhead (Snapmaker U1: T0-T3, each
// with its own motorised feeder and RFID reader).
//
// Deliberately vendor-free: the Snapmaker driver translates Moonraker's
// print_task_config / filament_feed vocabulary into this shape so the frontend
// renders it with the same markup it uses for a Bambu AMS tray.
type ToolheadFilament struct {
	// Index is the toolhead number, 0-3 on the U1, and what the UI labels the
	// slot with ("T0").
	Index int `json:"index"`
	// Material is the filament type read from the spool (e.g. "PLA", "PETG").
	// Empty when the channel has no readable material information — an empty
	// slot, or a non-RFID spool the reader could not identify.
	Material string `json:"material"`
	// SubType is the vendor's product line within Material (a more specific
	// name than the bare material, e.g. a high-speed variant of PLA). Empty
	// when unknown.
	SubType string `json:"sub_type"`
	// Vendor is who made the filament — the printer's own brand or a third
	// party's, exactly as the app was told. Empty when unknown.
	Vendor string `json:"vendor"`
	// Color is the filament colour as 8 hex digits, RRGGBBAA — the same
	// convention FilamentSlot.Color uses so one CSS rule styles both swatches.
	// Empty means no colour is known: an empty channel, or a spool whose tag
	// carries no colour.
	Color string `json:"color"`
	// Loaded reports the printer's belief that filament is present in this
	// channel and ready to print.
	Loaded bool `json:"loaded"`
	// Channel is the driver's raw channel-state string for this toolhead
	// (e.g. "load_finish", "wait_insert", "load_feeding"). It is kept verbatim
	// rather than normalised because the vendor's state machine is only partly
	// documented — the UI classifies what it recognises and shows the raw value
	// for anything else instead of guessing. Empty when the printer did not say.
	Channel string `json:"channel"`
	// Error is the channel's error code when it is not the healthy value ("ok"),
	// e.g. "no_filament" or "residual_filament". Empty means no error reported.
	// Like Channel it is passed through verbatim: the codes are documented but
	// their triggers are not, so the UI names the code rather than inventing a
	// explanation for it.
	Error string `json:"error"`
}

// AMSUnit represents one AMS (Automatic Material System) unit on a Bambu printer.
// An AMS unit contains up to 4 filament trays/slots. P1S AMS 1 does not report
// humidity or temperature; H2S AMS 2 Pro and X1 series do.
type AMSUnit struct {
	ID           int          `json:"id"`              // AMS unit index (0-3)
	Humidity     string       `json:"humidity"`        // Humidity index 0-5 (lower=drier); empty if not supported
	HumidityRaw  string       `json:"humidity_raw"`    // Raw humidity percentage; empty if not supported
	Temp         string       `json:"temp"`            // AMS internal temperature °C; empty if not supported
	Trays        []FilamentSlot `json:"trays"`         // Up to 4 filament slots
}

// FilamentSlot represents one tray/slot in an AMS unit.
type FilamentSlot struct {
	Index        int     `json:"index"`         // Tray slot index (0-3 within the AMS unit)
	Type         string  `json:"type"`          // Filament material type (e.g., "PLA", "PETG")
	Color        string  `json:"color"`         // RGBA hex color code (8 chars, e.g., "FF0000FF")
	InfoIdx      string  `json:"info_idx"`      // Bambu filament profile ID (e.g., "GFA00")
	NozzleTempMin int    `json:"nozzle_temp_min"` // Min nozzle temp °C
	NozzleTempMax int    `json:"nozzle_temp_max"` // Max nozzle temp °C
	RemainingMM  int     `json:"remain"`        // Remaining filament length mm; -1=unknown
	Weight       string  `json:"weight"`        // Spool weight grams
	TagUID       string  `json:"tag_uid"`       // RFID tag UID (zeros if no RFID)
	Loaded       bool    `json:"loaded"`        // true if tray has filament (state 2=loaded, 3=ready, 11=loaded+data)
}

// HMSEntry is one decoded Bambu HMS (Health Management System) event.
type HMSEntry struct {
	Code     string `json:"code"`
	Module   string `json:"module"`
	Severity string `json:"severity"`
	// Message is a human-readable description of the HMS code, looked up
	// from a vendored code-to-message table (see bambu/hms_messages.go).
	// Empty if the code isn't found in the table — this is expected for
	// unrecognized/new codes, not an error condition.
	Message string `json:"message,omitempty"`
}

// Advisory is one non-blocking fault the printer is asserting about itself
// rather than about the current job. Unlike HMSErrors it never trips
// State="error"; unlike HMSWarnings it did not come from a health-check
// array, so it has no severity and is not dismissible (the printer re-asserts
// it on every full status push until the underlying condition is fixed).
//
// Code is the printer's own human-readable code form (e.g. "0500-C011"),
// already normalized by the driver rather than a raw integer, so the UI can
// render it without knowing any vendor's encoding. Message is empty when the
// driver's catalog has no text for the code — expected for undocumented
// codes, and rendered as the bare code.
type Advisory struct {
	// Source names the driver-specific channel the advisory came from, for
	// debugging and for the UI to label the row (e.g. "print_error").
	Source  string `json:"source"`
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

// NozzleTempEntry captures one toolhead's temperature data.
type NozzleTempEntry struct {
	Index  int      `json:"index"`
	Actual *float64 `json:"actual"`
	Target *float64 `json:"target"`
}

// Printer defines the interface that all printer drivers must implement.
type Printer interface {
	// ID returns the unique identifier for this printer.
	ID() string

	// Name returns the human-readable name.
	Name() string

	// Connect establishes the connection to the printer and starts listening
	// for status updates. It blocks until the context is cancelled.
	Connect(ctx context.Context) error

	// Status returns the current cached status of the printer.
	Status() PrinterStatus

	// Pause pauses the current print job.
	Pause(ctx context.Context) error

	// Resume resumes a paused print job.
	Resume(ctx context.Context) error

	// Cancel stops and cancels the current print job.
	Cancel(ctx context.Context) error

	// SkipObject skips the current object being printed and moves to the next.
	SkipObject(ctx context.Context) error

	// CameraStreams returns the available camera/display streams for this printer.
	CameraStreams() []CameraStream

	// SetBedTemp sets the bed heater target temperature in °C.
	SetBedTemp(ctx context.Context, temp int) error

	// SetNozzleTemp sets the primary nozzle target temperature in °C.
	SetNozzleTemp(ctx context.Context, temp int) error

	// SetChamberTemp sets the chamber heater target temperature in °C.
	SetChamberTemp(ctx context.Context, temp int) error

	// SetLight turns the chamber light on or off.
	SetLight(ctx context.Context, on bool) error

	// HomeAll homes all axes (equivalent to G28 with no axis arguments).
	HomeAll(ctx context.Context) error

	// Jog moves the toolhead by the given relative deltas (in mm) on each
	// axis at the given feedrate (in mm/min). A zero delta on an axis means
	// no movement on that axis.
	Jog(ctx context.Context, x, y, z float64, speedMMPerMin int) error

	// SetHomed marks the printer as homed (or not). Used when firmware
	// doesn't expose homed_axes (e.g. Paxx/Snapmaker U1). nil clears the
	// cached homed state.
	SetHomed(homed *bool)
}
