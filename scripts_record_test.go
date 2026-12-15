package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// withTestEventDB opens an empty database for the test and restores the previous one afterwards
func withTestEventDB(t *testing.T) {
	t.Helper()
	dbMutex.Lock()
	oldDB, oldInit := eventDB, dbInitialized
	eventDB, dbInitialized = nil, false
	dbMutex.Unlock()
	t.Cleanup(func() {
		dbMutex.Lock()
		if eventDB != nil {
			eventDB.Close()
		}
		eventDB, dbInitialized = oldDB, oldInit
		dbMutex.Unlock()
	})
	if err := InitEventDatabase(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	if err := scriptsEnsureTables(); err != nil {
		t.Fatal(err)
	}
}

func TestExternalNumber(t *testing.T) {
	for _, c := range []struct {
		in   any
		want float64
		ok   bool
	}{
		{1234.5, 1234.5, true}, {int64(7), 7, true}, {" 891,15 ", 891.15, true}, {"1300", 1300, true},
		{true, 1, true}, {false, 0, true}, {"unavailable", 0, false}, {"NaN", 0, false}, {map[string]any{}, 0, false},
	} {
		got, ok := externalNumber(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("externalNumber(%v) = %v, %v; want %v, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// record() stores values per house, history("ext:…") reads them back, the chart gets them per name (#318, #313)
func TestScriptRecordAndHistory(t *testing.T) {
	withTestEventDB(t)
	if _, err := eventDB.Exec(`UPDATE temperature_log_settings SET enabled = 1`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	device := scriptDevice{AccountID: "a", InstallationID: "house1", GatewaySerial: "gw", DeviceID: "0"}
	run := func(code string, at time.Time, dryRun bool) *scriptRunResult {
		t.Helper()
		rc := &scriptRun{ctx: context.Background(), device: device, dryRun: dryRun, now: at,
			state: map[string]any{}, stateSet: map[string]bool{}, httpCache: map[string]any{}}
		return rc.run(code)
	}

	// Testlauf: nothing stored
	if res := run(`record("wp_leistung", 900, "W")`, now, true); res.Status != "ok" {
		t.Fatalf("dry run: %+v", res)
	}
	var count int
	eventDB.QueryRow(`SELECT COUNT(*) FROM external_values`).Scan(&count)
	if count != 0 {
		t.Fatalf("dry run stored %d values", count)
	}

	// A power meter every minute: 900 W, a spike, a decimal comma as Home Assistant sends it
	for i, v := range []string{`900`, `910`, `1990`, `"905,5"`, `920`} {
		if res := run(`record("wp_leistung", `+v+`, "W")`, now.Add(time.Duration(i-4)*time.Minute), false); res.Status != "ok" {
			t.Fatalf("record %s: %+v", v, res)
		}
	}
	// nil (a failed httpGet) and "unavailable" (Home Assistant) record nothing and do not stop the script
	if res := run(`record("pv", nil, "W"); record("pv", "unavailable", "W"); true`, now, false); res.Status != "ok" || len(res.Logs) != 2 {
		t.Fatalf("record nil: %+v", res)
	}
	// Another house does not mix in
	other := device
	other.InstallationID = "house2"
	rc := &scriptRun{ctx: context.Background(), device: other, now: now, state: map[string]any{}, stateSet: map[string]bool{}}
	if res := rc.run(`record("wp_leistung", 5)`); res.Status != "ok" {
		t.Fatalf("record other house: %+v", res)
	}

	since := now.Add(-10 * time.Minute).Format(time.RFC3339)
	for agg, want := range map[string]any{"median": 910.0, "max": 1990.0, "min": 900.0, "count": int64(5), "last": 920.0} {
		got, err := scriptExternalHistory(context.Background(), eventDB, "house1", "wp_leistung", agg, since, now)
		if err != nil || got != want {
			t.Errorf("history ext %s = %v (%T), %v; want %v", agg, got, got, err, want)
		}
	}
	if got, _ := scriptExternalHistory(context.Background(), eventDB, "house1", "unbekannt", "median", since, now); got != nil {
		t.Errorf("unknown name = %v, want nil", got)
	}

	series, err := getExternalSeries(eventDB, "house1", now.Add(-time.Hour), now.Add(time.Minute))
	if err != nil || len(series) != 1 || series[0].Name != "wp_leistung" || series[0].Unit != "W" || len(series[0].Points) != 5 {
		t.Fatalf("series = %+v, %v", series, err)
	}
	if series[0].Points[3][1] != 905.5 {
		t.Errorf("decimal comma stored as %v", series[0].Points[3][1])
	}

	// The chart endpoint
	w := httptest.NewRecorder()
	externalValuesDataHandler(w, httptest.NewRequest("GET", "/api/external-values/data?installationId=house1&hours=2", nil))
	var body struct {
		Success bool             `json:"success"`
		Series  []ExternalSeries `json:"series"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || !body.Success || len(body.Series) != 1 {
		t.Fatalf("handler: %s", w.Body.String())
	}

	// A variable named like a built-in function gets a German hint
	if res := run(`let values = 1; values`, now, true); res.Status != "error" || !strings.Contains(res.Error, "values ist eine eingebaute Funktion") {
		t.Errorf("builtin name: %+v", res)
	}

	// Wrong input stops the script with a message
	for code, want := range map[string]string{
		`record("a/b", 1)`:      "name",
		`record("x", {"a": 1})`: "Zahl",
		`record("x")`:           "value",
	} {
		if res := run(code, now, false); res.Status != "error" || !strings.Contains(res.Error, want) {
			t.Errorf("%s: %+v, want error with %q", code, res, want)
		}
	}

	// Old values go with the retention of the data recording
	if _, err := eventDB.Exec(`INSERT INTO external_values (house_id, name, timestamp, value) VALUES ('house1', 'alt', ?, 1)`,
		now.AddDate(0, 0, -100).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if err := CleanupOldExternalValues(90); err != nil {
		t.Fatal(err)
	}
	eventDB.QueryRow(`SELECT COUNT(*) FROM external_values WHERE name = 'alt'`).Scan(&count)
	if count != 0 {
		t.Error("old value kept")
	}
}

func TestScriptRecordNameLimit(t *testing.T) {
	withTestEventDB(t)
	now := time.Now()
	for i := 0; i < externalValuesMaxNames; i++ {
		if err := saveExternalValue(eventDB, "h", "n"+string(rune('A'+i%26))+string(rune('a'+i/26)), "", 1, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := saveExternalValue(eventDB, "h", "nAa", "", 2, now); err != nil {
		t.Errorf("known name refused: %v", err)
	}
	if err := saveExternalValue(eventDB, "h", "neu", "", 1, now); err == nil {
		t.Error("name above the limit accepted")
	}
	if err := saveExternalValue(eventDB, "anderes", "neu", "", 1, now); err != nil {
		t.Errorf("limit counts per house: %v", err)
	}
}

// requestSnapshot(): nothing in a test run beyond saying it would, at most one snapshot per minute
func TestScriptRequestSnapshotGuards(t *testing.T) {
	withTestEventDB(t)
	device := scriptDevice{AccountID: "a", InstallationID: "inst", GatewaySerial: "gw", DeviceID: "0"}
	now := time.Now().UTC().Truncate(time.Second)
	run := func(dryRun bool) scriptAction {
		t.Helper()
		rc := &scriptRun{ctx: context.Background(), device: device, dryRun: dryRun, now: now, state: map[string]any{}, stateSet: map[string]bool{}}
		rc.run(`requestSnapshot()`)
		if len(rc.actions) != 1 {
			t.Fatalf("actions = %+v", rc.actions)
		}
		return rc.actions[0]
	}

	if a := run(true); a.Status != "error" || !strings.Contains(a.Detail, "Datenaufzeichnung") {
		t.Errorf("recording off: %+v", a)
	}
	eventDB.Exec(`UPDATE temperature_log_settings SET enabled = 1`)
	if a := run(true); a.Status != "dry-run" {
		t.Errorf("test run: %+v", a)
	}
	flow := 1000.0
	if err := SaveTemperatureSnapshot(&TemperatureSnapshot{Timestamp: now.Add(-30 * time.Second), InstallationID: "inst", GatewayID: "gw",
		DeviceID: "0", AccountID: "a", AccountName: "A", SampleInterval: 5, VolumetricFlow: &flow}); err != nil {
		t.Fatal(err)
	}
	if a := run(false); a.Status != "recently-done" {
		t.Errorf("snapshot 30 s ago: %+v", a)
	}
}

// The examples of docs/SCRIPTS.md for record and requestSnapshot compile
func TestScriptRecordExamplesCompile(t *testing.T) {
	docs := scriptDocs()
	start := strings.Index(docs, "## Externe Werte aufzeichnen")
	end := strings.Index(docs, "## Beispiele")
	if start < 0 || end < start {
		t.Fatal("section missing")
	}
	blocks := strings.Split(docs[start:end], "```")
	if len(blocks) < 5 {
		t.Fatalf("expected two examples, got %d blocks", len(blocks))
	}
	for i := 1; i < len(blocks); i += 2 {
		if err := validateScript(blocks[i]); err != nil {
			t.Errorf("example %d: %v\n%s", i/2+1, err, blocks[i])
		}
	}
}

// #319: an inactive script can be saved with an error, e.g. to switch it off after going back to a
// version without one of its functions; an active one can't
func TestScriptSaveInactiveWithError(t *testing.T) {
	withTestEventDB(t)
	broken := func(enabled bool) *Script {
		return &Script{Name: "Shelly", Schedule: "* * * * *", Enabled: enabled, Code: `unknownFunction("x")`,
			scriptDevice: scriptDevice{AccountID: "a", InstallationID: "1", GatewaySerial: "gw", DeviceID: "0"}}
	}
	if _, err := saveScript(broken(true)); err == nil || !strings.Contains(err.Error(), "Inaktiv lässt sich") {
		t.Fatalf("active with error: %v", err)
	}
	w := httptest.NewRecorder()
	body, _ := json.Marshal(broken(false))
	scriptsSaveHandler(w, httptest.NewRequest("POST", "/api/scripts/save", bytes.NewReader(body)))
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out)
	if out["success"] != true || !strings.HasPrefix(fmt.Sprint(out["warning"]), "Syntaxfehler") {
		t.Fatalf("inactive with error: %v", out)
	}
	if s := (&Script{Enabled: false, Code: `1 + 1`}); scriptSyntaxWarning(s) != "" {
		t.Errorf("warning for a correct script: %q", scriptSyntaxWarning(s))
	}
}

// kwh: each value holds until the next one, at most 15 minutes, the last one until now. Calls the helper
// directly: history() in a script reads through aiReadOnlyDB, which follows the configured database path
// (accounts store, ./viessmann_events.db) and not the test database.
func TestScriptHistoryKwh(t *testing.T) {
	withTestEventDB(t)
	eventDB.Exec(`UPDATE temperature_log_settings SET enabled = 1`)
	now := time.Now().UTC().Truncate(time.Second)
	device := scriptDevice{AccountID: "a", InstallationID: "house1", GatewaySerial: "gw", DeviceID: "0"}
	run := func(code string, at time.Time) *scriptRunResult {
		rc := &scriptRun{ctx: context.Background(), device: device, now: at,
			state: map[string]any{}, stateSet: map[string]bool{}, httpCache: map[string]any{}}
		return rc.run(code)
	}
	// 1 kW for 10 minutes, 2 kW for 10 minutes, then nothing for an hour (meter down), then 0.5 kW
	start := now.Add(-2 * time.Hour)
	for _, p := range []struct {
		min  int
		code string
	}{{0, `record("PV", 1000, "W")`}, {10, `record("PV", 2000, "W")`}, {80, `record("PV", 0.5, "kW")`}, {0, `record("Temp", 20, "°C")`}} {
		if res := run(p.code, start.Add(time.Duration(p.min)*time.Minute)); res.Status != "ok" {
			t.Fatalf("%s: %+v", p.code, res)
		}
	}
	kwh := func(name string, minutes int) (any, error) {
		since := now.Add(-time.Duration(minutes) * time.Minute).Format(time.RFC3339)
		return scriptExternalHistory(context.Background(), eventDB, "house1", name, "kwh", since, now)
	}
	// 1 kW × 10 min + 2 kW × 15 min (capped) + 0.5 kW × 15 min (last one, capped) = 0.1667 + 0.5 + 0.125
	if got, err := kwh("PV", 180); err != nil || got != 0.792 {
		t.Errorf("kwh = %v, %v", got, err)
	}
	// Only the last 30 minutes: the 0.5 kW from 40 minutes ago are outside
	if got, err := kwh("PV", 30); err != nil || got != nil {
		t.Errorf("kwh without values = %v, %v", got, err)
	}
	if _, err := kwh("Temp", 180); err == nil || !strings.Contains(err.Error(), "W oder kW") {
		t.Errorf("kwh of °C: %v", err)
	}
}

// Runs without an executed action are kept only when the log, variables or actions change, else hourly (#321)
func TestScriptRunNews(t *testing.T) {
	withTestEventDB(t)
	s := &Script{ID: "s1"}
	count := func() int {
		var n int
		eventDB.QueryRow(`SELECT COUNT(*) FROM script_runs WHERE script_id = 's1'`).Scan(&n)
		return n
	}
	run := func(logs []string, state map[string]any, actions ...scriptAction) *scriptRunResult {
		if actions == nil {
			actions = []scriptAction{}
		}
		return &scriptRunResult{Status: "ok", Result: 1234.5, Logs: logs, State: state, Actions: actions}
	}
	steps := []struct {
		name    string
		trigger string
		res     *scriptRunResult
		want    int
	}{
		{"first run", "schedule", run([]string{}, nil), 1},
		{"same, other result", "schedule", &scriptRunResult{Status: "ok", Result: 99.0, Logs: []string{}, Actions: []scriptAction{}}, 1},
		{"a log line", "schedule", run([]string{"Leistung 900"}, nil), 2},
		{"same log line", "schedule", run([]string{"Leistung 900"}, nil), 2},
		{"a variable", "schedule", run([]string{"Leistung 900"}, map[string]any{"snap": int64(1765640000)}), 3},
		{"same variable", "schedule", run([]string{"Leistung 900"}, map[string]any{"snap": int64(1765640000)}), 3},
		{"snapshot taken", "schedule", run([]string{"Leistung 900"}, map[string]any{"snap": int64(1765640000)},
			scriptAction{Function: "requestSnapshot", Status: "executed", Detail: "Aufnahme gespeichert"}), 4},
		{"manual run", "manual", run([]string{"Leistung 900"}, map[string]any{"snap": int64(1765640000)}), 5},
		{"error", "schedule", &scriptRunResult{Status: "error", Error: "kaputt", Logs: []string{}, Actions: []scriptAction{}}, 6},
	}
	for _, st := range steps {
		scriptRecordRun(s, st.trigger, st.res)
		if got := count(); got != st.want {
			t.Fatalf("%s: %d runs kept, want %d", st.name, got, st.want)
		}
	}
	// An hour after the latest kept run the same run is kept again as a sign of life
	same := run([]string{}, nil)
	scriptRecordRun(s, "schedule", same)
	scriptRecordRun(s, "schedule", same)
	if got := count(); got != 7 {
		t.Fatalf("after the error: %d runs, want 7", got)
	}
	eventDB.Exec(`UPDATE script_runs SET timestamp = ? WHERE id = (SELECT MAX(id) FROM script_runs)`, time.Now().Add(-61*time.Minute).UTC().Format(time.RFC3339))
	scriptRecordRun(s, "schedule", same)
	if got := count(); got != 8 {
		t.Fatalf("heartbeat: %d runs, want 8", got)
	}
}

// A snapshot stands for the time since the previous one, so a regular snapshot after one requested by a script
// does not count the full interval again (consumption = power × interval)
func TestSnapshotInterval(t *testing.T) {
	now := time.Date(2026, 12, 15, 7, 50, 0, 0, time.UTC)
	for _, tt := range []struct {
		last time.Time
		want int
	}{
		{time.Time{}, 10},                // first snapshot
		{now.Add(-10 * time.Minute), 10}, // regular
		{now.Add(-3 * time.Minute), 3},   // after a snapshot of a script
		{now.Add(-150 * time.Second), 3}, // rounded
		{now.Add(-20 * time.Second), 1},  // at least a minute
		{now.Add(-95 * time.Minute), 10}, // after a gap at most the regular interval
		{now.Add(-10*time.Minute - 25*time.Second), 10},
	} {
		if got := snapshotInterval(tt.last, now, 10); got != tt.want {
			t.Errorf("snapshotInterval(%v before) = %d, want %d", now.Sub(tt.last), got, tt.want)
		}
	}
}
