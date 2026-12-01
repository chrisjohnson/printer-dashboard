package server

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain keeps every test in this package off the real home directory.
// HMS dismissals persist to ~/.printer-dashboard/hms_dismissed.json (see
// hmsDismissPath), so without this a passing test suite would silently read and
// rewrite the developer's own dismissal store.
//
// The directory is unique per run, not a fixed path: dismissals now survive a
// process, so a fixed path would leak one run's dismissals into the next and
// make a test pass or fail depending on what ran before it.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "printer-dashboard-hms-dismiss-tests")
	if err != nil {
		panic(err)
	}
	HMSDismissDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// TestHMSDismissTrackerPersistsRoundTrip proves a dismissal survives a tracker
// rebuild, which is what a server restart or container redeploy amounts to. The
// reported symptom included the notice returning after the owner updated
// firmware and redeployed; an in-memory-only tracker guaranteed that.
func TestHMSDismissTrackerPersistsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hmsDismissFileName)

	first := newHMSDismissTracker(path)
	first.Dismiss("h2s-1", hmsMotorNoiseCode)
	first.Dismiss("h2s-1", "HMS_0501-0400-0003-0002")
	first.Dismiss("p1s-1", "HMS_0500-0000-0001-0000")

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("dismissal file was not written: %v", err)
	}

	second := newHMSDismissTracker(path)
	for _, tc := range []struct{ printer, code string }{
		{"h2s-1", hmsMotorNoiseCode},
		{"h2s-1", "HMS_0501-0400-0003-0002"},
		{"p1s-1", "HMS_0500-0000-0001-0000"},
	} {
		if !second.IsDismissed(tc.printer, tc.code) {
			t.Errorf("%s/%s not dismissed after reload; want dismissed", tc.printer, tc.code)
		}
	}

	// Per-printer isolation must survive the round trip too: a code dismissed on
	// one printer is not dismissed on another.
	if second.IsDismissed("p1s-1", hmsMotorNoiseCode) {
		t.Error("motor-noise code leaked across printers on reload")
	}
}

// TestHMSDismissTrackerLoadMissingFile is the normal first-run case: no file,
// no dismissals, no error logged, no crash.
func TestHMSDismissTrackerLoadMissingFile(t *testing.T) {
	tr := newHMSDismissTracker(filepath.Join(t.TempDir(), "absent", hmsDismissFileName))
	if tr.IsDismissed("h2s-1", hmsMotorNoiseCode) {
		t.Error("fresh tracker with no file reports a dismissal")
	}
	// Writing into a directory that does not exist yet must create it, so a
	// first-ever dismissal still persists.
	tr.Dismiss("h2s-1", hmsMotorNoiseCode)
	reloaded := newHMSDismissTracker(tr.path)
	if !reloaded.IsDismissed("h2s-1", hmsMotorNoiseCode) {
		t.Error("dismissal into a not-yet-created dir did not persist")
	}
}

// TestHMSDismissTrackerLoadCorruptFile proves a half-written or hand-edited
// store degrades to "no dismissals" rather than taking the dashboard down.
func TestHMSDismissTrackerLoadCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), hmsDismissFileName)
	if err := os.WriteFile(path, []byte(`{"h2s-1": ["HMS_0300`), 0o644); err != nil {
		t.Fatalf("seed corrupt file: %v", err)
	}

	tr := newHMSDismissTracker(path)
	if tr.IsDismissed("h2s-1", hmsMotorNoiseCode) {
		t.Error("corrupt store produced a dismissal")
	}

	// And it must still be writable: the next dismissal replaces the junk.
	tr.Dismiss("h2s-1", hmsMotorNoiseCode)
	if !newHMSDismissTracker(path).IsDismissed("h2s-1", hmsMotorNoiseCode) {
		t.Error("dismissal after a corrupt load did not persist")
	}
}

// TestHMSDismissTrackerPersistPrunesOnReconcile proves the file tracks removals,
// not just additions — otherwise the store grows forever with codes that
// cleared months ago, and a printer that re-fires one stays hidden.
func TestHMSDismissTrackerPersistPrunesOnReconcile(t *testing.T) {
	path := filepath.Join(t.TempDir(), hmsDismissFileName)

	tr := newHMSDismissTracker(path)
	tr.Dismiss("h2s-1", hmsMotorNoiseCode)
	tr.Dismiss("h2s-1", "HMS_0501-0400-0003-0002")
	tr.Dismiss("p1s-1", "HMS_0500-0000-0001-0000")

	// The printer explicitly cleared everything on h2s-1 (Reconcile with an
	// empty active set is what server.reconcileHMSDismissals does there).
	tr.Reconcile("h2s-1", nil)

	reloaded := newHMSDismissTracker(path)
	if reloaded.IsDismissed("h2s-1", hmsMotorNoiseCode) {
		t.Error("reconciled code still dismissed after reload")
	}
	if reloaded.IsDismissed("h2s-1", "HMS_0501-0400-0003-0002") {
		t.Error("reconciled code still dismissed after reload (second code)")
	}
	if !reloaded.IsDismissed("p1s-1", "HMS_0500-0000-0001-0000") {
		t.Error("reconciling one printer pruned another printer's dismissals")
	}
}

// TestHMSDismissTrackerNoPathStaysInMemory covers the "no home directory"
// degradation: the tracker must work, just not persist, and must not panic.
func TestHMSDismissTrackerNoPathStaysInMemory(t *testing.T) {
	tr := newHMSDismissTracker("")
	tr.Dismiss("h2s-1", hmsMotorNoiseCode)
	if !tr.IsDismissed("h2s-1", hmsMotorNoiseCode) {
		t.Error("in-memory dismissal was not recorded")
	}
	tr.Reconcile("h2s-1", nil)
	if tr.IsDismissed("h2s-1", hmsMotorNoiseCode) {
		t.Error("reconcile failed to clear an in-memory dismissal")
	}
}
