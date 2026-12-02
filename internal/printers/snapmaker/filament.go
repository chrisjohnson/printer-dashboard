package snapmaker

// The U1's filament surface: what is loaded in each of its four toolhead
// channels, in what colour, and which toolhead the printer is using.
//
// This is the filament half of the /printer/objects/query parse (the raw fields
// live on queryStatus in parser.go). Everything here is written to be tolerant
// rather than strict, for two reasons. The objects are Snapmaker extensions to
// Klipper, so their value types are documented by a fork, not by Moonraker, and
// a firmware update is free to change them; and a decode failure here would fail
// the whole query response, which would take print progress and layer counts
// down with a filament surprise. So nothing here returns an error: an absent
// object, a null, a wrong-typed value or an unrecognised state all decode to the
// zero value for that one field and the rest of the panel still fills in.
//
// Shapes are from read-only queries against a live U1 (see
// docs/printer-protocol-reference.md §9.7 for what was verified and
// docs/printer-protocol-unverified.md for what could not be).

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/chrisjohnson/printer-dashboard/internal/printers"
)

// u1ToolheadCount is how many toolheads the U1 has: T0-T3, each with its own
// motorised feeder channel and RFID reader. The panel always shows this many
// slots when the printer reports any filament data at all, because a channel
// the printer said nothing about is still a real, empty channel on this machine.
const u1ToolheadCount = 4

// noneToken is what every Snapmaker filament string uses for "no value" —
// including the colour arrays, whose "no colour" is the literal white
// FFFFFFFF alongside it.
const noneToken = "NONE"

// noColorSentinel is the value an empty channel reports in filament_color /
// filament_color_rgba: opaque white, next to NONE material and exist:false.
//
// It is treated as "no colour" on a loaded channel too. A genuinely white
// spool therefore renders as colour-unknown rather than as a white swatch —
// the deliberate trade, because the alternative is painting a white disc on
// every channel whose tag said nothing, which is a claim about filament the
// printer did not make. Nothing observed on a live U1 distinguishes the two.
const noColorSentinel = "FFFFFFFF"

// --- Tolerant JSON accessors -----------------------------------------------

// objectFields decodes a JSON object into its raw members. Anything that is not
// an object — null, an array, a string, garbage, or the empty RawMessage of a
// key the printer never sent — yields nil, which every caller reads as "the
// printer said nothing".
func objectFields(raw json.RawMessage) map[string]json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil
	}
	return fields
}

// arrayItems decodes a JSON array of raw members. Non-arrays yield nil.
func arrayItems(raw json.RawMessage) []json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	return items
}

// rawString returns v as a string, or "" for null and for anything that is not
// a string. Numbers are deliberately not stringified: a number where the
// firmware used to put a word is "unknown", not "0".
func rawString(v json.RawMessage) string {
	if len(v) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// rawBool returns v as a bool plus whether v actually was one. The second result
// is what lets a caller tell "the printer said false" apart from "the printer
// said nothing", which matters because the two mean different things for
// filament_exist.
func rawBool(v json.RawMessage) (bool, bool) {
	if len(v) == 0 {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(v, &b); err != nil {
		return false, false
	}
	return b, true
}

// rawInt returns v as an int64 plus whether v actually was a number. Floats are
// accepted and truncated (JSON has no integer type, so a firmware that marshals
// 4281558732 as 4.293340957e9 is still saying the same thing).
func rawInt(v json.RawMessage) (int64, bool) {
	if len(v) == 0 {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(v, &f); err != nil {
		return 0, false
	}
	return int64(f), true
}

// materialOf normalises one of the printer's material/vendor strings: "NONE"
// and "" both mean "unknown" and are reported as "".
func materialOf(s string) string {
	if s == "" {
		return ""
	}
	if strings.EqualFold(s, noneToken) {
		return ""
	}
	return s
}

// argbToRGBA converts a Snapmaker ARGB integer (0xAARRGGBB, as the printer
// sends it in filament_color / ARGB_COLOR) to the 8-hex RRGGBBAA form the UI
// uses for both AMS trays and toolhead slots.
func argbToRGBA(argb int64) string {
	v := uint32(argb)
	a := (v >> 24) & 0xFF
	r := (v >> 16) & 0xFF
	g := (v >> 8) & 0xFF
	b := v & 0xFF
	return fmt.Sprintf("%02X%02X%02X%02X", r, g, b, a)
}

// hexDigits is what a colour string is allowed to contain once normalised.
func isHex(s string) bool {
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
		case c >= 'A' && c <= 'F':
		case c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return len(s) > 0
}

// normalizeColor accepts the printer's two colour spellings — the
// filament_color_rgba strings ("3366CCFF") and, as a fallback, a converted
// ARGB integer — and returns 8 hex digits, RRGGBBAA, upper case. Anything that
// is not a colour comes back as "", which the UI renders as "no colour" rather
// than as black.
//
// A 6-digit value is treated as RGB with a full alpha, since that is what
// filament_color_multi's per-colour strings look like.
func normalizeColor(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "#")))
	if !isHex(s) {
		return ""
	}
	switch len(s) {
	case 8:
		return s
	case 6:
		return s + "FF"
	default:
		return ""
	}
}

// --- Decoded views of each object -------------------------------------------

// taskConfigChannel is one channel's slice of print_task_config's parallel
// arrays. This is where the loaded spool data actually lives: the vendor names
// every channel's filament as element i of filament_type[i], filament_color[i],
// filament_exist[i] and friends.
type taskConfigChannel struct {
	Vendor    string
	Type      string
	SubType   string
	ColorRGBA string
	ColorARGB int64
	HasARGB   bool
	Exist     bool
	HasExist  bool
}

// parsePrintTaskConfig reads print_task_config's per-channel arrays. The arrays
// are parallel and are not guaranteed to be the same length, so each is indexed
// independently and a short or missing array simply contributes nothing.
func parsePrintTaskConfig(raw json.RawMessage) []taskConfigChannel {
	fields := objectFields(raw)
	if len(fields) == 0 {
		return nil
	}
	vendors := arrayItems(fields["filament_vendor"])
	types := arrayItems(fields["filament_type"])
	subTypes := arrayItems(fields["filament_sub_type"])
	argbs := arrayItems(fields["filament_color"])
	rgbas := arrayItems(fields["filament_color_rgba"])
	exists := arrayItems(fields["filament_exist"])

	n := len(types)
	if len(vendors) > n {
		n = len(vendors)
	}
	if len(rgbas) > n {
		n = len(rgbas)
	}
	if len(exists) > n {
		n = len(exists)
	}
	if n == 0 {
		return nil
	}

	out := make([]taskConfigChannel, n)
	at := func(items []json.RawMessage, i int) json.RawMessage {
		if i < len(items) {
			return items[i]
		}
		return nil
	}
	for i := 0; i < n; i++ {
		ch := &out[i]
		ch.Vendor = materialOf(rawString(at(vendors, i)))
		ch.Type = materialOf(rawString(at(types, i)))
		ch.SubType = materialOf(rawString(at(subTypes, i)))
		ch.ColorRGBA = normalizeColor(rawString(at(rgbas, i)))
		ch.ColorARGB, ch.HasARGB = rawInt(at(argbs, i))
		ch.Exist, ch.HasExist = rawBool(at(exists, i))
	}
	return out
}

// feedChannel is one extruderN sub-object of a filament_feed module. The U1 has
// two feeder modules, "filament_feed left" (channels 0,1) and "filament_feed
// right" (channels 2,3), each keyed by the extruder its channel drives.
type feedChannel struct {
	ModuleExist    bool
	HasModuleExist bool
	Detected       bool
	DisableAuto    bool
	State          string
	Error          string
	ErrorState     string
	ActionState    string
}

// extruderIndex maps a Klipper extruder object name to its toolhead number:
// "extruder" is tool 0, "extruder1" is tool 1, and so on. Anything else (an
// unexpected name, a null, a number) comes back as -1 — unknown, never a guess.
func extruderIndex(name string) int {
	name = strings.TrimSpace(name)
	if name == "" {
		return -1
	}
	if name == "extruder" {
		return 0
	}
	if !strings.HasPrefix(name, "extruder") {
		return -1
	}
	n, err := strconv.Atoi(strings.TrimPrefix(name, "extruder"))
	if err != nil || n < 0 || n >= u1ToolheadCount {
		return -1
	}
	return n
}

// parseFilamentFeed reads one filament_feed module object into a map keyed by
// toolhead index. Keys are "extruder0".."extruder3" on the live printer; the
// bare "extruder" spelling is accepted too because that is Klipper's name for
// tool 0 elsewhere (toolhead.extruder). A null module — what Moonraker returns
// for an object that is not configured — yields an empty map.
func parseFilamentFeed(raw json.RawMessage) map[int]feedChannel {
	fields := objectFields(raw)
	if len(fields) == 0 {
		return nil
	}
	out := make(map[int]feedChannel, len(fields))
	for key, val := range fields {
		idx := extruderIndex(key)
		if idx < 0 {
			continue
		}
		sub := objectFields(val)
		if len(sub) == 0 {
			// A null or malformed channel: record the slot as present but
			// silent, so the panel still shows T<idx> as unknown rather than
			// dropping it.
			out[idx] = feedChannel{}
			continue
		}
		ch := feedChannel{}
		ch.ModuleExist, ch.HasModuleExist = rawBool(sub["module_exist"])
		ch.Detected, _ = rawBool(sub["filament_detected"])
		ch.DisableAuto, _ = rawBool(sub["disable_auto"])
		ch.State = rawString(sub["channel_state"])
		ch.Error = rawString(sub["channel_error"])
		ch.ErrorState = rawString(sub["channel_error_state"])
		ch.ActionState = rawString(sub["channel_action_state"])
		out[idx] = ch
	}
	return out
}

// detectChannel is one entry of filament_detect's info array — the raw RFID card
// read for a channel. Observed on a live U1 as all-NONE even for the three
// loaded channels, so it is only a fallback source for spools the print task
// does not describe; the fields that would give remaining length/weight
// (LENGTH, WEIGHT) were observed 0 and are not relied on.
type detectChannel struct {
	Vendor    string
	Type      string
	SubType   string
	ColorARGB int64
	HasARGB   bool
	HasCard   bool
}

func parseFilamentDetect(raw json.RawMessage) []detectChannel {
	fields := objectFields(raw)
	if len(fields) == 0 {
		return nil
	}
	items := arrayItems(fields["info"])
	if len(items) == 0 {
		return nil
	}
	out := make([]detectChannel, len(items))
	for i, item := range items {
		entry := objectFields(item)
		if len(entry) == 0 {
			continue
		}
		ch := &out[i]
		ch.Vendor = materialOf(rawString(entry["VENDOR"]))
		ch.Type = materialOf(rawString(entry["MAIN_TYPE"]))
		ch.SubType = materialOf(rawString(entry["SUB_TYPE"]))
		ch.ColorARGB, ch.HasARGB = rawInt(entry["ARGB_COLOR"])
		// Anything whose vendor and type are both NONE is an unread card, not
		// an unidentified spool — the difference decides whether it may be used
		// as a fallback at all.
		ch.HasCard = ch.Vendor != "" || ch.Type != "" || ch.SubType != ""
	}
	return out
}

// parseToolheadExtruder reads toolhead.extruder — the name of the extruder the
// toolhead is currently carrying, i.e. which toolhead is active. -1 when the
// object is absent or says something unrecognisable.
func parseToolheadExtruder(raw json.RawMessage) int {
	fields := objectFields(raw)
	if len(fields) == 0 {
		return -1
	}
	return extruderIndex(rawString(fields["extruder"]))
}

// --- The vendor-neutral view ------------------------------------------------

// buildToolheads folds the filament objects of one query response into the
// printer-agnostic per-toolhead view the UI renders.
//
// It always returns a non-nil slice: empty when the printer reported no
// filament objects at all (so the panel is hidden and, more importantly, so a
// status that has lost its filament data can clear a previously populated one
// through the browser's merge-with-cache), otherwise one entry per U1 toolhead.
//
// The second result is the active toolhead index, or -1 when unknown.
func buildToolheads(s *queryStatus) ([]printers.ToolheadFilament, int) {
	active := -1
	if s == nil {
		return []printers.ToolheadFilament{}, active
	}

	task := parsePrintTaskConfig(s.PrintTaskConfig)
	detect := parseFilamentDetect(s.FilamentDetect)
	feeds := parseFilamentFeed(s.FilamentFeedL)
	for idx, ch := range parseFilamentFeed(s.FilamentFeedR) {
		if _, seen := feeds[idx]; !seen {
			if feeds == nil {
				feeds = map[int]feedChannel{}
			}
			feeds[idx] = ch
		}
	}
	active = parseToolheadExtruder(s.Toolhead)

	if len(task) == 0 && len(detect) == 0 && len(feeds) == 0 {
		return []printers.ToolheadFilament{}, active
	}

	atTask := func(i int) *taskConfigChannel {
		if i < len(task) {
			return &task[i]
		}
		return nil
	}
	atDetect := func(i int) *detectChannel {
		if i < len(detect) {
			return &detect[i]
		}
		return nil
	}

	heads := make([]printers.ToolheadFilament, 0, u1ToolheadCount)
	for i := 0; i < u1ToolheadCount; i++ {
		head := printers.ToolheadFilament{Index: i}
		tc, dc := atTask(i), atDetect(i)
		fc, hasFeed := feeds[i]

		// Spool identity: the print task is the authoritative source (it is
		// what the slicer and the app read back), and the raw RFID card is the
		// fallback for anything it leaves as NONE.
		if tc != nil {
			head.Material, head.SubType, head.Vendor = tc.Type, tc.SubType, tc.Vendor
		}
		if dc != nil && dc.HasCard {
			if head.Material == "" {
				head.Material = dc.Type
			}
			if head.SubType == "" {
				head.SubType = dc.SubType
			}
			if head.Vendor == "" {
				head.Vendor = dc.Vendor
			}
		}

		// Is there filament in this channel? filament_exist is the printer's own
		// statement; the feeder's sensor is the fallback when the print task
		// said nothing (an absent array, a null element).
		switch {
		case tc != nil && tc.HasExist:
			head.Loaded = tc.Exist
		case hasFeed:
			head.Loaded = fc.Detected
		}

		// Colour only for a channel the printer says is loaded, and only when
		// somebody actually named one: an empty channel reports FFFFFFFF, and
		// the print task repeats that sentinel for a loaded spool whose colour
		// it does not know (see noColorSentinel). Sources are tried most- to
		// least-authoritative, each skipped when it holds the sentinel.
		if head.Loaded {
			candidates := []string{}
			if tc != nil {
				if tc.ColorRGBA != "" {
					candidates = append(candidates, tc.ColorRGBA)
				}
				if tc.HasARGB {
					candidates = append(candidates, argbToRGBA(tc.ColorARGB))
				}
			}
			if dc != nil && dc.HasCard && dc.HasARGB {
				candidates = append(candidates, argbToRGBA(dc.ColorARGB))
			}
			for _, c := range candidates {
				if c != noColorSentinel {
					head.Color = c
					break
				}
			}
		}

		// Channel state and error come straight from the feeder module, verbatim
		// (see the ToolheadFilament.Channel doc for why they are not
		// normalised). "ok" is the healthy value and is reported as no error.
		if hasFeed {
			head.Channel = fc.State
			if fc.Error != "" && !strings.EqualFold(fc.Error, "ok") {
				head.Error = fc.Error
			}
			// A module that is not even present has nothing to say about its
			// channels; say so by leaving the slot empty rather than trusting a
			// stale filament_detected.
			if fc.HasModuleExist && !fc.ModuleExist {
				head.Loaded = false
				head.Color = ""
			}
		}

		heads = append(heads, head)
	}
	return heads, active
}
