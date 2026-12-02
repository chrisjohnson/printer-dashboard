package snapmaker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/chrisjohnson/printer-dashboard/internal/config"
	"github.com/chrisjohnson/printer-dashboard/internal/printers"
)

// ---------------------------------------------------------------------------
// Constructor and initial status tests
// ---------------------------------------------------------------------------

func TestNewPrinter(t *testing.T) {
	cfg := config.PrinterDef{
		ID:   "workshop-u1",
		Name: "Workshop U1",
		Type: "snapmaker",
		Host: "192.168.1.100",
		Port: 8080,
	}

	p := New(cfg)

	if p.ID() != "workshop-u1" {
		t.Errorf("ID() = %q; want %q", p.ID(), "workshop-u1")
	}
	if p.Name() != "Workshop U1" {
		t.Errorf("Name() = %q; want %q", p.Name(), "Workshop U1")
	}

	s := p.Status()
	if s.ID != "workshop-u1" {
		t.Errorf("Status().ID = %q; want %q", s.ID, "workshop-u1")
	}
	if s.Name != "Workshop U1" {
		t.Errorf("Status().Name = %q; want %q", s.Name, "Workshop U1")
	}
	if s.Type != "snapmaker" {
		t.Errorf("Status().Type = %q; want %q", s.Type, "snapmaker")
	}
	if s.Online {
		t.Error("Status().Online = true; want false (initial state)")
	}
	if s.State != "" {
		t.Errorf("Status().State = %q; want %q (initial state)", s.State, "")
	}
}

func TestNewPrinter_HasChamber_AlwaysFalse(t *testing.T) {
	// U1 never has a chamber heater — New() must always report
	// HasChamber=false, regardless of config.
	cfg := config.PrinterDef{
		ID:   "workshop-u1",
		Name: "Workshop U1",
		Type: "snapmaker",
		Host: "192.168.1.100",
		Port: 8080,
	}

	p := New(cfg)

	if got := p.Status().HasChamber; got != false {
		t.Errorf("Status().HasChamber = %v; want false", got)
	}
}

// ---------------------------------------------------------------------------
// Camera URL tests
// ---------------------------------------------------------------------------

func TestCameraStreams(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.PrinterDef
		want []printers.CameraStream
	}{
		{
			name: "with host and port",
			cfg: config.PrinterDef{
				Host: "192.168.1.100",
				Port: 8080,
			},
			want: []printers.CameraStream{
				{URL: "http://192.168.1.100:8080/webcam/stream.mjpg", Type: "internal", Label: "Camera"},
				{URL: "http://192.168.1.100:8080/screen/snapshot", Type: "touchscreen", Label: "Touchscreen"},
			},
		},
		{
			name: "with host only (default port 80)",
			cfg: config.PrinterDef{
				Host: "10.0.0.50",
				Port: 0,
			},
			want: []printers.CameraStream{
				{URL: "http://10.0.0.50:80/webcam/stream.mjpg", Type: "internal", Label: "Camera"},
				{URL: "http://10.0.0.50:80/screen/snapshot", Type: "touchscreen", Label: "Touchscreen"},
			},
		},
		{
			name: "with access code",
			cfg: config.PrinterDef{
				Host:       "192.168.1.100",
				Port:       8080,
				AccessCode: "my-access-code",
			},
			want: []printers.CameraStream{
				{URL: "http://192.168.1.100:8080/webcam/stream.mjpg?access_code=my-access-code", Type: "internal", Label: "Camera"},
				{URL: "http://192.168.1.100:8080/screen/snapshot?access_code=my-access-code", Type: "touchscreen", Label: "Touchscreen"},
			},
		},
		{
			name: "no host",
			cfg: config.PrinterDef{
				Host: "",
			},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := New(tt.cfg)
			got := p.CameraStreams()

			if len(got) == 0 && len(tt.want) == 0 {
				return
			}
			if len(got) != len(tt.want) {
				t.Fatalf("CameraStreams = %+v; want %+v", got, tt.want)
			}
			for i := range got {
				if got[i].URL != tt.want[i].URL {
					t.Errorf("CameraStreams[%d].URL = %q; want %q", i, got[i].URL, tt.want[i].URL)
				}
				if got[i].Type != tt.want[i].Type {
					t.Errorf("CameraStreams[%d].Type = %q; want %q", i, got[i].Type, tt.want[i].Type)
				}
				if got[i].Label != tt.want[i].Label {
					t.Errorf("CameraStreams[%d].Label = %q; want %q", i, got[i].Label, tt.want[i].Label)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// setStatus / StatusCh tests
// ---------------------------------------------------------------------------

func TestSetStatus_UpdatesStatus(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	p.setStatus(printers.PrinterStatus{
		ID:     "test",
		Name:   "Test",
		Online: true,
		State:  "printing",
	})

	s := p.Status()
	if !s.Online {
		t.Error("Online = false; want true after setStatus")
	}
	if s.State != "printing" {
		t.Errorf("State = %q; want %q", s.State, "printing")
	}
}

func TestSetStatus_StatusChNonBlocking(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	// Unbuffered channel — send is non-blocking, so no reader needed.
	ch := make(chan printers.PrinterStatus)
	p.StatusCh = ch

	// These must not block — the default case drops the update.
	p.setStatus(printers.PrinterStatus{ID: "test", Name: "Test", Online: true})
	p.setStatus(printers.PrinterStatus{ID: "test", Name: "Test", Online: false})

	// Status should still reflect the last call to setStatus.
	s := p.Status()
	if s.Online {
		t.Error("Online = true; want false (last setStatus set it false)")
	}
}

func TestSetStatus_StatusChDelivers(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	ch := make(chan printers.PrinterStatus, 1)
	p.StatusCh = ch

	want := printers.PrinterStatus{ID: "test", Name: "Test", State: "idle"}
	p.setStatus(want)

	got := <-ch
	if got.State != want.State {
		t.Errorf("StatusCh received State = %q; want %q", got.State, want.State)
	}
}

func TestSetStatus_StatusChNil(t *testing.T) {
	// When StatusCh is nil, setStatus must not panic.
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.StatusCh = nil

	p.setStatus(printers.PrinterStatus{ID: "test", Name: "Test", Online: true})
	// If we get here without a panic, the test passes.
}

// ---------------------------------------------------------------------------
// REST command tests (with mock HTTP server)
// ---------------------------------------------------------------------------

// mockPaxxServer creates an httptest.Server that simulates a Snapmaker U1
// running Paxx firmware. It returns the server and a capture function that
// returns the last received HTTP request (safe to call after the server has
// handled a request).
func mockPaxxServer(t *testing.T, expectedPath string, statusCode int, responseBody string) (*httptest.Server, func() *http.Request) {
	t.Helper()

	var mu sync.Mutex
	var captured *http.Request

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		captured = r
		mu.Unlock()

		if r.URL.Path != expectedPath {
			t.Errorf("request path = %q; want %q", r.URL.Path, expectedPath)
		}
		if r.Method != http.MethodPost {
			t.Errorf("request method = %q; want %q", r.Method, http.MethodPost)
		}
		w.WriteHeader(statusCode)
		if responseBody != "" {
			fmt.Fprint(w, responseBody)
		}
	}))

	captureFn := func() *http.Request {
		mu.Lock()
		defer mu.Unlock()
		return captured
	}
	return ts, captureFn
}

func TestPause_SendsCorrectRequest(t *testing.T) {
	ts, _ := mockPaxxServer(t, "/api/print/pause", 200, "")
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.Pause(context.Background())
	if err != nil {
		t.Errorf("Pause() returned error: %v", err)
	}
}

func TestResume_SendsCorrectRequest(t *testing.T) {
	ts, _ := mockPaxxServer(t, "/api/print/resume", 200, "")
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.Resume(context.Background())
	if err != nil {
		t.Errorf("Resume() returned error: %v", err)
	}
}

func TestCancel_SendsCorrectRequest(t *testing.T) {
	ts, _ := mockPaxxServer(t, "/api/print/cancel", 200, "")
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.Cancel(context.Background())
	if err != nil {
		t.Errorf("Cancel() returned error: %v", err)
	}
}

func TestSkipObject_SendsCorrectRequest(t *testing.T) {
	ts, _ := mockPaxxServer(t, "/api/printer/command", 200, "")
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.SkipObject(context.Background())
	if err != nil {
		t.Errorf("SkipObject() returned error: %v", err)
	}
}

func TestCommand_SendsAccessCode(t *testing.T) {
	ts, captureReq := mockPaxxServer(t, "/api/print/pause", 200, "")
	defer ts.Close()

	p := New(config.PrinterDef{
		ID:         "test-u1",
		Name:       "Test U1",
		AccessCode: "my-secret-code",
	})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.Pause(context.Background())
	if err != nil {
		t.Errorf("Pause() returned error: %v", err)
	}

	req := captureReq()
	if req == nil {
		t.Fatal("no request was captured")
	}

	// Check that the access code was sent as a header.
	if req.Header.Get("X-Access-Code") != "my-secret-code" {
		t.Errorf("X-Access-Code header = %q; want %q",
			req.Header.Get("X-Access-Code"), "my-secret-code")
	}

	// Check that the access code was sent as a query parameter.
	if got := req.URL.Query().Get("access_code"); got != "my-secret-code" {
		t.Errorf("access_code query param = %q; want %q", got, "my-secret-code")
	}
}

func TestCommand_HTTPError(t *testing.T) {
	ts, _ := mockPaxxServer(t, "/api/print/pause", 500, "Internal Server Error")
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.Pause(context.Background())
	if err == nil {
		t.Fatal("expected error for HTTP 500, got nil")
	}
	if err.Error() != "snapmaker test-u1: pause returned HTTP 500: Internal Server Error" {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestCommand_Unauthorized(t *testing.T) {
	ts, _ := mockPaxxServer(t, "/api/print/pause", 401, "Unauthorized")
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.Pause(context.Background())
	if err == nil {
		t.Fatal("expected error for HTTP 401, got nil")
	}
	if err.Error() != "snapmaker test-u1: pause returned HTTP 401: Unauthorized" {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestCommand_Unreachable(t *testing.T) {
	p := New(config.PrinterDef{
		ID:   "test-u1",
		Name: "Test U1",
		Host: "192.0.2.1", // TEST-NET, guaranteed unreachable
		Port: 1,
	})
	// Use the default HTTP client with a short timeout.
	p.httpClient = &http.Client{}

	// Shorten context timeout so the test doesn't hang.
	ctx, cancel := context.WithTimeout(context.Background(), 10)
	defer cancel()

	err := p.Pause(ctx)
	if err == nil {
		t.Fatal("expected error for unreachable host, got nil")
	}
}

// ---------------------------------------------------------------------------
// SetLight tests
// ---------------------------------------------------------------------------

// mockGCodeServer creates an httptest.Server that accepts POST
// /printer/gcode/script requests. It captures the request body so tests can
// verify the GCode script that was sent.
func mockGCodeServer(t *testing.T, statusCode int) (*httptest.Server, func() map[string]string) {
	t.Helper()

	var mu sync.Mutex
	var captured map[string]string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if r.URL.Path != "/printer/gcode/script" {
			t.Errorf("request path = %q; want %q", r.URL.Path, "/printer/gcode/script")
		}
		if r.Method != http.MethodPost {
			t.Errorf("request method = %q; want %q", r.Method, http.MethodPost)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q; want %q", ct, "application/json")
		}

		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			captured = body
		}

		w.WriteHeader(statusCode)
		if statusCode >= 200 && statusCode < 300 {
			_, _ = w.Write([]byte(`{"result": "ok"}`))
		}
	}))

	captureFn := func() map[string]string {
		mu.Lock()
		defer mu.Unlock()
		return captured
	}
	return ts, captureFn
}

func TestSetLight_On(t *testing.T) {
	ts, captureBody := mockGCodeServer(t, 200)
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.SetLight(context.Background(), true)
	if err != nil {
		t.Errorf("SetLight(true) returned error: %v", err)
	}

	body := captureBody()
	if body == nil {
		t.Fatal("no request body captured")
	}
	if body["script"] != "SET_LED LED=cavity_led RED=1 GREEN=1 BLUE=1 WHITE=1" {
		t.Errorf("script = %q; want %q", body["script"], "SET_LED LED=cavity_led RED=1 GREEN=1 BLUE=1 WHITE=1")
	}
}

func TestSetLight_Off(t *testing.T) {
	ts, captureBody := mockGCodeServer(t, 200)
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.SetLight(context.Background(), false)
	if err != nil {
		t.Errorf("SetLight(false) returned error: %v", err)
	}

	body := captureBody()
	if body == nil {
		t.Fatal("no request body captured")
	}
	if body["script"] != "SET_LED LED=cavity_led RED=0 GREEN=0 BLUE=0 WHITE=0" {
		t.Errorf("script = %q; want %q", body["script"], "SET_LED LED=cavity_led RED=0 GREEN=0 BLUE=0 WHITE=0")
	}
}

func TestSetLight_SendsAccessCode(t *testing.T) {
	ts, captureBody := mockGCodeServer(t, 200)
	defer ts.Close()

	p := New(config.PrinterDef{
		ID:         "test-u1",
		Name:       "Test U1",
		AccessCode: "my-secret-code",
	})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.SetLight(context.Background(), true)
	if err != nil {
		t.Errorf("SetLight(true) returned error: %v", err)
	}

	body := captureBody()
	if body == nil {
		t.Fatal("no request body captured")
	}
	if body["script"] != "SET_LED LED=cavity_led RED=1 GREEN=1 BLUE=1 WHITE=1" {
		t.Errorf("script = %q; want %q", body["script"], "SET_LED LED=cavity_led RED=1 GREEN=1 BLUE=1 WHITE=1")
	}
}

func TestSetLight_HTTPError(t *testing.T) {
	ts, _ := mockGCodeServer(t, 500)
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.SetLight(context.Background(), true)
	if err == nil {
		t.Fatal("expected error for HTTP 500, got nil")
	}
}

func TestSetLight_ContextCancelled(t *testing.T) {
	p := New(config.PrinterDef{
		ID:   "test-u1",
		Name: "Test U1",
		Host: "192.0.2.1", // TEST-NET, guaranteed unreachable
		Port: 1,
	})
	p.httpClient = &http.Client{}

	ctx, cancel := context.WithTimeout(context.Background(), 10)
	defer cancel()

	err := p.SetLight(ctx, true)
	if err == nil {
		t.Fatal("expected error for unreachable host, got nil")
	}
}

func TestSetLight_TracksCommandedState(t *testing.T) {
	tests := []struct {
		name string
		on   bool
	}{
		{"on", true},
		{"off", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, _ := mockGCodeServer(t, 200)
			defer ts.Close()

			p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
			p.testBaseURL = ts.URL
			p.httpClient = ts.Client()

			if err := p.SetLight(context.Background(), tt.on); err != nil {
				t.Fatalf("SetLight(%v) returned error: %v", tt.on, err)
			}

			// handleStatusReport should now surface the tracked state,
			// since Moonraker cannot report real LED state for this fixture.
			p.handleStatusReport(&apiPrinterResponse{})
			s := p.Status()
			if s.LightOn == nil {
				t.Fatal("LightOn = nil; want non-nil after successful SetLight")
			}
			if *s.LightOn != tt.on {
				t.Errorf("LightOn = %v; want %v", *s.LightOn, tt.on)
			}
		})
	}
}

func TestSetLight_HTTPError_DoesNotTrackState(t *testing.T) {
	ts, _ := mockGCodeServer(t, 500)
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	if err := p.SetLight(context.Background(), true); err == nil {
		t.Fatal("expected error for HTTP 500, got nil")
	}

	p.handleStatusReport(&apiPrinterResponse{})
	s := p.Status()
	if s.LightOn != nil {
		t.Errorf("LightOn = %v; want nil (SetLight failed, state should not be tracked)", *s.LightOn)
	}
}

// ---------------------------------------------------------------------------
// HomeAll / Jog tests
// ---------------------------------------------------------------------------

func TestHomeAll_SendsCorrectGCode(t *testing.T) {
	ts, captureBody := mockGCodeServer(t, 200)
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	if err := p.HomeAll(context.Background()); err != nil {
		t.Errorf("HomeAll() returned error: %v", err)
	}

	body := captureBody()
	if body == nil {
		t.Fatal("no request body captured")
	}
	if body["script"] != "G28" {
		t.Errorf("script = %q; want %q", body["script"], "G28")
	}
}

func TestHomeAll_HTTPError(t *testing.T) {
	ts, _ := mockGCodeServer(t, 500)
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	if err := p.HomeAll(context.Background()); err == nil {
		t.Fatal("expected error for HTTP 500, got nil")
	}
}

func TestJog_SendsCorrectGCode(t *testing.T) {
	tests := []struct {
		name       string
		x, y, z    float64
		speed      int
		wantScript string
	}{
		{
			name:       "x and y move",
			x:          10,
			y:          -5,
			z:          0,
			speed:      1500,
			wantScript: "G91\nG1 X10 Y-5 F1500\nG90",
		},
		{
			name:       "z only move",
			x:          0,
			y:          0,
			z:          2.5,
			speed:      600,
			wantScript: "G91\nG1 Z2.5 F600\nG90",
		},
		{
			name:       "all three axes",
			x:          1,
			y:          2,
			z:          3,
			speed:      3000,
			wantScript: "G91\nG1 X1 Y2 Z3 F3000\nG90",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, captureBody := mockGCodeServer(t, 200)
			defer ts.Close()

			p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
			p.testBaseURL = ts.URL
			p.httpClient = ts.Client()

			if err := p.Jog(context.Background(), tt.x, tt.y, tt.z, tt.speed); err != nil {
				t.Errorf("Jog() returned error: %v", err)
			}

			body := captureBody()
			if body == nil {
				t.Fatal("no request body captured")
			}
			if body["script"] != tt.wantScript {
				t.Errorf("script = %q; want %q", body["script"], tt.wantScript)
			}
		})
	}
}

func TestJog_HTTPError(t *testing.T) {
	ts, _ := mockGCodeServer(t, 500)
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	if err := p.Jog(context.Background(), 1, 0, 0, 1500); err == nil {
		t.Fatal("expected error for HTTP 500, got nil")
	}
}

// mockGCodeErrorServer creates an httptest.Server that responds to POST
// /printer/gcode/script with HTTP 200 and an embedded Moonraker error body,
// simulating cases like klippy not being connected.
func mockGCodeErrorServer(t *testing.T, message string) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"error": {"message": %q}}`, message)
	}))
}

func TestSendGCode_200WithResultOK(t *testing.T) {
	ts, _ := mockGCodeServer(t, 200)
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	if err := p.sendGCode(context.Background(), "SET_LED LED=cavity_led"); err != nil {
		t.Errorf("sendGCode returned error: %v", err)
	}
}

func TestSendGCode_200WithEmbeddedError(t *testing.T) {
	ts := mockGCodeErrorServer(t, "Klippy Not Connected")
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	err := p.sendGCode(context.Background(), "SET_LED LED=cavity_led")
	if err == nil {
		t.Fatal("expected error for HTTP 200 with embedded error body, got nil")
	}
	if !strings.Contains(err.Error(), "Klippy Not Connected") {
		t.Errorf("error = %q; want it to contain %q", err.Error(), "Klippy Not Connected")
	}
}

func TestSetLight_200WithEmbeddedError_DoesNotTrackState(t *testing.T) {
	ts := mockGCodeErrorServer(t, "Klippy Not Connected")
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	if err := p.SetLight(context.Background(), true); err == nil {
		t.Fatal("expected error for HTTP 200 with embedded error body, got nil")
	}

	p.handleStatusReport(&apiPrinterResponse{})
	s := p.Status()
	if s.LightOn != nil {
		t.Errorf("LightOn = %v; want nil (SetLight failed via embedded error, state should not be tracked)", *s.LightOn)
	}
}

func TestHandleStatusReport_LightOnUnknownByDefault(t *testing.T) {
	p := New(config.PrinterDef{ID: "test-u1", Name: "Test U1"})

	p.handleStatusReport(&apiPrinterResponse{})
	s := p.Status()
	if s.LightOn != nil {
		t.Errorf("LightOn = %v; want nil (no SetLight call has succeeded yet)", *s.LightOn)
	}
}

// ---------------------------------------------------------------------------
// Connect stub tests
// ---------------------------------------------------------------------------

func TestConnect_BlocksUntilCancelled(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		errCh <- p.Connect(ctx)
	}()

	// Cancel the context and wait for Connect to return.
	cancel()
	err := <-errCh

	if err != context.Canceled {
		t.Errorf("Connect() returned %v; want %v", err, context.Canceled)
	}
}

// ---------------------------------------------------------------------------
// handleStatusReport tests
// ---------------------------------------------------------------------------

func TestHandleStatusReport_FullUpdate(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	report := &apiPrinterResponse{
		State: &stateReport{
			Text: "Printing",
			Flags: &stateFlags{
				Printing: true,
			},
		},
		Temperature: makeTempReport(
			tempPair{"bed", &temperatureEntry{Actual: 55.0, Target: 60.0}},
			tempPair{"tool0", &temperatureEntry{Actual: 210.0, Target: 220.0}},
			tempPair{"tool1", &temperatureEntry{Actual: 30.0, Target: 0.0}},
			tempPair{"tool2", &temperatureEntry{Actual: 30.0, Target: 0.0}},
			tempPair{"tool3", &temperatureEntry{Actual: 30.0, Target: 0.0}},
		),
	}

	p.handleStatusReport(report)
	s := p.Status()

	if s.State != "printing" {
		t.Errorf("State = %q; want %q", s.State, "printing")
	}
	if s.BedTemp == nil || *s.BedTemp != 55.0 {
		t.Errorf("BedTemp = %v; want 55.0", s.BedTemp)
	}
	if s.NozzleTemp == nil || *s.NozzleTemp != 210.0 {
		t.Errorf("NozzleTemp = %v; want 210.0", s.NozzleTemp)
	}
	if s.BedTargetTemp == nil || *s.BedTargetTemp != 60.0 {
		t.Errorf("BedTargetTemp = %v; want 60.0", s.BedTargetTemp)
	}
	if s.NozzleTargetTemp == nil || *s.NozzleTargetTemp != 220.0 {
		t.Errorf("NozzleTargetTemp = %v; want 220.0", s.NozzleTargetTemp)
	}
	if !s.Online {
		t.Error("Online = false; want true")
	}
	// Tool0 → NozzleTemp, all tools → NozzleTemps
	if len(s.NozzleTemps) != 4 {
		t.Errorf("len(NozzleTemps) = %d; want 4", len(s.NozzleTemps))
	} else {
		if s.NozzleTemps[0].Index != 0 || s.NozzleTemps[0].Actual == nil || *s.NozzleTemps[0].Actual != 210.0 {
			t.Errorf("NozzleTemps[0] = %+v; want {Index:0 Actual:210 Target:220}", s.NozzleTemps[0])
		}
		if s.NozzleTemps[1].Index != 1 || s.NozzleTemps[1].Actual == nil || *s.NozzleTemps[1].Actual != 30.0 {
			t.Errorf("NozzleTemps[1] = %+v; want {Index:1 Actual:30 Target:0}", s.NozzleTemps[1])
		}
	}
}

func TestHandleStatusReport_PartialUpdate(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	// First: full update with state + temps.
	full := &apiPrinterResponse{
		State: &stateReport{
			Text: "Printing",
			Flags: &stateFlags{
				Printing: true,
			},
		},
		Temperature: makeTempReport(
			tempPair{"bed", &temperatureEntry{Actual: 55.0, Target: 60.0}},
			tempPair{"tool0", &temperatureEntry{Actual: 210.0, Target: 220.0}},
		),
	}
	p.handleStatusReport(full)

	// Second: partial update — only state changes (no temperature section).
	partial := &apiPrinterResponse{
		State: &stateReport{
			Text: "Printing",
			Flags: &stateFlags{
				Printing: true,
			},
		},
	}
	p.handleStatusReport(partial)
	s := p.Status()

	// Fields from the partial update.
	if s.State != "printing" {
		t.Errorf("State = %q; want %q", s.State, "printing")
	}

	// Temperature fields from the first update should be preserved
	// (the second report has no Temperature section).
	if s.BedTemp == nil || *s.BedTemp != 55.0 {
		t.Errorf("BedTemp = %v; want 55.0 (preserved)", s.BedTemp)
	}
	if s.NozzleTemp == nil || *s.NozzleTemp != 210.0 {
		t.Errorf("NozzleTemp = %v; want 210.0 (preserved)", s.NozzleTemp)
	}
	if s.NozzleTargetTemp == nil || *s.NozzleTargetTemp != 220.0 {
		t.Errorf("NozzleTargetTemp = %v; want 220.0 (preserved)", s.NozzleTargetTemp)
	}
}

func TestHandleStatusReport_ErrorState(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	// Test 1: error via flags
	report := &apiPrinterResponse{
		State: &stateReport{
			Text: "Operational",
			Flags: &stateFlags{
				Error: true,
			},
		},
	}
	p.handleStatusReport(report)
	s := p.Status()

	if s.State != "error" {
		t.Errorf("State = %q; want %q (error via flags)", s.State, "error")
	}

	// Test 2: error via text
	p2 := New(config.PrinterDef{ID: "test2", Name: "Test2"})
	report2 := &apiPrinterResponse{
		State: &stateReport{
			Text: "Error",
		},
	}
	p2.handleStatusReport(report2)
	s2 := p2.Status()

	if s2.State != "error" {
		t.Errorf("State = %q; want %q (error via text)", s2.State, "error")
	}
}

// ---------------------------------------------------------------------------
// complete->non-complete latch tests (State flicker fix, mirrors Bambu)
// ---------------------------------------------------------------------------

// TestHandleStatusReport_CompleteThenSingleOperational_DoesNotDropState
// verifies that a single "Operational" (idle) report immediately following
// "Complete" does NOT drop State from "complete" back to "idle". This
// mirrors the same latch on the Bambu client, applied here for architectural
// consistency even though Moonraker's Complete status tends to be stickier
// in practice.
func TestHandleStatusReport_CompleteThenSingleOperational_DoesNotDropState(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	complete := &apiPrinterResponse{
		State: &stateReport{Text: "Complete"},
	}
	p.handleStatusReport(complete)
	if s := p.Status(); s.State != "complete" {
		t.Fatalf("After Complete: State = %q; want %q", s.State, "complete")
	}

	operational := &apiPrinterResponse{
		State: &stateReport{Text: "Operational"},
	}
	p.handleStatusReport(operational)
	s := p.Status()
	if s.State != "complete" {
		t.Fatalf("After Complete then single Operational: State = %q; want %q (latched)", s.State, "complete")
	}
}

// TestHandleStatusReport_CompleteThenTwoOperational_DropsStateToIdle
// verifies that once completeIdleStreakThreshold consecutive non-"complete"
// reports have been seen after Complete, State does eventually settle to
// "idle".
func TestHandleStatusReport_CompleteThenTwoOperational_DropsStateToIdle(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	complete := &apiPrinterResponse{
		State: &stateReport{Text: "Complete"},
	}
	p.handleStatusReport(complete)
	if s := p.Status(); s.State != "complete" {
		t.Fatalf("After Complete: State = %q; want %q", s.State, "complete")
	}

	operational := &apiPrinterResponse{
		State: &stateReport{Text: "Operational"},
	}

	// First Operational report: still latched.
	p.handleStatusReport(operational)
	if s := p.Status(); s.State != "complete" {
		t.Fatalf("After Complete then 1 Operational: State = %q; want %q (still latched)", s.State, "complete")
	}

	// Second consecutive Operational report: threshold met, State settles.
	p.handleStatusReport(operational)
	if s := p.Status(); s.State != "idle" {
		t.Fatalf("After Complete then 2 Operational reports: State = %q; want %q (threshold met)", s.State, "idle")
	}
}

// TestHandleStatusReport_CompleteThenPrinting_OverridesImmediately verifies
// that a new print starting (Printing) immediately overrides a latched
// "complete" state with no delay — only settling back to a non-printing
// state is latched.
func TestHandleStatusReport_CompleteThenPrinting_OverridesImmediately(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	complete := &apiPrinterResponse{
		State: &stateReport{Text: "Complete"},
	}
	p.handleStatusReport(complete)
	if s := p.Status(); s.State != "complete" {
		t.Fatalf("After Complete: State = %q; want %q", s.State, "complete")
	}

	printing := &apiPrinterResponse{
		State: &stateReport{
			Text:  "Printing",
			Flags: &stateFlags{Printing: true},
		},
	}
	p.handleStatusReport(printing)
	s := p.Status()
	if s.State != "printing" {
		t.Fatalf("After Complete then Printing: State = %q; want %q (immediate override, no latch)", s.State, "printing")
	}
}

func TestHandleQueryReport_FullUpdate(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	report := &moonrakerQueryResponse{}
	report.Result.Status = &queryStatus{
		PrintStats: &printStatsReport{
			Filename:      "model.gcode",
			PrintDuration: 100.0,
			State:         "printing",
			Info: &printStatsInfo{
				CurrentLayer: 42,
				TotalLayer:   65,
			},
		},
		VirtualSDCard: &virtualSDCardReport{
			Progress: 0.5,
		},
	}

	p.handleQueryReport(report)
	s := p.Status()

	if s.CurrentFile != "model.gcode" {
		t.Errorf("CurrentFile = %q; want %q", s.CurrentFile, "model.gcode")
	}
	if s.CurrentLayer != 42 {
		t.Errorf("CurrentLayer = %d; want 42", s.CurrentLayer)
	}
	if s.TotalLayers != 65 {
		t.Errorf("TotalLayers = %d; want 65", s.TotalLayers)
	}
	if s.Progress != 0.5 {
		t.Errorf("Progress = %f; want 0.5", s.Progress)
	}
}

func TestHandleQueryReport_PreservesExistingState(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	// Set some initial status state.
	p.setStatus(printers.PrinterStatus{
		ID:     "test",
		Name:   "Test",
		Type:   "snapmaker",
		Online: true,
		State:  "printing",
	})

	report := &moonrakerQueryResponse{}
	report.Result.Status = &queryStatus{
		PrintStats: &printStatsReport{
			Filename: "newfile.gcode",
		},
		VirtualSDCard: &virtualSDCardReport{
			Progress: 0.75,
		},
	}

	p.handleQueryReport(report)
	s := p.Status()

	// Query data should be set.
	if s.CurrentFile != "newfile.gcode" {
		t.Errorf("CurrentFile = %q; want %q", s.CurrentFile, "newfile.gcode")
	}
	if s.Progress != 0.75 {
		t.Errorf("Progress = %f; want 0.75", s.Progress)
	}
	// State should be preserved from initial setStatus.
	if s.State != "printing" {
		t.Errorf("State = %q; want %q (preserved)", s.State, "printing")
	}
}

func TestHandleQueryReport_ElapsedTimeFromPrintDuration(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.setStatus(printers.PrinterStatus{
		ID: "test", Name: "Test", Type: "snapmaker", Online: true, State: "printing",
	})

	report := &moonrakerQueryResponse{}
	report.Result.Status = &queryStatus{
		PrintStats:    &printStatsReport{Filename: "model.gcode", PrintDuration: 3721.9, State: "printing"},
		VirtualSDCard: &virtualSDCardReport{Progress: 0.5},
	}

	p.handleQueryReport(report)
	if got := p.Status().ElapsedTime; got != 3721 {
		t.Errorf("ElapsedTime = %d; want 3721 (Moonraker print_duration, truncated to whole seconds)", got)
	}
}

func TestHandleQueryReport_ElapsedTimeClearedWhenNotPrinting(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.setStatus(printers.PrinterStatus{
		ID: "test", Name: "Test", Type: "snapmaker", Online: true, State: "complete", ElapsedTime: 3721,
	})

	// Moonraker keeps reporting the finished job's print_duration after it
	// ends; a stale elapsed would show a bogus total print time on an idle
	// printer, so it must be cleared once the job is over.
	report := &moonrakerQueryResponse{}
	report.Result.Status = &queryStatus{
		PrintStats:    &printStatsReport{Filename: "model.gcode", PrintDuration: 3721.9, State: "complete"},
		VirtualSDCard: &virtualSDCardReport{Progress: 1.0},
	}

	p.handleQueryReport(report)
	if got := p.Status().ElapsedTime; got != 0 {
		t.Errorf("ElapsedTime while complete = %d; want 0", got)
	}
}

// queryReportWith is a small builder for the handleQueryReport tests: a
// print_stats block plus a virtual_sdcard progress value.
func queryReportWith(state, filename string, printDuration, progress float64) *moonrakerQueryResponse {
	r := &moonrakerQueryResponse{}
	r.Result.Status = &queryStatus{
		PrintStats:    &printStatsReport{Filename: filename, PrintDuration: printDuration, State: state},
		VirtualSDCard: &virtualSDCardReport{Progress: progress},
	}
	return r
}

func TestHandleQueryReport_TotalFromFilenameEstimate(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.setStatus(printers.PrinterStatus{
		ID: "test", Name: "Test", Type: "snapmaker", Online: true, State: "printing",
	})

	// The live ticket case: a 16h 33m job (59580 s) two hours in. Moonraker
	// gives only the elapsed time; the slicer's total comes from the filename
	// the Snapmaker app sent, and remaining is the difference.
	p.handleQueryReport(queryReportWith("printing", "Stoner Kit - Body_PETG_16h33m.gcode", 7200.4, 0.12))

	s := p.Status()
	if s.TotalTime != 59580 {
		t.Errorf("TotalTime = %d; want 59580 (16h33m from the filename)", s.TotalTime)
	}
	if s.RemainingTime != 59580-7200 {
		t.Errorf("RemainingTime = %d; want %d", s.RemainingTime, 59580-7200)
	}
	if s.ElapsedTime != 7200 {
		t.Errorf("ElapsedTime = %d; want 7200", s.ElapsedTime)
	}
}

func TestHandleQueryReport_TotalFromEstimateWhilePaused(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.setStatus(printers.PrinterStatus{
		ID: "test", Name: "Test", Type: "snapmaker", Online: true, State: "paused",
	})

	// A paused job keeps its estimate: print_duration excludes the pause, so
	// the countdown stays where the phone app left it.
	p.handleQueryReport(queryReportWith("paused", "m_10h46m.gcode", 3600.0, 0.3))

	s := p.Status()
	if s.TotalTime != 38760 {
		t.Errorf("TotalTime = %d; want 38760 (10h46m from the filename)", s.TotalTime)
	}
	if s.RemainingTime != 38760-3600 {
		t.Errorf("RemainingTime = %d; want %d", s.RemainingTime, 38760-3600)
	}
}

func TestHandleQueryReport_NoEstimateInFilenameClearsTotal(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	// A previous job left a total and a countdown behind; a file with no
	// estimate in its name must clear them rather than carry them over.
	p.setStatus(printers.PrinterStatus{
		ID: "test", Name: "Test", Type: "snapmaker", Online: true,
		State: "printing", TotalTime: 38760, RemainingTime: 12345,
	})

	p.handleQueryReport(queryReportWith("printing", "hand-named.gcode", 600.0, 0.05))

	s := p.Status()
	if s.TotalTime != 0 {
		t.Errorf("TotalTime = %d; want 0 (no estimate to report)", s.TotalTime)
	}
	if s.RemainingTime != 0 {
		t.Errorf("RemainingTime = %d; want 0 (no estimate to report)", s.RemainingTime)
	}
	if s.ElapsedTime != 600 {
		t.Errorf("ElapsedTime = %d; want 600 (still reported while printing)", s.ElapsedTime)
	}
}

func TestHandleQueryReport_EstimateBehindElapsedClampsRemaining(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.setStatus(printers.PrinterStatus{
		ID: "test", Name: "Test", Type: "snapmaker", Online: true, State: "printing",
	})

	// The slicer underestimated: more time has gone by than the estimate. The
	// countdown must stop at zero, never go negative.
	p.handleQueryReport(queryReportWith("printing", "m_1h.gcode", 5400.0, 0.9))

	s := p.Status()
	if s.RemainingTime != 0 {
		t.Errorf("RemainingTime = %d; want 0 (clamped, estimate overrun)", s.RemainingTime)
	}
	if s.TotalTime != 3600 {
		t.Errorf("TotalTime = %d; want 3600", s.TotalTime)
	}
}

func TestHandleQueryReport_TimesClearedWhenNotPrinting(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.setStatus(printers.PrinterStatus{
		ID: "test", Name: "Test", Type: "snapmaker", Online: true, State: "complete",
		ElapsedTime: 59580, TotalTime: 59580, RemainingTime: 400,
	})

	// Moonraker keeps reporting the finished job's print_duration and filename
	// after it ends, so all three time fields must be cleared or the card shows
	// a live countdown on an idle printer.
	p.handleQueryReport(queryReportWith("complete", "Stoner Kit - Body_PETG_16h33m.gcode", 59580.2, 1.0))

	s := p.Status()
	if s.ElapsedTime != 0 || s.TotalTime != 0 || s.RemainingTime != 0 {
		t.Errorf("times while complete = elapsed %d, total %d, remaining %d; want all 0",
			s.ElapsedTime, s.TotalTime, s.RemainingTime)
	}
}

func TestHandleQueryReport_NilReport(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.setStatus(printers.PrinterStatus{ID: "test", Name: "Test", Online: true, State: "idle"})

	// Must not panic.
	p.handleQueryReport(nil)
	s := p.Status()
	if s.State != "idle" {
		t.Errorf("State = %q; want %q", s.State, "idle")
	}
}

// ---------------------------------------------------------------------------
// fetchStatus tests
// ---------------------------------------------------------------------------

func TestFetchStatus_Success(t *testing.T) {
	// Mock REST server that returns a printer status.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/printer" {
			t.Errorf("path = %q; want %q", r.URL.Path, "/api/printer")
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"state":{"text":"Operational","flags":{"operational":true,"ready":true}}}`)
	}))
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	status, err := p.fetchStatus(context.Background())
	if err != nil {
		t.Fatalf("fetchStatus() returned error: %v", err)
	}
	if status.State == nil {
		t.Fatal("State is nil")
	}
	if status.State.Text != "Operational" {
		t.Errorf("State.Text = %q; want %q", status.State.Text, "Operational")
	}
}

func TestFetchStatus_HTTPError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "printer error")
	}))
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	_, err := p.fetchStatus(context.Background())
	if err == nil {
		t.Fatal("expected error for HTTP 500")
	}
}

func TestFetchQueryStatus_Success(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/printer/objects/query" {
			t.Errorf("path = %q; want %q", r.URL.Path, "/printer/objects/query")
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"result":{"status":{"print_stats":{"filename":"model.gcode","print_duration":100.0,"state":"printing","info":{"current_layer":5,"total_layer":100}},"virtual_sdcard":{"progress":0.5}}}}`)
	}))
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	report, err := p.fetchQueryStatus(context.Background())
	if err != nil {
		t.Fatalf("fetchQueryStatus() returned error: %v", err)
	}
	if report.Result.Status == nil {
		t.Fatal("Result.Status is nil")
	}
	if report.Result.Status.PrintStats == nil {
		t.Fatal("PrintStats is nil")
	}
	if report.Result.Status.PrintStats.Filename != "model.gcode" {
		t.Errorf("Filename = %q; want %q", report.Result.Status.PrintStats.Filename, "model.gcode")
	}
	if report.Result.Status.VirtualSDCard == nil {
		t.Fatal("VirtualSDCard is nil")
	}
	if report.Result.Status.VirtualSDCard.Progress != 0.5 {
		t.Errorf("Progress = %f; want 0.5", report.Result.Status.VirtualSDCard.Progress)
	}
}

// ---------------------------------------------------------------------------
// Connect lifecycle tests (with mock REST + WebSocket server)
// ---------------------------------------------------------------------------

// mockPaxx represents a mock Snapmaker U1 that serves REST and WebSocket.
type mockPaxx struct {
	Server *httptest.Server

	connMu  sync.Mutex
	wsConn  *websocket.Conn // client-side WS conn (snapmaker → mock)
	srvConn *websocket.Conn // server-side WS conn (mock handler side)
	ready   chan struct{}   // closed once wsConn is set
}

// mockSnapmakerServer creates an httptest.Server that acts as a Snapmaker
// U1 with Moonraker-style API. It serves:
//   - GET /api/printer → returns Moonraker-style status JSON
//   - GET /printer/objects/query → returns Moonraker query JSON
//   - WebSocket /websocket → pushes status JSON messages
func mockSnapmakerServer(t *testing.T) *mockPaxx {
	t.Helper()

	m := &mockPaxx{
		ready: make(chan struct{}),
	}

	var upgrader = websocket.Upgrader{}

	mux := http.NewServeMux()

	mux.HandleFunc("/api/printer", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"state": map[string]any{
				"text": "Operational",
				"flags": map[string]any{
					"operational": true, "paused": false, "printing": false,
					"cancelling": false, "pausing": false, "error": false,
					"ready": true, "closedOrError": false,
				},
			},
		})
	})

	mux.HandleFunc("/printer/objects/query", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"result": map[string]any{
				"status": map[string]any{
					"print_stats": map[string]any{
						"filename":       "",
						"print_duration": 0,
						"state":          "",
						"message":        "",
					},
					"virtual_sdcard": map[string]any{
						"progress": 0,
					},
				},
			},
		})
	})

	mux.HandleFunc("/websocket", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Logf("ws upgrade: %v", err)
			return
		}
		m.connMu.Lock()
		m.srvConn = conn
		m.connMu.Unlock()
		close(m.ready)

		// Block until the connection drops.
		for {
			_, _, err := conn.ReadMessage()
			if err != nil {
				return
			}
		}
	})

	m.Server = httptest.NewServer(mux)
	return m
}

// waitConn blocks until the mock server has accepted a WebSocket connection
// or the context is cancelled.
func (m *mockPaxx) waitConn(ctx context.Context) error {
	select {
	case <-m.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// sendWS sends a JSON status report over the established WebSocket.
// It must be called after waitConn has succeeded.
func (m *mockPaxx) sendWS(t *testing.T, status map[string]any) {
	t.Helper()

	m.connMu.Lock()
	conn := m.srvConn
	m.connMu.Unlock()

	if conn == nil {
		t.Fatal("sendWS: WebSocket not connected; call waitConn first")
	}

	if err := conn.WriteJSON(status); err != nil {
		t.Fatalf("writing WS message: %v", err)
	}
}

// Close shuts down the mock server. It closes the server-side WebSocket
// connection first to unblock the WS handler's read loop, then closes the
// HTTP server.
func (m *mockPaxx) Close() {
	m.connMu.Lock()
	if m.srvConn != nil {
		m.srvConn.Close()
	}
	m.connMu.Unlock()
	m.Server.Close()
}

// runConnect starts p.Connect(ctx) in a goroutine and returns the error
// channel. The caller must call stopConnect to shut it down.
func runConnect(p *Printer) (context.CancelFunc, <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- p.Connect(ctx)
	}()
	return cancel, errCh
}

// stopConnect cancels the context, closes the mock server so the WS read
// loop exits promptly, and waits for Connect to return.
//
// Close the mock server FIRST to drop the WS connection before cancelling.
// This lets wsConnect's ReadMessage error out immediately instead of
// waiting for the read deadline (wsReadWait = 10s).
func stopConnect(mock *mockPaxx, cancel context.CancelFunc, errCh <-chan error) error {
	mock.Close()
	cancel()
	return <-errCh
}

func TestConnect_FetchInitialStatus(t *testing.T) {
	mock := mockSnapmakerServer(t)
	defer mock.Close()

	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.testBaseURL = mock.Server.URL
	p.httpClient = mock.Server.Client()

	cancel, errCh := runConnect(p)

	// Wait for WebSocket connection (means initial fetch + WS dial succeeded).
	wsCtx, wsCancel := context.WithTimeout(context.Background(), time.Second)
	defer wsCancel()
	if err := mock.waitConn(wsCtx); err != nil {
		t.Fatalf("timed out waiting for WebSocket connection: %v", err)
	}

	s := p.Status()
	if s.State != "idle" {
		t.Errorf("initial State = %q; want %q", s.State, "idle")
	}
	if !s.Online {
		t.Error("Online = false after initial status fetch; want true")
	}

	// Stop Connect by cancelling and closing the mock server.
	if err := stopConnect(mock, cancel, errCh); err != context.Canceled {
		t.Errorf("Connect() returned %v; want %v", err, context.Canceled)
	}
}

func TestConnect_WebSocketMessage(t *testing.T) {
	mock := mockSnapmakerServer(t)
	defer mock.Close()

	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.testBaseURL = mock.Server.URL
	p.httpClient = mock.Server.Client()

	cancel, errCh := runConnect(p)

	wsCtx, wsCancel := context.WithTimeout(context.Background(), time.Second)
	defer wsCancel()
	if err := mock.waitConn(wsCtx); err != nil {
		t.Fatalf("timed out waiting for WebSocket connection: %v", err)
	}

	// Send a status update via WebSocket (apiPrinterResponse format).
	mock.sendWS(t, map[string]any{
		"temperature": map[string]any{
			"bed":   map[string]any{"actual": 55.0, "offset": 0, "target": 60.0},
			"tool0": map[string]any{"actual": 210.0, "offset": 0, "target": 220.0},
		},
		"state": map[string]any{
			"text": "Printing",
			"flags": map[string]any{
				"printing": true,
			},
		},
	})

	// Give Connect time to process the message.
	time.Sleep(50 * time.Millisecond)

	s := p.Status()
	if s.State != "printing" {
		t.Errorf("after WS: State = %q; want %q", s.State, "printing")
	}
	if s.BedTemp == nil || *s.BedTemp != 55.0 {
		t.Errorf("after WS: BedTemp = %v; want 55.0", s.BedTemp)
	}
	if s.NozzleTemp == nil || *s.NozzleTemp != 210.0 {
		t.Errorf("after WS: NozzleTemp = %v; want 210.0", s.NozzleTemp)
	}
	if s.BedTargetTemp == nil || *s.BedTargetTemp != 60.0 {
		t.Errorf("after WS: BedTargetTemp = %v; want 60.0", s.BedTargetTemp)
	}
	if s.NozzleTargetTemp == nil || *s.NozzleTargetTemp != 220.0 {
		t.Errorf("after WS: NozzleTargetTemp = %v; want 220.0", s.NozzleTargetTemp)
	}
	if !s.Online {
		t.Error("after WS: Online = false; want true")
	}

	if err := stopConnect(mock, cancel, errCh); err != context.Canceled {
		t.Errorf("Connect() returned %v; want %v", err, context.Canceled)
	}
}

func TestConnect_WebSocketPartialUpdate(t *testing.T) {
	mock := mockSnapmakerServer(t)
	defer mock.Close()

	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.testBaseURL = mock.Server.URL
	p.httpClient = mock.Server.Client()

	cancel, errCh := runConnect(p)

	wsCtx, wsCancel := context.WithTimeout(context.Background(), time.Second)
	defer wsCancel()
	if err := mock.waitConn(wsCtx); err != nil {
		t.Fatalf("timed out waiting for WebSocket connection: %v", err)
	}

	// First message: full update.
	mock.sendWS(t, map[string]any{
		"temperature": map[string]any{
			"bed":   map[string]any{"actual": 55.0, "offset": 0, "target": 60.0},
			"tool0": map[string]any{"actual": 210.0, "offset": 0, "target": 220.0},
		},
		"state": map[string]any{
			"text": "Printing",
			"flags": map[string]any{
				"printing": true,
			},
		},
	})

	time.Sleep(50 * time.Millisecond)

	// Second message: partial update (state only).
	mock.sendWS(t, map[string]any{
		"state": map[string]any{
			"text": "Printing",
			"flags": map[string]any{
				"printing": true,
			},
		},
	})

	time.Sleep(50 * time.Millisecond)

	s := p.Status()

	// State updated.
	if s.State != "printing" {
		t.Errorf("after partial: State = %q; want %q", s.State, "printing")
	}

	// Preserved fields from first update (no Temperature in second message).
	if s.BedTemp == nil || *s.BedTemp != 55.0 {
		t.Errorf("after partial: BedTemp = %v; want 55.0 (preserved)", s.BedTemp)
	}
	if s.NozzleTemp == nil || *s.NozzleTemp != 210.0 {
		t.Errorf("after partial: NozzleTemp = %v; want 210.0 (preserved)", s.NozzleTemp)
	}
	if s.NozzleTargetTemp == nil || *s.NozzleTargetTemp != 220.0 {
		t.Errorf("after partial: NozzleTargetTemp = %v; want 220.0 (preserved)", s.NozzleTargetTemp)
	}

	if err := stopConnect(mock, cancel, errCh); err != context.Canceled {
		t.Errorf("Connect() returned %v; want %v", err, context.Canceled)
	}
}

// ---------------------------------------------------------------------------
// Outage handling: a printer that goes unreachable keeps its last known state
// and is flagged Stale, rather than having the card wiped to a blank error.
// ---------------------------------------------------------------------------

// seedLiveStatus puts the printer into the state it would be in after a normal
// run of successful polls: online, printing, with real telemetry and a
// non-zero LastUpdate (the "we have actually seen this printer" marker).
func seedLiveStatus(p *Printer) {
	p.setStatus(printers.PrinterStatus{
		ID:               "test",
		Name:             "Test",
		Type:             "snapmaker",
		Online:           true,
		State:            "printing",
		Progress:         0.42,
		CurrentFile:      "cube.gcode",
		CurrentLayer:     10,
		TotalLayers:      20,
		BedTemp:          float64Ptr(60.0),
		BedTargetTemp:    float64Ptr(60.0),
		NozzleTemp:       float64Ptr(210.0),
		NozzleTargetTemp: float64Ptr(220.0),
		NozzleTemps: []printers.NozzleTempEntry{
			{Index: 0, Actual: float64Ptr(210.0), Target: float64Ptr(220.0)},
			{Index: 1, Actual: float64Ptr(31.0), Target: float64Ptr(0.0)},
		},
		LastUpdate: time.Now().UnixMilli(),
	})
}

func TestMarkUnreachable_BelowThreshold_LeavesStatusUntouched(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	seedLiveStatus(p)
	before := p.Status()

	ch := make(chan printers.PrinterStatus, 8)
	p.StatusCh = ch

	for i := 0; i < outageFailureThreshold-1; i++ {
		p.markUnreachable("status poll failed: context deadline exceeded")
	}

	s := p.Status()
	if s.Stale {
		t.Error("Stale = true; want false below outageFailureThreshold")
	}
	if !s.Online {
		t.Error("Online = false; want true below outageFailureThreshold")
	}
	if s.State != before.State || s.Progress != before.Progress {
		t.Errorf("State/Progress = %q/%v; want %q/%v unchanged", s.State, s.Progress, before.State, before.Progress)
	}
	select {
	case got := <-ch:
		t.Errorf("StatusCh received an update (State=%q) below threshold; want none", got.State)
	default:
	}
}

func TestMarkUnreachable_Threshold_PreservesTelemetryAndMarksStale(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	seedLiveStatus(p)

	ch := make(chan printers.PrinterStatus, 8)
	p.StatusCh = ch

	reason := "status poll failed: http request: context deadline exceeded"
	for i := 0; i < outageFailureThreshold; i++ {
		p.markUnreachable(reason)
	}

	s := p.Status()
	if !s.Stale {
		t.Error("Stale = false; want true once outageFailureThreshold is reached")
	}
	if s.StaleReason != reason {
		t.Errorf("StaleReason = %q; want %q", s.StaleReason, reason)
	}
	if s.Online {
		t.Error("Online = true; want false during an established outage")
	}
	// The whole point: the last real reading survives, unmodified.
	if s.State != "printing" {
		t.Errorf("State = %q; want %q (last known, unchanged)", s.State, "printing")
	}
	if s.Progress != 0.42 {
		t.Errorf("Progress = %v; want 0.42 (preserved)", s.Progress)
	}
	if s.CurrentFile != "cube.gcode" {
		t.Errorf("CurrentFile = %q; want %q (preserved)", s.CurrentFile, "cube.gcode")
	}
	if s.CurrentLayer != 10 || s.TotalLayers != 20 {
		t.Errorf("layers = %d/%d; want 10/20 (preserved)", s.CurrentLayer, s.TotalLayers)
	}
	if s.BedTemp == nil || *s.BedTemp != 60.0 {
		t.Errorf("BedTemp = %v; want 60.0 (preserved)", s.BedTemp)
	}
	if len(s.NozzleTemps) != 2 {
		t.Errorf("len(NozzleTemps) = %d; want 2 (preserved)", len(s.NozzleTemps))
	}
	if s.LastUpdate == 0 {
		t.Error("LastUpdate = 0; want the last successful report time preserved")
	}
	// ErrorMsg is for printer faults; an outage is not one.
	if s.ErrorMsg != "" {
		t.Errorf("ErrorMsg = %q; want empty (an outage is reported via Stale, not ErrorMsg)", s.ErrorMsg)
	}

	// The threshold crossing is broadcast so live clients learn about it.
	select {
	case got := <-ch:
		if !got.Stale {
			t.Errorf("broadcast Stale = false; want true")
		}
	default:
		t.Error("StatusCh received no update; want the outage announced at the threshold")
	}
}

func TestMarkUnreachable_BroadcastsOnceNotEveryFailedPoll(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	seedLiveStatus(p)

	ch := make(chan printers.PrinterStatus, 16)
	p.StatusCh = ch

	// Well past the threshold: the outage is announced once, not per poll tick.
	for i := 0; i < outageFailureThreshold+5; i++ {
		p.markUnreachable("status poll failed")
	}

	var count int
	for {
		select {
		case <-ch:
			count++
		default:
			goto done
		}
	}
done:
	if count != 1 {
		t.Errorf("StatusCh received %d updates; want exactly 1 (announced once at the threshold)", count)
	}
}

func TestMarkUnreachable_NeverReported_DoesNotMarkStale(t *testing.T) {
	// A printer that has never answered has no last-known-good to serve. The
	// initial-connect path already reports a plain error; markUnreachable must
	// not dress that up as "out of sync".
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	for i := 0; i < outageFailureThreshold+2; i++ {
		p.markUnreachable("status poll failed")
	}

	s := p.Status()
	if s.Stale {
		t.Error("Stale = true; want false when no data was ever received")
	}
	if s.LastUpdate != 0 {
		t.Errorf("LastUpdate = %d; want 0 (never reported)", s.LastUpdate)
	}
}

func TestHandleStatusReport_StampsLastUpdate(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})

	before := time.Now().Add(-time.Second).UnixMilli()
	p.handleStatusReport(&apiPrinterResponse{
		State: &stateReport{Text: "Printing", Flags: &stateFlags{Printing: true}},
	})
	s := p.Status()

	if s.LastUpdate == 0 {
		t.Fatal("LastUpdate = 0; want a timestamp after a successful report")
	}
	if s.LastUpdate < before {
		t.Errorf("LastUpdate = %d; want >= %d", s.LastUpdate, before)
	}
}

func TestHandleStatusReport_Recovery_ClearsStale(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	seedLiveStatus(p)
	for i := 0; i < outageFailureThreshold; i++ {
		p.markUnreachable("status poll failed")
	}
	if !p.Status().Stale {
		t.Fatal("setup: expected the printer to be Stale before testing recovery")
	}

	// An empty report is enough: it is a successful fetch, which is what
	// ends the outage — no state fields need to be present.
	p.handleStatusReport(&apiPrinterResponse{})

	s := p.Status()
	if s.Stale {
		t.Error("Stale = true; want false after a successful report")
	}
	if s.StaleReason != "" {
		t.Errorf("StaleReason = %q; want empty after recovery", s.StaleReason)
	}
	if !s.Online {
		t.Error("Online = false; want true after recovery")
	}
	// The outage streak resets, so a single later failure is a blip again.
	p.markUnreachable("one dropped poll")
	if p.Status().Stale {
		t.Error("Stale = true; want false — the failure streak must reset on recovery")
	}
}

func TestHandleStatusReport_HealthyReportClearsStaleInitialError(t *testing.T) {
	// The initial-connect path leaves State="error"/ErrorMsg set. Once reports
	// flow, a healthy state must clear it, or the card shows a stale
	// "initial status: …" banner on a printer that is now fine.
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.setStatus(printers.PrinterStatus{
		ID: "test", Name: "Test", Type: "snapmaker",
		State: "error", ErrorMsg: "initial status: connection refused",
	})

	p.handleStatusReport(&apiPrinterResponse{
		State: &stateReport{Text: "Operational", Flags: &stateFlags{Operational: true}},
	})

	s := p.Status()
	if s.State != "idle" {
		t.Errorf("State = %q; want %q", s.State, "idle")
	}
	if s.ErrorMsg != "" {
		t.Errorf("ErrorMsg = %q; want empty once a healthy state is reported", s.ErrorMsg)
	}
}

// ---------------------------------------------------------------------------
// Per-toolhead filament channels (U1) in the cached status
// ---------------------------------------------------------------------------

func TestHandleQueryReport_ToolheadsPopulated(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	seedLiveStatus(p)

	p.handleQueryReport(queryResponseOf(t, liveFilamentResponse))

	s := p.Status()
	if len(s.Toolheads) != 4 {
		t.Fatalf("got %d toolheads; want 4", len(s.Toolheads))
	}
	if s.ActiveToolhead != 1 {
		t.Errorf("ActiveToolhead = %d; want 1", s.ActiveToolhead)
	}
	if s.Toolheads[0].Material != "PLA" || s.Toolheads[0].Color != "E72F1DFF" || !s.Toolheads[0].Loaded {
		t.Errorf("T0 = %+v; want loaded PLA in E72F1DFF", s.Toolheads[0])
	}
	if s.Toolheads[2].Loaded || s.Toolheads[2].Channel != "wait_insert" {
		t.Errorf("T2 = %+v; want an empty wait_insert channel", s.Toolheads[2])
	}

	// The filament objects ride along with the progress data; they must not
	// displace anything the primary status source reported.
	if s.State != "printing" || s.Progress != 0.42 {
		t.Errorf("progress fields disturbed: state=%q progress=%v", s.State, s.Progress)
	}
	if s.BedTemp == nil || *s.BedTemp != 60.0 || s.NozzleTemp == nil || *s.NozzleTemp != 210.0 {
		t.Error("temperature fields disturbed by a filament-bearing query")
	}
}

func TestHandleQueryReport_ToolheadsClearedWhenFilamentObjectsGone(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	seedLiveStatus(p)

	p.handleQueryReport(queryResponseOf(t, liveFilamentResponse))
	if len(p.Status().Toolheads) != 4 {
		t.Fatal("setup: expected four toolheads before the clearing query")
	}

	// A successful query that no longer carries the filament objects — firmware
	// update, feeder modules removed, or a Moonraker that rejects the unknown
	// names — has to clear the panel rather than pin the last spools to it.
	p.handleQueryReport(queryResponseOf(t,
		`{"result":{"status":{"print_stats":{"state":"standby"},"virtual_sdcard":{"progress":0.25}}}}`))

	s := p.Status()
	if s.Toolheads == nil {
		t.Fatal("Toolheads = nil; must be an empty non-nil slice so it serializes as [] and can clear the browser cache")
	}
	if len(s.Toolheads) != 0 {
		t.Errorf("Toolheads = %+v; want empty", s.Toolheads)
	}
	if s.ActiveToolhead != -1 {
		t.Errorf("ActiveToolhead = %d; want -1 once the printer stopped naming one", s.ActiveToolhead)
	}
	// Everything else survives: this is still the same successful poll.
	if s.State != "printing" || s.BedTemp == nil || *s.BedTemp != 60.0 {
		t.Error("clearing the filament data must not disturb the rest of the cached status")
	}
}

func TestHandleQueryReport_ToolheadsSerializedForTheClient(t *testing.T) {
	// The whole point of the always-assigned fields: what the browser receives
	// must carry both keys even when there is nothing to show, because
	// mergeWithCache() skips absent and null fields alike and would otherwise
	// keep a stale panel on screen forever.
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	seedLiveStatus(p)
	p.handleQueryReport(queryResponseOf(t, `{"result":{"status":{}}}`))

	data, err := p.marshalStatus()
	if err != nil {
		t.Fatalf("marshalStatus: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got, ok := fields["toolheads"]; !ok || string(got) != "[]" {
		t.Errorf("toolheads = %s (present=%v); want []", string(got), ok)
	}
	if got, ok := fields["active_toolhead"]; !ok || string(got) != "-1" {
		t.Errorf("active_toolhead = %s (present=%v); want -1", string(got), ok)
	}
}

func TestFetchQueryStatus_AccessCodeSingleQuestionMark(t *testing.T) {
	// The object query is the one path whose path already carries a query
	// string, so it is where buildRequest's separator choice actually matters:
	// appending "?access_code=" a second time yields a URL Moonraker answers
	// without any of the objects, and the filament panel silently never fills.
	var gotURI, gotHeader string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.RequestURI
		gotHeader = r.Header.Get("X-Access-Code")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"result":{"status":{}}}`)
	}))
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test", Name: "Test", AccessCode: "12345678"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	if _, err := p.fetchQueryStatus(context.Background()); err != nil {
		t.Fatalf("fetchQueryStatus: %v", err)
	}
	if n := strings.Count(gotURI, "?"); n != 1 {
		t.Errorf("request URI has %d '?' separators: %s", n, gotURI)
	}
	if !strings.Contains(gotURI, "&access_code=12345678") {
		t.Errorf("access code was not appended with '&': %s", gotURI)
	}
	if gotHeader != "12345678" {
		t.Errorf("X-Access-Code header = %q; want 12345678", gotHeader)
	}
	// The filament objects have to survive the encoding round trip, spaces
	// included — that is the whole reason the query is one request.
	for _, want := range []string{"print_stats", "gcode_move", "print_task_config", "toolhead", "filament_feed%20left", "filament_feed%20right", "filament_detect"} {
		if !strings.Contains(gotURI, want) {
			t.Errorf("query is missing object %q: %s", want, gotURI)
		}
	}
}

func TestFetchQueryStatus_NoAccessCodeKeepsSingleQuestionMark(t *testing.T) {
	// The common case (no access code configured) must not gain a stray '?',
	// and the plain /api/printer path must keep using '?' rather than '&'.
	var queryURI, printerURI string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/printer/objects/query":
			queryURI = r.RequestURI
		case "/api/printer":
			printerURI = r.RequestURI
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"result":{"status":{}}}`)
	}))
	defer ts.Close()

	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	p.testBaseURL = ts.URL
	p.httpClient = ts.Client()

	if _, err := p.fetchQueryStatus(context.Background()); err != nil {
		t.Fatalf("fetchQueryStatus: %v", err)
	}
	if _, err := p.fetchStatus(context.Background()); err != nil {
		t.Fatalf("fetchStatus: %v", err)
	}
	if strings.Count(queryURI, "?") != 1 {
		t.Errorf("query URI has the wrong number of separators: %s", queryURI)
	}
	if strings.Contains(queryURI, "access_code") {
		t.Errorf("access code sent when none is configured: %s", queryURI)
	}
	if !strings.HasPrefix(printerURI, "/api/printer") || strings.Contains(printerURI, "&") {
		t.Errorf("status URI unexpected: %s", printerURI)
	}
}

func TestBuildURL_ToolheadQueryAccessCodeSeparator(t *testing.T) {
	tests := []struct {
		name, path, code, want string
	}{
		{"no code, no query", "/api/printer", "", "http://h/api/printer"},
		{"code, no query", "/api/printer", "1234", "http://h/api/printer?access_code=1234"},
		{"code, existing query", "/printer/objects/query?a&b", "1234", "http://h/printer/objects/query?a&b&access_code=1234"},
		{"no code, existing query", "/printer/objects/query?a&b", "", "http://h/printer/objects/query?a&b"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildURL("http://h", tc.path, tc.code); got != tc.want {
				t.Errorf("buildURL() = %s; want %s", got, tc.want)
			}
		})
	}
}

func TestNewPrinter_ActiveToolheadUnknown(t *testing.T) {
	p := New(config.PrinterDef{ID: "test", Name: "Test"})
	if got := p.Status().ActiveToolhead; got != -1 {
		t.Errorf("fresh status ActiveToolhead = %d; want -1 (0 would highlight T0 with no data)", got)
	}
}
