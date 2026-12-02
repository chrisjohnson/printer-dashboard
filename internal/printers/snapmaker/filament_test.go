package snapmaker

import (
	"encoding/json"
	"testing"
)

// Tests for the U1 filament parse: print_task_config / filament_feed left /
// filament_feed right / toolhead / filament_detect, and the vendor-neutral
// per-toolhead view buildToolheads() produces from them.
//
// The fixtures are shaped like the responses a live U1 was actually observed to
// give (read-only GETs; see docs/printer-protocol-reference.md §9.7) with
// invented values — no real printer, account or network identifier appears
// here.

// queryResponseOf parses a whole /printer/objects/query response the way the
// driver receives one, so the fixtures below stay in wire form rather than
// becoming a Go literal that could drift from what Moonraker sends.
func queryResponseOf(t *testing.T, body string) *moonrakerQueryResponse {
	t.Helper()
	resp, err := parseQueryReport([]byte(body))
	if err != nil {
		t.Fatalf("parseQueryReport: %v", err)
	}
	if resp.Result.Status == nil {
		t.Fatal("response carried no status object")
	}
	return resp
}

// queryStatusOf parses a whole /printer/objects/query response and hands back
// its status object.
func queryStatusOf(t *testing.T, body string) *queryStatus {
	t.Helper()
	return queryResponseOf(t, body).Result.Status
}

// liveFilamentResponse is a mixed fleet state: T0 and T1 loaded with named
// spools, T2 and T3 empty, T1 the active toolhead.
const liveFilamentResponse = `{
  "result": {
    "eventtime": 1392420.5,
    "status": {
      "print_stats": {"state": "printing", "filename": "cube_PLA_1h0m.gcode"},
      "print_task_config": {
        "filament_vendor": ["Stubmaker", "Stubmaker", "NONE", "NONE"],
        "filament_type": ["PLA", "PETG", "NONE", "NONE"],
        "filament_sub_type": ["StubSpeed", "StubLite", "NONE", "NONE"],
        "filament_color": [4281558732, 4291590656, 4294967295, 4294967295],
        "filament_color_rgba": ["3366CCFF", "CC7A00FF", "FFFFFFFF", "FFFFFFFF"],
        "filament_official": [false, false, false, false],
        "filament_exist": [true, true, false, false],
        "filament_sku": [0, 0, 0, 0]
      },
      "toolhead": {"extruder": "extruder1", "homed_axes": "xyz"},
      "filament_feed left": {
        "extruder0": {
          "module_exist": true, "filament_detected": true, "disable_auto": false,
          "channel_state": "load_finish", "channel_error": "ok",
          "channel_error_state": "none", "channel_action_state": "load_finish"
        },
        "extruder1": {
          "module_exist": true, "filament_detected": true, "disable_auto": false,
          "channel_state": "load_finish", "channel_error": "ok",
          "channel_error_state": "none", "channel_action_state": "load_finish"
        }
      },
      "filament_feed right": {
        "extruder2": {
          "module_exist": true, "filament_detected": false, "disable_auto": false,
          "channel_state": "wait_insert", "channel_error": "ok",
          "channel_error_state": "none", "channel_action_state": "unload_finish"
        },
        "extruder3": {
          "module_exist": true, "filament_detected": false, "disable_auto": false,
          "channel_state": "wait_insert", "channel_error": "ok",
          "channel_error_state": "none", "channel_action_state": "unload_finish"
        }
      },
      "filament_detect": {"info": [
        {"VENDOR": "NONE", "MAIN_TYPE": "NONE", "SUB_TYPE": "NONE", "ARGB_COLOR": 4294967295, "LENGTH": 0, "WEIGHT": 0},
        {"VENDOR": "NONE", "MAIN_TYPE": "NONE", "SUB_TYPE": "NONE", "ARGB_COLOR": 4294967295, "LENGTH": 0, "WEIGHT": 0},
        {"VENDOR": "NONE", "MAIN_TYPE": "NONE", "SUB_TYPE": "NONE", "ARGB_COLOR": 4294967295, "LENGTH": 0, "WEIGHT": 0},
        {"VENDOR": "NONE", "MAIN_TYPE": "NONE", "SUB_TYPE": "NONE", "ARGB_COLOR": 4294967295, "LENGTH": 0, "WEIGHT": 0}
      ]}
    }
  }
}`

func TestBuildToolheads_LoadedAndEmptyFilament(t *testing.T) {
	heads, active := buildToolheads(queryStatusOf(t, liveFilamentResponse))

	if len(heads) != 4 {
		t.Fatalf("got %d toolheads; want 4 (one slot per U1 toolhead)", len(heads))
	}
	if active != 1 {
		t.Errorf("active toolhead = %d; want 1 (toolhead.extruder was extruder1)", active)
	}

	tests := []struct {
		index            int
		material, sub    string
		vendor, color    string
		loaded           bool
		channel, errCode string
	}{
		{0, "PLA", "StubSpeed", "Stubmaker", "3366CCFF", true, "load_finish", ""},
		{1, "PETG", "StubLite", "Stubmaker", "CC7A00FF", true, "load_finish", ""},
		{2, "", "", "", "", false, "wait_insert", ""},
		{3, "", "", "", "", false, "wait_insert", ""},
	}
	for _, want := range tests {
		h := heads[want.index]
		if h.Index != want.index {
			t.Errorf("heads[%d].Index = %d", want.index, h.Index)
		}
		if h.Material != want.material || h.SubType != want.sub || h.Vendor != want.vendor {
			t.Errorf("T%d identity = %q/%q/%q; want %q/%q/%q",
				want.index, h.Material, h.SubType, h.Vendor, want.material, want.sub, want.vendor)
		}
		if h.Color != want.color {
			t.Errorf("T%d.Color = %q; want %q", want.index, h.Color, want.color)
		}
		if h.Loaded != want.loaded {
			t.Errorf("T%d.Loaded = %v; want %v", want.index, h.Loaded, want.loaded)
		}
		if h.Channel != want.channel {
			t.Errorf("T%d.Channel = %q; want %q", want.index, h.Channel, want.channel)
		}
		if h.Error != want.errCode {
			t.Errorf("T%d.Error = %q; want %q (\"ok\" is the healthy value and must read as no error)",
				want.index, h.Error, want.errCode)
		}
	}
}

func TestBuildToolheads_AbsentFilamentObjects(t *testing.T) {
	// A printer (or an older firmware) that answers the query without any of the
	// filament objects must produce an empty, non-nil slice — that is what lets
	// the browser clear a panel it had already drawn.
	for _, body := range []string{
		`{"result":{"status":{"print_stats":{"state":"standby"}}}}`,
		`{"result":{"status":{}}}`,
	} {
		heads, active := buildToolheads(queryStatusOf(t, body))
		if heads == nil {
			t.Fatal("buildToolheads returned nil; must be non-nil so the field serializes as []")
		}
		if len(heads) != 0 {
			t.Errorf("got %d toolheads from %s; want 0", len(heads), body)
		}
		if active != -1 {
			t.Errorf("active = %d; want -1 when the printer named no toolhead", active)
		}
	}
	// A response with no status object at all (Moonraker can answer `{"result":
	// {}}` when Klippy is not connected) is the same nothing-to-show case.
	heads, active := buildToolheads(nil)
	if heads == nil || len(heads) != 0 || active != -1 {
		t.Errorf("buildToolheads(nil) = %v/%d; want an empty non-nil slice and -1", heads, active)
	}
}

func TestBuildToolheads_NullFilamentValues(t *testing.T) {
	// Every shape here is a value the driver has to shrug off: a null module, a
	// null channel sub-object, nulls inside the parallel arrays, and arrays
	// whose elements are the wrong type entirely.
	const body = `{"result":{"status":{
      "print_task_config": {
        "filament_vendor": ["Stubmaker", null, 42],
        "filament_type": [null, "PETG"],
        "filament_color": [null, "not-a-number"],
        "filament_color_rgba": [null],
        "filament_exist": [null, true]
      },
      "toolhead": null,
      "filament_feed left": null,
      "filament_feed right": {"extruder2": null, "extruder9": {"channel_state": "x"}, "nonsense": 7},
      "filament_detect": {"info": [null, {"VENDOR": 3, "MAIN_TYPE": null}]}
    }}}`

	heads, active := buildToolheads(queryStatusOf(t, body))
	if len(heads) != 4 {
		t.Fatalf("got %d toolheads; want 4", len(heads))
	}
	if active != -1 {
		t.Errorf("active = %d; want -1 for a null toolhead object", active)
	}
	// T0: exist is null, so the feeder's view is the fallback — and the left
	// module is null too, so nothing claims filament: not loaded.
	if heads[0].Loaded {
		t.Errorf("T0.Loaded = true; want false (every source for it was null)")
	}
	if heads[0].Color != "" {
		t.Errorf("T0.Color = %q; want no colour", heads[0].Color)
	}
	// T1: exist true, type PETG, colour arrays missing or null → no colour.
	if !heads[1].Loaded || heads[1].Material != "PETG" || heads[1].Color != "" {
		t.Errorf("T1 = %+v; want loaded PETG with no colour", heads[1])
	}
	// T2: a null channel sub-object is a silent channel, not a crash.
	if heads[2].Channel != "" || heads[2].Error != "" {
		t.Errorf("T2 = %+v; want a silent channel", heads[2])
	}
	// The unknown key "extruder9" and the non-object "nonsense" are ignored.
	if heads[3].Channel != "" {
		t.Errorf("T3.Channel = %q; want empty (extruder9 is not a U1 toolhead)", heads[3].Channel)
	}
}

func TestBuildToolheads_UnknownChannelState(t *testing.T) {
	// The feeder state machine is only partly documented. An unrecognised state
	// must pass through verbatim (the UI classifies what it knows and shows the
	// rest as-is) and must not change whether the channel reads as loaded — that
	// is filament_exist's job, not the state string's.
	const body = `{"result":{"status":{
      "print_task_config": {"filament_type": ["PLA","PLA","PLA","PLA"],
                            "filament_exist": [true,true,true,true],
                            "filament_color_rgba": ["112233FF","112233FF","112233FF","112233FF"]},
      "filament_feed left": {
        "extruder0": {"channel_state": "load_feeding", "channel_error": "ok"},
        "extruder1": {"channel_state": "quux_state", "channel_error": "ok"}
      },
      "filament_feed right": {
        "extruder2": {"channel_state": "", "channel_error": "ok"},
        "extruder3": {"channel_state": 17, "channel_error": "ok"}
      }
    }}}`

	heads, _ := buildToolheads(queryStatusOf(t, body))
	want := []string{"load_feeding", "quux_state", "", ""}
	for i, w := range want {
		if heads[i].Channel != w {
			t.Errorf("T%d.Channel = %q; want %q", i, heads[i].Channel, w)
		}
		if !heads[i].Loaded {
			t.Errorf("T%d.Loaded = false; want true (filament_exist said so regardless of state)", i)
		}
		if heads[i].Color != "112233FF" {
			t.Errorf("T%d.Color = %q; want the spool colour", i, heads[i].Color)
		}
	}
}

func TestBuildToolheads_ChannelErrorPassthrough(t *testing.T) {
	const body = `{"result":{"status":{
      "print_task_config": {"filament_exist": [true,true,false,false]},
      "filament_feed left": {
        "extruder0": {"channel_state": "load_finish", "channel_error": "no_filament", "filament_detected": true},
        "extruder1": {"channel_state": "unload_fail", "channel_error": "residual_filament", "filament_detected": false}
      },
      "filament_feed right": {
        "extruder2": {"channel_state": "wait_insert", "channel_error": "OK"},
        "extruder3": {"channel_state": "wait_insert", "channel_error": null}
      }
    }}}`

	heads, _ := buildToolheads(queryStatusOf(t, body))
	if heads[0].Error != "no_filament" {
		t.Errorf("T0.Error = %q; want no_filament", heads[0].Error)
	}
	if heads[1].Error != "residual_filament" {
		t.Errorf("T1.Error = %q; want residual_filament", heads[1].Error)
	}
	// "OK" in any casing is the healthy value, and so is a null.
	if heads[2].Error != "" || heads[3].Error != "" {
		t.Errorf("T2/T3 errors = %q/%q; want empty for a healthy channel", heads[2].Error, heads[3].Error)
	}
}

func TestBuildToolheads_ArgbColorFallback(t *testing.T) {
	// When filament_color_rgba is missing (older firmware, or a channel the task
	// config never filled), the ARGB integer is the colour source.
	const body = `{"result":{"status":{
      "print_task_config": {
        "filament_exist": [true, true, true, true],
        "filament_color": [4281558732, 4278190335, 4278190080, 4294967295],
        "filament_color_rgba": [null, "CC7A00FF", null, null]
      }
    }}}`

	heads, _ := buildToolheads(queryStatusOf(t, body))
	// T3's only colour source is the FFFFFFFF sentinel, so it reads as
	// colour-unknown rather than as a white spool.
	want := []string{"3366CCFF", "CC7A00FF", "000000FF", ""}
	for i, w := range want {
		if heads[i].Color != w {
			t.Errorf("T%d.Color = %q; want %q", i, heads[i].Color, w)
		}
	}
}

func TestArgbToRGBA_ToolheadColors(t *testing.T) {
	// Synthetic stand-ins for the integers the owner's U1 reports (same
	// ARGB→RGBA rotation, none of its actual spool colours), plus the no-colour
	// sentinel.
	tests := []struct {
		argb int64
		want string
	}{
		{4281558732, "3366CCFF"}, // 0xFF3366CC
		{4278233727, "00AA7FFF"}, // 0xFF00AA7F
		{4291590656, "CC7A00FF"}, // 0xFFCC7A00
		{4294967295, "FFFFFFFF"},
		{0, "00000000"},
	}
	for _, tc := range tests {
		if got := argbToRGBA(tc.argb); got != tc.want {
			t.Errorf("argbToRGBA(%d) = %q; want %q", tc.argb, got, tc.want)
		}
	}
}

func TestNormalizeToolheadColor(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"3366CCFF", "3366CCFF"},
		{"3366ccff", "3366CCFF"},
		{"#3366CCFF", "3366CCFF"},
		{" 3366CCFF ", "3366CCFF"},
		{"3366CC", "3366CCFF"},   // 6-digit RGB gains an opaque alpha
		{"", ""},
		{"NONE", ""},             // the vendor's no-value token
		{"GGGGGG", ""},           // not hex
		{"12345", ""},            // wrong length
		{"'; background:url(x)", ""}, // markup must never reach a style attribute
	}
	for _, tc := range tests {
		if got := normalizeColor(tc.in); got != tc.want {
			t.Errorf("normalizeColor(%q) = %q; want %q", tc.in, got, tc.want)
		}
	}
}

func TestBuildToolheads_NoColorWhenEmpty(t *testing.T) {
	// An empty channel reports FFFFFFFF, which is "no colour" and not a white
	// spool: painting a swatch there would claim a filament that is not there.
	// A *loaded* channel reporting the same sentinel is the ambiguous case —
	// either a white spool or a tag that said nothing — and it is treated the
	// same way, because "colour unknown" is honest and a white disc is a claim.
	const body = `{"result":{"status":{
      "print_task_config": {
        "filament_exist": [false, true, true],
        "filament_color_rgba": ["FFFFFFFF", "FFFFFFFF", "00FF00FF"],
        "filament_color": [4294967295, 4294967295, 4278255360]
      }
    }}}`
	heads, _ := buildToolheads(queryStatusOf(t, body))
	if heads[0].Color != "" {
		t.Errorf("T0.Color = %q; want empty for a channel the printer says is empty", heads[0].Color)
	}
	if heads[1].Color != "" {
		t.Errorf("T1.Color = %q; want the white sentinel read as no colour", heads[1].Color)
	}
	if heads[2].Color != "00FF00FF" {
		t.Errorf("T2.Color = %q; want the real colour kept", heads[2].Color)
	}
}

func TestBuildToolheads_FilamentDetectFallback(t *testing.T) {
	// print_task_config is the authoritative source, but a channel it leaves as
	// NONE may still be described by the raw RFID read — that is the only place
	// an unrecognised-by-the-task spool can come from.
	const body = `{"result":{"status":{
      "print_task_config": {
        "filament_type": ["NONE","NONE","NONE","NONE"],
        "filament_exist": [true, true, false, false],
        "filament_color_rgba": ["FFFFFFFF","FFFFFFFF","FFFFFFFF","FFFFFFFF"]
      },
      "filament_detect": {"info": [
        {"VENDOR": "Stubmaker", "MAIN_TYPE": "PLA", "SUB_TYPE": "StubLite", "ARGB_COLOR": 4291590656},
        {"VENDOR": "NONE", "MAIN_TYPE": "NONE", "SUB_TYPE": "NONE", "ARGB_COLOR": 4294967295},
        {"VENDOR": "NONE", "MAIN_TYPE": "NONE", "SUB_TYPE": "NONE", "ARGB_COLOR": 4294967295},
        {"VENDOR": "NONE", "MAIN_TYPE": "NONE", "SUB_TYPE": "NONE", "ARGB_COLOR": 4294967295}
      ]}
    }}}`
	heads, _ := buildToolheads(queryStatusOf(t, body))

	if heads[0].Material != "PLA" || heads[0].SubType != "StubLite" || heads[0].Vendor != "Stubmaker" {
		t.Errorf("T0 = %+v; want the RFID identity used as the fallback", heads[0])
	}
	if heads[0].Color != "CC7A00FF" {
		t.Errorf("T0.Color = %q; want the RFID ARGB colour converted", heads[0].Color)
	}
	// An all-NONE card is not an identity: the slot stays unknown-but-loaded
	// rather than inventing a material.
	if heads[1].Material != "" || heads[1].Color != "" {
		t.Errorf("T1 = %+v; want a loaded channel with nothing known about it", heads[1])
	}
	if !heads[1].Loaded {
		t.Error("T1.Loaded = false; filament_exist said otherwise")
	}
}

func TestBuildToolheads_MissingModuleAndDetectedFallback(t *testing.T) {
	// No print_task_config at all: the feeder sensors are the only existence
	// source. And a module that reports module_exist:false has no filament
	// whatever its sensor said — the printer unplugged the feeder box.
	const body = `{"result":{"status":{
      "filament_feed left": {
        "extruder0": {"module_exist": true, "filament_detected": true, "channel_state": "load_finish"},
        "extruder1": {"module_exist": false, "filament_detected": true, "channel_state": "wait_insert"}
      }
    }}}`
	heads, active := buildToolheads(queryStatusOf(t, body))
	if len(heads) != 4 {
		t.Fatalf("got %d toolheads; want 4", len(heads))
	}
	if !heads[0].Loaded {
		t.Error("T0 should read as loaded from filament_detected")
	}
	if heads[1].Loaded {
		t.Error("T1 must not read as loaded: its feeder module is not present")
	}
	if heads[1].Color != "" {
		t.Errorf("T1.Color = %q; want cleared with the absent module", heads[1].Color)
	}
	if active != -1 {
		t.Errorf("active = %d; want -1 when toolhead was not queried", active)
	}
}

func TestExtruderIndex(t *testing.T) {
	tests := []struct {
		in   string
		want int
	}{
		{"extruder", 0},   // Klipper's name for tool 0
		{"extruder1", 1},
		{"extruder2", 2},
		{"extruder3", 3},
		{" extruder2 ", 2},
		{"extruder4", -1}, // out of range for a U1
		{"extruder99", -1},
		{"", -1},
		{"tool0", -1},
		{"garbage", -1},
		{"extruderx", -1},
	}
	for _, tc := range tests {
		if got := extruderIndex(tc.in); got != tc.want {
			t.Errorf("extruderIndex(%q) = %d; want %d", tc.in, got, tc.want)
		}
	}
}

func TestParseToolheadExtruder(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want int
	}{
		{"tool 0 spelled plain", `{"extruder":"extruder"}`, 0},
		{"tool 2", `{"extruder":"extruder2"}`, 2},
		{"missing key", `{}`, -1},
		{"null object", `null`, -1},
		{"wrong type", `{"extruder":3}`, -1},
		{"garbage", `not json`, -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseToolheadExtruder(json.RawMessage(tc.raw)); got != tc.want {
				t.Errorf("parseToolheadExtruder(%s) = %d; want %d", tc.raw, got, tc.want)
			}
		})
	}
}
