package snapmaker

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// --- Types for GET /api/printer ---

type temperatureEntry struct {
	Actual float64 `json:"actual"`
	Target float64 `json:"target"`
	Offset int     `json:"offset"`
}

// temperatureReport captures all temperature entries from /api/printer.
// The JSON object has dynamic keys ("bed", "tool0", "tool1", ...) so we
// parse them into a map and provide helper methods for access.
type temperatureReport struct {
	Entries map[string]*temperatureEntry `json:"-"` // populated by UnmarshalJSON
}

// UnmarshalJSON implements custom JSON unmarshaling to capture all temperature
// entries dynamically, handling any number of toolheads.
func (t *temperatureReport) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	t.Entries = make(map[string]*temperatureEntry, len(raw))
	for key, val := range raw {
		// Explicitly handle JSON null — store nil entry.
		if string(val) == "null" {
			t.Entries[key] = nil
			continue
		}
		var entry temperatureEntry
		if err := json.Unmarshal(val, &entry); err != nil {
			continue // skip malformed entries
		}
		t.Entries[key] = &entry
	}
	return nil
}

// BedEntry returns the bed temperature entry, or nil if not present.
func (t *temperatureReport) BedEntry() *temperatureEntry {
	if t == nil {
		return nil
	}
	return t.Entries["bed"]
}

// toolEntry pairs a tool index with its temperature entry.
type toolEntry struct {
	Index int
	Entry *temperatureEntry
}

// ToolEntries returns all tool temperature entries sorted by tool index.
// Keys like "tool0", "tool1", "tool2" are parsed and sorted numerically.
// Handles any number of toolheads dynamically.
func (t *temperatureReport) ToolEntries() []toolEntry {
	if t == nil {
		return nil
	}
	var tools []toolEntry
	for key, entry := range t.Entries {
		if !strings.HasPrefix(key, "tool") {
			continue
		}
		idx := 0
		if _, err := fmt.Sscanf(key, "tool%d", &idx); err != nil {
			continue
		}
		tools = append(tools, toolEntry{Index: idx, Entry: entry})
	}
	sort.Slice(tools, func(i, j int) bool {
		return tools[i].Index < tools[j].Index
	})
	return tools
}

type stateFlags struct {
	Operational   bool `json:"operational"`
	Paused        bool `json:"paused"`
	Printing      bool `json:"printing"`
	Cancelling    bool `json:"cancelling"`
	Pausing       bool `json:"pausing"`
	Error         bool `json:"error"`
	Ready         bool `json:"ready"`
	ClosedOrError bool `json:"closedOrError"`
}

type stateReport struct {
	Text  string      `json:"text"`
	Flags *stateFlags `json:"flags,omitempty"`
}

type apiPrinterResponse struct {
	Temperature *temperatureReport `json:"temperature,omitempty"`
	State       *stateReport       `json:"state,omitempty"`
}

// --- Types for GET /printer/objects/query ---

type printStatsInfo struct {
	CurrentLayer int `json:"current_layer"`
	TotalLayer   int `json:"total_layer"`
}

type printStatsReport struct {
	Filename      string          `json:"filename"`
	PrintDuration float64         `json:"print_duration"`
	TotalDuration float64         `json:"total_duration"`
	State         string          `json:"state"`
	Message       string          `json:"message"`
	Info          *printStatsInfo `json:"info,omitempty"`
}

type virtualSDCardReport struct {
	Progress float64 `json:"progress"`
}

type queryStatus struct {
	PrintStats    *printStatsReport    `json:"print_stats,omitempty"`
	VirtualSDCard *virtualSDCardReport `json:"virtual_sdcard,omitempty"`
	GcodeMove     *gcodeMoveReport     `json:"gcode_move,omitempty"`

	// Filament-bearing objects for the U1's four feeder channels. Kept as raw
	// JSON on purpose: these are Snapmaker extensions to Klipper whose value
	// types are not guaranteed across firmware versions, and a strict struct
	// decode that trips on one surprise would fail the whole query response and
	// take print_stats/virtual_sdcard down with it. parseFilament* below read
	// them field by field and ignore whatever they cannot understand.
	PrintTaskConfig json.RawMessage `json:"print_task_config,omitempty"`
	Toolhead        json.RawMessage `json:"toolhead,omitempty"`
	FilamentFeedL   json.RawMessage `json:"filament_feed left,omitempty"`
	FilamentFeedR   json.RawMessage `json:"filament_feed right,omitempty"`
	FilamentDetect  json.RawMessage `json:"filament_detect,omitempty"`
}

type gcodeMoveReport struct {
	HomedAxes  string    `json:"homed_axes"` // e.g. "xyz" when homed, "" when not
	Position   []float64 `json:"position"`   // [x, y, z, e] toolhead position
	HomingOrigin []float64 `json:"homing_origin"`
}

type moonrakerQueryResponse struct {
	Result struct {
		Status *queryStatus `json:"status"`
	} `json:"result"`
}

// --- Types for Moonraker JSON-RPC-style error responses ---

// moonrakerErrorResponse captures the embedded-error shape Moonraker can
// return alongside an HTTP 200, e.g. {"error": {"message": "Klippy Not
// Connected"}}. A successful response (e.g. {"result": "ok"}) leaves Error
// nil.
type moonrakerErrorResponse struct {
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// parseMoonrakerError checks a Moonraker HTTP 200 response body for an
// embedded error field. It returns nil if the body is empty, unparsable, or
// has no error field — callers should treat those as success. If an error
// field is present, it returns an error wrapping its message.
func parseMoonrakerError(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	var r moonrakerErrorResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil
	}
	if r.Error != nil {
		return fmt.Errorf("moonraker error: %s", r.Error.Message)
	}
	return nil
}

// --- Functions ---

// parseAPIReport parses a response from GET /api/printer.
func parseAPIReport(data []byte) (*apiPrinterResponse, error) {
	var r apiPrinterResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// parseQueryReport parses a response from GET /printer/objects/query.
func parseQueryReport(data []byte) (*moonrakerQueryResponse, error) {
	var r moonrakerQueryResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Suffix patterns for the slicer estimate embedded in a Snapmaker G-code
// filename: "_16h33m.gcode", or "_16h.gcode" for a whole-hour estimate.
// Case-insensitive because the app has been seen writing both "16h33m" and
// "16H33M".
var (
	estimateHMSuffixRe = regexp.MustCompile(`(?i)_(\d+)h(\d+)m\.gcode$`)
	estimateHSuffixRe  = regexp.MustCompile(`(?i)_(\d+)h\.gcode$`)
)

// estimatedTimeFromFilename extracts the slicer's total print-time estimate
// that the Snapmaker app embeds in the G-code filename it sends, returning it
// in seconds. A live example: "Stoner Kit - Body_PETG_16h33m.gcode" -> 59580.
//
// This is the only total-duration source Moonraker offers. Its own
// print_stats.total_duration is wall-clock time since the job started (pauses
// included), not the plan, and there is no remaining-time field at all — while
// the vendor phone app counts down from exactly this filename figure, so
// sourcing the dashboard's total here is what makes the two agree.
//
// The pattern is anchored to the end of the name because the estimate is
// always the app's final suffix token; a "16h33m" earlier in a model name is
// not an estimate. The hours-only "_<Xh>.gcode" variant is accepted too, since
// whole-hour estimates are written without the minutes part.
//
// Reports (0, false) when the name carries no estimate — a file sent from
// something other than the Snapmaker app, or a hand-named G-code.
func estimatedTimeFromFilename(name string) (int, bool) {
	if m := estimateHMSuffixRe.FindStringSubmatch(name); m != nil {
		hours, _ := strconv.Atoi(m[1])
		minutes, _ := strconv.Atoi(m[2])
		return hours*3600 + minutes*60, true
	}
	if m := estimateHSuffixRe.FindStringSubmatch(name); m != nil {
		hours, _ := strconv.Atoi(m[1])
		return hours * 3600, true
	}
	return 0, false
}

// mapMoonrakerState converts Moonraker state.text + flags into canonical state.
func mapMoonrakerState(stateText string, flags *stateFlags) string {
	// Priority order: flags first (more reliable), then text.
	if flags != nil {
		switch {
		case flags.Printing:
			return "printing"
		case flags.Paused:
			return "paused"
		case flags.Error:
			return "error"
		}
	}
	switch stateText {
	case "Operational":
		return "idle"
	case "Printing":
		return "printing"
	case "Paused":
		return "paused"
	case "Error":
		return "error"
	case "Complete", "Cancelled":
		return "complete"
	default:
		return "unknown"
	}
}
