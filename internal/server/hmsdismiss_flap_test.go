package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/chrisjohnson/printer-dashboard/internal/printers"
)

// hmsMotorNoiseCode is the real H2S code from the field report: "The motor
// noise cancellation feature needs to be updated; please recalibrate." It is a
// *warning*-severity HMS entry the printer re-asserts on every full status push
// until the calibration is actually run, which makes it the ideal fixture for
// "did my dismissal stick".
const hmsMotorNoiseCode = "HMS_0300-2E00-0003-0001"

// readForwardedPrinter reads one WS broadcast off the socket and returns the
// serialized printer object inside it. Fails the test on anything else, so a
// missing hms key is a test failure rather than a silent nil map read.
func readForwardedPrinter(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	_, msgBytes, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read ws message: %v", err)
	}
	var msg map[string]any
	if err := json.Unmarshal(msgBytes, &msg); err != nil {
		t.Fatalf("unmarshal broadcast: %v", err)
	}
	if msg["type"] != "printer_update" {
		t.Fatalf("type = %v; want printer_update", msg["type"])
	}
	p, ok := msg["printer"].(map[string]any)
	if !ok {
		t.Fatalf("printer field is %T; want object", msg["printer"])
	}
	return p
}

// forwardedHMSCodes pulls one hms_* array out of a serialized status and
// returns its codes. It asserts the key is present and is an array — the
// always-serialized contract that keeps the browser's mergeWithCache() from
// resurrecting rows the server already removed.
func forwardedHMSCodes(t *testing.T, status map[string]any, key string) []string {
	t.Helper()
	raw, ok := status[key]
	if !ok {
		t.Fatalf("%s absent from serialized status; both hms keys must always be present", key)
	}
	if raw == nil {
		t.Fatalf("%s is null; must serialize as [] so the browser merge overwrites the cache", key)
	}
	arr, ok := raw.([]any)
	if !ok {
		t.Fatalf("%s is %T; want array", key, raw)
	}
	codes := make([]string, 0, len(arr))
	for _, e := range arr {
		m, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("%s entry is %T; want object", key, e)
		}
		code, _ := m["code"].(string)
		codes = append(codes, code)
	}
	return codes
}

// TestHMSDismissSticksAcrossFlappingReports is the regression test for the
// reported bug: dismissing the H2S motor-noise notice made it come straight
// back. It drives the real startStatusForwarder path — the one that decides
// what a browser is told — rather than calling the tracker directly.
//
// The sequence reproduces what a live printer actually does. Bambu sends
// pushall reports carrying the full `hms` array, then delta/heartbeat reports
// that omit it; the driver's staleness decay empties the HMS slices after two
// such reports without the printer ever saying it cleared anything. Under the
// old reconcile-on-every-status rule that inferred clear wiped the dismissal,
// and the next pushall re-asserted the code the user had just dismissed.
func TestHMSDismissSticksAcrossFlappingReports(t *testing.T) {
	// The printer has to be registered for the dismiss route to accept it (it
	// 404s an unknown id, same as every other per-printer command). Its cached
	// status is irrelevant here: the forwarder is driven directly below, which
	// is what the browser actually sees.
	s := newTestServer(map[string]printers.Printer{
		"h2s-1": &MockPrinter{id: "h2s-1", name: "H2S-001"},
	})
	t.Cleanup(func() { s.wsHub.Stop() })

	ts := httptest.NewServer(s.mux)
	t.Cleanup(ts.Close)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.Close()
	waitForHubLen(t, s.wsHub, 1)

	statusCh := make(chan printers.PrinterStatus, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.startStatusForwarder(ctx, "h2s-1", statusCh)

	// Dismiss through the real endpoint, so the test also proves the route
	// feeds the same tracker the forwarder consults.
	resp, err := http.Post(ts.URL+"/api/printers/h2s-1/hms/dismiss", "application/json",
		strings.NewReader(`{"code":"`+hmsMotorNoiseCode+`"}`))
	if err != nil {
		t.Fatalf("dismiss: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dismiss status = %d; want 200", resp.StatusCode)
	}

	// A status carrying the still-active code, as a pushall report produces.
	carrying := printers.PrinterStatus{
		ID:   "h2s-1",
		Name: "H2S-001",
		HMSWarnings: []printers.HMSEntry{
			{Code: hmsMotorNoiseCode, Module: "mc", Severity: "common"},
		},
	}

	// 1. The dismissed code must be filtered out of the first push...
	statusCh <- carrying
	got := readForwardedPrinter(t, conn)
	if codes := forwardedHMSCodes(t, got, "hms_warnings"); len(codes) != 0 {
		t.Fatalf("hms_warnings = %v; want empty (code was dismissed)", codes)
	}

	// 2. ...and stay filtered across two consecutive reports that carry no hms
	// entries and no explicit-clear signal — the decay / delta-omission pattern
	// a real printer produces constantly. This is the actual bug: the old code
	// reconciled here and released the dismissal.
	quiet := printers.PrinterStatus{ID: "h2s-1", Name: "H2S-001", State: "printing"}
	for i := 1; i <= 2; i++ {
		statusCh <- quiet
		got := readForwardedPrinter(t, conn)
		if codes := forwardedHMSCodes(t, got, "hms_warnings"); len(codes) != 0 {
			t.Fatalf("after %d no-hms report(s): hms_warnings = %v; want still empty "+
				"(a dismissal must stick while the printer has not asserted a clear)", i, codes)
		}
	}

	// 3. The printer re-asserting the code after the gap must also stay hidden —
	// same occurrence, still dismissed.
	statusCh <- carrying
	got = readForwardedPrinter(t, conn)
	if codes := forwardedHMSCodes(t, got, "hms_warnings"); len(codes) != 0 {
		t.Fatalf("after re-assertion: hms_warnings = %v; want still empty", codes)
	}

	// 4. Now the printer itself says it has nothing to report: `"hms": []`.
	// This is the one event that releases the dismissal, so a *later*
	// occurrence of the same code can notify again.
	cleared := printers.PrinterStatus{ID: "h2s-1", Name: "H2S-001", HMSExplicitClear: true}
	statusCh <- cleared
	got = readForwardedPrinter(t, conn)
	if codes := forwardedHMSCodes(t, got, "hms_warnings"); len(codes) != 0 {
		t.Fatalf("on explicit clear: hms_warnings = %v; want empty", codes)
	}

	// 5. The code fires again after that clear — it must be visible now, or a
	// dismissal would suppress the condition forever.
	statusCh <- carrying
	got = readForwardedPrinter(t, conn)
	codes := forwardedHMSCodes(t, got, "hms_warnings")
	if len(codes) != 1 || codes[0] != hmsMotorNoiseCode {
		t.Fatalf("after printer-asserted clear and re-fire: hms_warnings = %v; want [%s]",
			codes, hmsMotorNoiseCode)
	}
}
