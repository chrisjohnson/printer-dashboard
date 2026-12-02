package printers

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestPrinterStatusAlwaysSerializesHMSFields locks in the serialization
// contract behind the "dismissed notice comes straight back" bug.
//
// The browser merges every WebSocket push over its cached copy of a printer and
// only lets a field that is actually present override (mergeWithCache() in
// internal/server/onboarding.go), and it skips null the same way. So while
// hms_errors/hms_warnings carried `omitempty`, "there is nothing to show" was
// invisible on the wire: the key was absent, the cached array survived, and the
// next updateCard() re-rendered rows the server had already removed — no
// printer action required. Both keys must therefore always be emitted.
//
// The empty-but-present case is what the server actually sends: its
// filterDismissedHMS normalizes both slices to empty (never nil) before
// marshaling. The nil case is asserted too, because it is what a driver's
// cached status looks like before any report arrives — the keys must still be
// there, which is the part omitempty used to break.
func TestPrinterStatusAlwaysSerializesHMSFields(t *testing.T) {
	t.Run("empty slices serialize as empty arrays", func(t *testing.T) {
		data, err := json.Marshal(PrinterStatus{
			ID:               "h2s-1",
			HMSErrors:        []HMSEntry{},
			HMSWarnings:      []HMSEntry{},
			HMSExplicitClear: true,
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		body := string(data)
		for _, want := range []string{`"hms_errors":[]`, `"hms_warnings":[]`} {
			if !strings.Contains(body, want) {
				t.Errorf("marshaled status missing %s; got %s", want, body)
			}
		}
	})

	t.Run("nil slices still emit both keys", func(t *testing.T) {
		data, err := json.Marshal(PrinterStatus{ID: "h2s-1"})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		for _, key := range []string{"hms_errors", "hms_warnings"} {
			if _, ok := fields[key]; !ok {
				t.Errorf("%s absent from %s; both keys must always be present so the "+
					"browser merge overwrites the cached array", key, data)
			}
		}
	})

	t.Run("populated entries survive a round trip", func(t *testing.T) {
		data, err := json.Marshal(PrinterStatus{
			ID: "h2s-1",
			HMSWarnings: []HMSEntry{
				{Code: "HMS_0300-2E00-0003-0001", Module: "mc", Severity: "common"},
			},
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var back PrinterStatus
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(back.HMSWarnings) != 1 || back.HMSWarnings[0].Code != "HMS_0300-2E00-0003-0001" {
			t.Errorf("HMSWarnings = %+v; want the motor-noise entry back", back.HMSWarnings)
		}
		if len(back.HMSErrors) != 0 {
			t.Errorf("HMSErrors = %+v; want empty", back.HMSErrors)
		}
	})
}

// TestPrinterStatusHMSExplicitClearNotSerialized proves the driver's per-report
// clear signal stays off the wire. It describes which MQTT report produced the
// status — a fact about the dashboard's transport, not about the printer — and
// the browser has no use for it.
func TestPrinterStatusHMSExplicitClearNotSerialized(t *testing.T) {
	data, err := json.Marshal(PrinterStatus{ID: "h2s-1", HMSExplicitClear: true})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(data), "HMSExplicitClear") ||
		strings.Contains(string(data), "explicit") {
		t.Errorf("HMSExplicitClear leaked into JSON: %s", data)
	}
}

// TestPrinterStatusAlwaysSerializesToolheadFields locks in the same contract for
// the U1's per-toolhead filament panel.
//
// The panel is cleared, not appended to: when a spool is unloaded the driver
// re-sends an empty list, and mergeWithCache() only lets a field that is present
// and non-null override the cached copy. `omitempty` on either key would make
// "nothing loaded any more" invisible on the wire and leave the last spools
// painted on the card — the HMS resurrection bug (see the test above) with
// filament instead of faults.
func TestPrinterStatusAlwaysSerializesToolheadFields(t *testing.T) {
	data, err := json.Marshal(PrinterStatus{ID: "u1-1"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"toolheads", "active_toolhead"} {
		if _, ok := fields[key]; !ok {
			t.Errorf("%s absent from %s; both keys must always be present so the browser "+
				"merge can clear a panel the printer has emptied", key, data)
		}
	}

	data, err = json.Marshal(PrinterStatus{
		ID:             "u1-1",
		Toolheads:      []ToolheadFilament{{Index: 0, Material: "PLA", Color: "E72F1DFF", Loaded: true}},
		ActiveToolhead: 0,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back PrinterStatus
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(back.Toolheads) != 1 || back.Toolheads[0].Color != "E72F1DFF" || !back.Toolheads[0].Loaded {
		t.Errorf("Toolheads = %+v; want the loaded PLA slot back", back.Toolheads)
	}
	if back.ActiveToolhead != 0 {
		t.Errorf("ActiveToolhead = %d; want 0", back.ActiveToolhead)
	}
}
