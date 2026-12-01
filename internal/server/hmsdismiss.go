package server

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// HMSDismissDir, when non-empty, overrides the directory the dismissal file
// lives in. It exists for the same reason bambu.DefaultTokenDir does — tests
// point it at a temp dir instead of the real home — and it is resolved per call
// rather than captured at package init so setting it (or HOME) after import
// still takes effect.
var HMSDismissDir string

// hmsDismissFileName is the dismissal store's basename inside the data dir.
const hmsDismissFileName = "hms_dismissed.json"

// hmsDismissPath resolves where dismissals persist to:
// ~/.printer-dashboard/hms_dismissed.json, the same data directory the Bambu
// token cache already uses (see bambu.DefaultTokenDir). Returns "" when no
// home directory can be determined, which means "no persistence": the tracker
// still works, it just forgets on exit as it always used to.
func hmsDismissPath() string {
	if HMSDismissDir != "" {
		return filepath.Join(HMSDismissDir, hmsDismissFileName)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		log.Printf("hms dismissals: cannot resolve home directory, dismissals will not persist: %v", err)
		return ""
	}
	return filepath.Join(home, ".printer-dashboard", hmsDismissFileName)
}

// HMSDismissTracker records HMS (Health Management System) codes the user has
// dismissed per printer.
//
// Dismissal is display-layer only — the printer is never told (the Bambu
// protocol has no command that clears or acknowledges an HMS entry; see
// docs/printer-protocol-reference.md §6) — so what this tracks is "the operator
// has already seen this code on this printer", nothing more.
//
// It is persisted to disk (see hmsDismissPath) rather than kept in memory,
// because the codes it suppresses are long-lived: an H2S maintenance notice
// such as a due lubrication or motor-noise recalibration is re-asserted on
// every full status push for days or weeks, so an in-memory dismissal was lost
// by the next container redeploy and the notice the operator had already read
// came back as if it had never been dismissed.
type HMSDismissTracker struct {
	mu        sync.RWMutex
	dismissed map[string]map[string]struct{}
	path      string
}

// NewHMSDismissTracker creates a tracker holding the dismissals persisted at
// the default path, or an empty one when nothing has been saved yet.
func NewHMSDismissTracker() *HMSDismissTracker {
	return newHMSDismissTracker(hmsDismissPath())
}

// newHMSDismissTracker builds a tracker backed by a specific file. path may be
// "" for no persistence. Split out so tests drive the real load/save code
// against a temp dir without touching the process's home.
func newHMSDismissTracker(path string) *HMSDismissTracker {
	return &HMSDismissTracker{
		dismissed: loadHMSDismissals(path),
		path:      path,
	}
}

// Dismiss marks code as dismissed for printerID and persists the change.
func (t *HMSDismissTracker) Dismiss(printerID, code string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	codes := t.dismissed[printerID]
	if codes == nil {
		codes = make(map[string]struct{})
		t.dismissed[printerID] = codes
	}
	if _, ok := codes[code]; ok {
		return // already dismissed; don't rewrite the file on a repeat click
	}
	codes[code] = struct{}{}
	t.saveLocked()
}

// IsDismissed reports whether code has been dismissed for printerID.
func (t *HMSDismissTracker) IsDismissed(printerID, code string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	_, ok := t.dismissed[printerID][code]
	return ok
}

// Reconcile clears dismissals for printerID that are no longer present in
// activeCodes, and persists the result. This is what keeps a dismissal from
// suppressing a code forever: dismissal applies to the occurrence the user
// actually saw, so once the printer says the condition is gone a later
// occurrence has to be able to notify again.
//
// Callers must only invoke it when the printer itself asserted the clear — see
// Server.reconcileHMSDismissals, which gates on the driver's per-report
// HMSExplicitClear signal. Passing an active set derived from a report that
// merely omitted `hms` is what made dismissals fail to stick.
func (t *HMSDismissTracker) Reconcile(printerID string, activeCodes []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	codes := t.dismissed[printerID]
	if len(codes) == 0 {
		return
	}
	active := make(map[string]struct{}, len(activeCodes))
	for _, c := range activeCodes {
		active[c] = struct{}{}
	}
	removed := false
	for c := range codes {
		if _, ok := active[c]; !ok {
			delete(codes, c)
			removed = true
		}
	}
	if len(codes) == 0 {
		delete(t.dismissed, printerID)
		removed = true
	}
	if removed {
		t.saveLocked()
	}
}

// saveLocked writes the current dismissal set to disk. Callers must hold t.mu.
//
// The write is atomic — a temp file in the destination directory followed by a
// rename — because this file is read back at startup and a crash or a container
// being killed mid-write must never leave a half-written store behind: a
// truncated JSON file would be indistinguishable from corruption, and the
// operator would silently lose every dismissal.
func (t *HMSDismissTracker) saveLocked() {
	if t.path == "" {
		return
	}
	dir := filepath.Dir(t.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("hms dismissals: cannot create %s: %v", dir, err)
		return
	}

	out := make(map[string][]string, len(t.dismissed))
	for pid, codes := range t.dismissed {
		list := make([]string, 0, len(codes))
		for c := range codes {
			list = append(list, c)
		}
		// Sorted so the file is stable across writes and a diff of two dumps
		// shows real changes rather than map iteration order.
		sort.Strings(list)
		if len(list) > 0 {
			out[pid] = list
		}
	}

	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		log.Printf("hms dismissals: encode failed: %v", err)
		return
	}

	tmp, err := os.CreateTemp(dir, hmsDismissFileName+".tmp-*")
	if err != nil {
		log.Printf("hms dismissals: cannot create temp file in %s: %v", dir, err)
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename below succeeds

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		log.Printf("hms dismissals: write failed: %v", err)
		return
	}
	if err := tmp.Close(); err != nil {
		log.Printf("hms dismissals: close failed: %v", err)
		return
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		log.Printf("hms dismissals: chmod failed: %v", err)
	}
	if err := os.Rename(tmpName, t.path); err != nil {
		log.Printf("hms dismissals: rename to %s failed: %v", t.path, err)
		return
	}
}

// loadHMSDismissals reads the persisted set from path. A missing file is the
// normal first-run case and yields an empty map. A file that exists but cannot
// be parsed also yields an empty map, and says so: losing the dismissals is
// bad, but a dashboard that refuses to start over a side file the operator
// cannot even see is worse.
func loadHMSDismissals(path string) map[string]map[string]struct{} {
	dismissed := make(map[string]map[string]struct{})
	if path == "" {
		return dismissed
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("hms dismissals: cannot read %s: %v", path, err)
		}
		return dismissed
	}

	var raw map[string][]string
	if err := json.Unmarshal(data, &raw); err != nil {
		log.Printf("hms dismissals: %s is not valid JSON, starting with no dismissals: %v", path, err)
		return dismissed
	}

	for pid, codes := range raw {
		set := make(map[string]struct{}, len(codes))
		for _, c := range codes {
			if c != "" {
				set[c] = struct{}{}
			}
		}
		if len(set) > 0 {
			dismissed[pid] = set
		}
	}
	return dismissed
}
