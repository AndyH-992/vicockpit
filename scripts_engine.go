package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/expr-lang/expr"
)

// Automation scripts written in the expr language (https://expr-lang.org).
// A script is bound to one device; all functions operate on that device.

const (
	scriptMaxActionsPerRun = 10
	scriptRepeatGuard      = 15 * time.Minute // An identical action is not repeated within this time
	scriptDataMaxAge       = 30 * time.Minute // Cached live values / snapshots up to this age are used without an API call
)

// scriptRunTimeout ends a run, also one whose function still waits (a variable for the tests)
var scriptRunTimeout = 60 * time.Second

// scriptFunc describes a function available in scripts. The documentation is generated from this table.
type scriptFunc struct {
	Name     string
	Category string
	Sig      string
	Desc     string
	Example  string
	Action   bool // Changes device settings
	Impl     func(rc *scriptRun, args []any) (any, error)
}

// scriptDevice identifies the device a script works on
type scriptDevice struct {
	AccountID      string `json:"accountId"`
	InstallationID string `json:"installationId"`
	GatewaySerial  string `json:"gatewaySerial"`
	DeviceID       string `json:"deviceId"`
}

// scriptAction is an action executed (or planned in a dry run) by a script
type scriptAction struct {
	Function string `json:"function"`
	Args     []any  `json:"args"`
	Status   string `json:"status"` // executed, dry-run, unchanged, recently-done, updated (warning text), error
	Detail   string `json:"detail,omitempty"`
}

// scriptRun holds the state of a single script execution
type scriptRun struct {
	ctx       context.Context
	scriptID  string
	device    scriptDevice
	dryRun    bool
	now       time.Time
	features  *DeviceFeatures
	weather   *weatherData
	httpCache map[string]any // httpGet responses of this run, by URL and headers
	logs      []string
	actions   []scriptAction
	state     map[string]any
	stateSet  map[string]bool
	finished  func() // Called when the goroutine of the run ends (runScript: the script may start again)

	// What the run has done so far, for run() when it gives up a run whose function still waits. Set by
	// the goroutine of the run after each function call; logs and actions only grow, so the part
	// published does not change anymore.
	mu          sync.Mutex
	doneLogs    []string
	doneActions []scriptAction
	doneState   map[string]any
}

// publish makes what the run has done so far readable for run() (in the goroutine of the run)
func (rc *scriptRun) publish(stateChanged bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.doneLogs, rc.doneActions = rc.logs, rc.actions
	if stateChanged {
		rc.doneState = make(map[string]any, len(rc.stateSet))
		for k := range rc.stateSet {
			rc.doneState[k] = rc.state[k]
		}
	}
}

// scriptRunResult is returned by runScript and stored in the run log
type scriptRunResult struct {
	Status   string         `json:"status"` // ok, error
	Result   any            `json:"result"`
	Error    string         `json:"error,omitempty"`
	Logs     []string       `json:"logs"`
	Actions  []scriptAction `json:"actions"`
	State    map[string]any `json:"state,omitempty"`
	DryRun   bool           `json:"dryRun"`
	Duration string         `json:"duration"`
}

var (
	scriptRecentActions   = map[string]time.Time{} // scriptID|action signature -> time
	scriptRecentActionsMu sync.Mutex

	scriptLastFetch   = map[string]time.Time{} // device cache key -> last API fetch triggered by scripts
	scriptLastFetchMu sync.Mutex
)

// --- Value helpers ---

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func argFloat(args []any, i int, name string) (float64, error) {
	if i >= len(args) {
		return 0, fmt.Errorf("Parameter %s fehlt", name)
	}
	f, ok := toFloat(args[i])
	if !ok {
		return 0, fmt.Errorf("Parameter %s muss eine Zahl sein, ist %T", name, args[i])
	}
	return f, nil
}

func argStr(args []any, i int, name string) (string, error) {
	if i >= len(args) {
		return "", fmt.Errorf("Parameter %s fehlt", name)
	}
	s, ok := args[i].(string)
	if !ok {
		return "", fmt.Errorf("Parameter %s muss ein Text sein, ist %T", name, args[i])
	}
	return s, nil
}

func sameNumber(a any, b float64) bool {
	f, ok := toFloat(a)
	return ok && math.Abs(f-b) < 0.001
}

// --- Feature access ---

// loadFeatures returns live values without burdening the API quota: the shared features cache
// (filled by temperature logger and dashboard) is used if it is younger than scriptDataMaxAge.
// Only if there is no recent data, scripts fetch themselves, at most once per device per scriptDataMaxAge.
func (rc *scriptRun) loadFeatures() (*DeviceFeatures, error) {
	if rc.features != nil {
		return rc.features, nil
	}
	if rc.device.GatewaySerial == "" {
		return nil, errNoViessmannDevice
	}
	key := fmt.Sprintf("%s:%s:%s", rc.device.InstallationID, rc.device.GatewaySerial, rc.device.DeviceID)
	featuresCacheMutex.RLock()
	cached := featuresCache[key]
	featuresCacheMutex.RUnlock()
	if cached != nil && time.Since(cached.LastUpdate) < scriptDataMaxAge {
		rc.features = cached
		return cached, nil
	}

	scriptLastFetchMu.Lock()
	allowed := time.Since(scriptLastFetch[key]) >= scriptDataMaxAge
	if allowed {
		scriptLastFetch[key] = time.Now()
	}
	scriptLastFetchMu.Unlock()
	if !allowed {
		if cached != nil {
			rc.features = cached
			return cached, nil
		}
		return nil, fmt.Errorf("keine aktuellen Live-Daten im Cache (API-Abruf durch Skripte max. alle %d Minuten, Temperatur-Logging aktivieren)", int(scriptDataMaxAge.Minutes()))
	}

	token, ok := getValidAccountToken(rc.device.AccountID)
	if !ok {
		return nil, fmt.Errorf("Account %s nicht angemeldet", rc.device.AccountID)
	}
	rc.logs = append(rc.logs, "Hinweis: keine aktuellen Daten im Cache, Live-Werte von Viessmann abgerufen")
	features, err := fetchFeaturesWithCache(rc.device.InstallationID, rc.device.GatewaySerial, rc.device.DeviceID, token.AccessToken)
	if err != nil {
		return nil, err
	}
	rc.features = features
	return features, nil
}

// cachedValue reads a feature property only if recent data is cached (never calls the API)
func (rc *scriptRun) cachedValue(prop string, names ...string) any {
	if rc.features == nil {
		key := fmt.Sprintf("%s:%s:%s", rc.device.InstallationID, rc.device.GatewaySerial, rc.device.DeviceID)
		featuresCacheMutex.RLock()
		cached := featuresCache[key]
		featuresCacheMutex.RUnlock()
		if cached == nil || time.Since(cached.LastUpdate) >= scriptDataMaxAge {
			return nil
		}
		rc.features = cached
	}
	for _, n := range names {
		if v, _ := rc.featureProp(n, prop); v != nil {
			return v
		}
	}
	return nil
}

// snapshotValue reads the latest value of a temperature_snapshots column (temperature logger)
func (rc *scriptRun) snapshotValue(column string) any {
	db, err := aiReadOnlyDB()
	if err != nil || !scriptHistoryColumn.MatchString(column) {
		return nil
	}
	since := time.Now().Add(-scriptDataMaxAge).UTC().Format(time.RFC3339)
	var v any
	err = db.QueryRowContext(rc.ctx, fmt.Sprintf(`SELECT %s FROM temperature_snapshots WHERE installation_id = ? AND gateway_id = ?
		AND device_id = ? AND timestamp >= ? AND %s IS NOT NULL ORDER BY timestamp DESC LIMIT 1`, column, column),
		rc.device.InstallationID, rc.device.GatewaySerial, rc.device.DeviceID, since).Scan(&v)
	if err != nil {
		return nil
	}
	return v
}

// value reads a measured value: features cache, then latest logger snapshot, then (rate-limited) API fetch
func (rc *scriptRun) value(column string, prop string, names ...string) (any, error) {
	if v := rc.cachedValue(prop, names...); v != nil {
		return v, nil
	}
	if column != "" {
		if v := rc.snapshotValue(column); v != nil {
			return v, nil
		}
	}
	for _, n := range names {
		v, err := rc.featureProp(n, prop)
		if err != nil || v != nil {
			return v, err
		}
	}
	return nil, nil
}

func (rc *scriptRun) findFeature(name string) (*Feature, error) {
	features, err := rc.loadFeatures()
	if err != nil {
		return nil, err
	}
	for i := range features.RawFeatures {
		if features.RawFeatures[i].Feature == name {
			return &features.RawFeatures[i], nil
		}
	}
	return nil, nil
}

// featureProp returns properties[prop].value of a feature, or nil
func (rc *scriptRun) featureProp(name, prop string) (any, error) {
	f, err := rc.findFeature(name)
	if err != nil || f == nil {
		return nil, err
	}
	if p, ok := f.Properties[prop].(map[string]any); ok {
		return p["value"], nil
	}
	return nil, nil
}

// firstFeatureValue returns the "value" property of the first existing feature
func (rc *scriptRun) firstFeatureValue(names ...string) (any, error) {
	for _, n := range names {
		v, err := rc.featureProp(n, "value")
		if err != nil {
			return nil, err
		}
		if v != nil {
			return v, nil
		}
	}
	return nil, nil
}

// --- Actions ---

// action runs a control command unless the current value already matches (current == nil means unknown).
func (rc *scriptRun) action(fn string, args []any, unchanged bool, h http.HandlerFunc, body map[string]any) (any, error) {
	a := scriptAction{Function: fn, Args: args}
	defer func() { rc.actions = append(rc.actions, a) }()

	if unchanged {
		a.Status = "unchanged"
		a.Detail = "Wert ist bereits gesetzt"
		return false, nil
	}

	sig := rc.scriptID + "|" + fn + "|" + toJSON(args)
	scriptRecentActionsMu.Lock()
	last, recent := scriptRecentActions[sig]
	scriptRecentActionsMu.Unlock()
	if recent && time.Since(last) < scriptRepeatGuard && !rc.dryRun {
		a.Status = "recently-done"
		a.Detail = fmt.Sprintf("vor %s bereits ausgeführt, Cloud-Wert noch nicht aktualisiert", time.Since(last).Round(time.Second))
		return false, nil
	}

	executed := 0
	for _, x := range rc.actions {
		if (x.Status == "executed" || x.Status == "dry-run") && !scriptWarningFuncs[x.Function] && x.Function != "requestSnapshot" {
			executed++
		}
	}
	if executed >= scriptMaxActionsPerRun {
		a.Status = "error"
		a.Detail = "zu viele Aktionen in einem Lauf"
		return false, fmt.Errorf("maximal %d Aktionen pro Lauf", scriptMaxActionsPerRun)
	}

	if rc.dryRun {
		a.Status = "dry-run"
		a.Detail = "würde ausgeführt"
		return true, nil
	}

	// Not once the run is given up (time limit, shutdown): its log would not show the command
	if err := rc.ctx.Err(); err != nil {
		a.Status = "error"
		a.Detail = "Lauf abgebrochen"
		return false, err
	}

	body["accountId"] = rc.device.AccountID
	body["installationId"] = rc.device.InstallationID
	body["gatewaySerial"] = rc.device.GatewaySerial
	body["deviceId"] = rc.device.DeviceID
	status, resp := aiCallHandler(requireHeatingCommandTarget(h), http.MethodPost, "/", body)
	var parsed struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	json.Unmarshal([]byte(resp), &parsed)
	if status != http.StatusOK || !parsed.Success {
		a.Status = "error"
		a.Detail = parsed.Error
		if a.Detail == "" {
			a.Detail = truncateString(strings.TrimSpace(resp), 300)
		}
		return false, fmt.Errorf("%s fehlgeschlagen: %s", fn, a.Detail)
	}

	a.Status = "executed"
	scriptRecentActionsMu.Lock()
	scriptRecentActions[sig] = time.Now()
	scriptRecentActionsMu.Unlock()
	return true, nil
}

// --- Function table ---

var scriptHistoryColumn = regexp.MustCompile(`^[a-z0-9_]+$`)

// scriptHistoryMedian is history(col, minutes, "median"): the middle of the recorded values since the given
// time (mean of the two middle ones for an even count), nil without values. SQLite has no median.
// col must have been checked against scriptHistoryColumn and the table.
func scriptHistoryMedian(ctx context.Context, db *sql.DB, col, installationID, gatewayID, deviceID, since string) (any, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM temperature_snapshots WHERE installation_id = ? AND gateway_id = ? AND device_id = ? AND timestamp >= ? AND %s IS NOT NULL", col, col),
		installationID, gatewayID, deviceID, since)
	if err != nil {
		return nil, nil // No data in this period
	}
	defer rows.Close()
	var values []float64
	for rows.Next() {
		var v float64
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("median gibt es nur für Spalten mit Zahlen, nicht für %q", col)
		}
		values = append(values, v)
	}
	return medianOf(values), nil
}

func scriptFunctions() []scriptFunc {
	circuitFeature := func(args []any, i int, pattern string) (string, int, error) {
		c, err := argFloat(args, i, "circuit")
		if err != nil {
			return "", 0, err
		}
		return fmt.Sprintf(pattern, int(c)), int(c), nil
	}

	funcs := []scriptFunc{
		// --- Values ---
		{Name: "outsideTemp", Category: "Werte", Sig: "outsideTemp()", Desc: "Außentemperatur in °C.",
			Example: "outsideTemp() > 18",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				return rc.value("outside_temp", "value", "heating.sensors.temperature.outside")
			}},
		{Name: "dhwTemp", Category: "Werte", Sig: "dhwTemp()", Desc: "Aktuelle Warmwasser-Speichertemperatur in °C.",
			Example: "dhwTemp() < 45",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				return rc.value("dhw_temp", "value", "heating.dhw.sensors.temperature.dhwCylinder", "heating.dhw.sensors.temperature.hotWaterStorage")
			}},
		{Name: "dhwTarget", Category: "Werte", Sig: "dhwTarget()", Desc: "Eingestellte Warmwasser-Solltemperatur in °C.",
			Example: "dhwTarget() == 53",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				return rc.firstFeatureValue("heating.dhw.temperature.main")
			}},
		{Name: "supplyTemp", Category: "Werte", Sig: "supplyTemp(circuit)", Desc: "Vorlauftemperatur eines Heizkreises in °C (circuit 0 = erster Heizkreis).",
			Example: "supplyTemp(0)",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				name, c, err := circuitFeature(args, 0, "heating.circuits.%d.sensors.temperature.supply")
				if err != nil {
					return nil, err
				}
				return rc.value(fmt.Sprintf("heating_circuit_%d_supply_temp", c), "value", name)
			}},
		{Name: "returnTemp", Category: "Werte", Sig: "returnTemp()", Desc: "Rücklauftemperatur in °C.",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				return rc.value("return_temp", "value", "heating.sensors.temperature.return")
			}},
		{Name: "compressorActive", Category: "Werte", Sig: "compressorActive()", Desc: "true, wenn der Verdichter der Wärmepumpe läuft.",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				v, err := rc.value("compressor_active", "active", "heating.compressors.0")
				if n, ok := toFloat(v); ok {
					return n != 0, err // Snapshot stores 0/1
				}
				return v, err
			}},
		{Name: "heatingMode", Category: "Werte", Sig: "heatingMode(circuit)", Desc: "Betriebsart eines Heizkreises, z.B. \"heating\", \"standby\", \"cooling\".",
			Example: "heatingMode(0) == \"heating\"",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				name, _, err := circuitFeature(args, 0, "heating.circuits.%d.operating.modes.active")
				if err != nil {
					return nil, err
				}
				return rc.firstFeatureValue(name)
			}},
		{Name: "dhwMode", Category: "Werte", Sig: "dhwMode()", Desc: "Warmwasser-Betriebsart, z.B. \"efficient\", \"off\".",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				return rc.firstFeatureValue("heating.dhw.operating.modes.active")
			}},
		{Name: "feature", Category: "Werte", Sig: "feature(name)", Desc: "Wert (properties.value) eines beliebigen Viessmann-Features oder nil. Feature-Namen siehe Dashboard / /api/features.",
			Example: "feature(\"heating.circuits.0.heating.curve\") ?? 0",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				name, err := argStr(args, 0, "name")
				if err != nil {
					return nil, err
				}
				return rc.featureProp(name, "value")
			}},
		{Name: "featureProp", Category: "Werte", Sig: "featureProp(name, property)", Desc: "Beliebige Eigenschaft eines Features, z.B. slope der Heizkurve oder active des Verdichters.",
			Example: "featureProp(\"heating.circuits.0.heating.curve\", \"slope\")",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				name, err := argStr(args, 0, "name")
				if err != nil {
					return nil, err
				}
				prop, err := argStr(args, 1, "property")
				if err != nil {
					return nil, err
				}
				return rc.featureProp(name, prop)
			}},
		{Name: "history", Category: "Werte", Sig: "history(column, minutes, agg)",
			Desc: "Aggregat einer Spalte der Temperatur-Historie dieses Geräts über die letzten Minuten. agg: \"avg\", \"min\", \"max\", \"sum\", \"count\", \"last\", " +
				"\"median\" (mittlerer Wert, unempfindlich gegen einzelne Ausreißer), \"kwh\" (nur für ext:-Werte in W oder kW: Energie im Zeitraum; " +
				"jeder Wert gilt bis zum nächsten, höchstens 15 Minuten, der letzte bis jetzt). " +
				"Spalten wie outside_temp, dhw_temp, supply_temp, compressor_power (W), thermal_power (kW), compressor_active, volumetric_flow (l/h), " +
				"internal_pump_target/internal_pump_current (Pumpenleistung Soll/Ist in %), four_way_valve (Stellung des 4/3-Wege-Ventils als Text, " +
				"z.B. \"climateCircuitOne\" Heizen, \"domesticHotWater\" Warmwasser). Mit record aufgezeichnete Werte als \"ext:name\". Benötigt aktiviertes Temperatur-Logging.",
			Example: "history(\"outside_temp\", 120, \"avg\") > 18",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				col, err := argStr(args, 0, "column")
				if err != nil {
					return nil, err
				}
				minutes, err := argFloat(args, 1, "minutes")
				if err != nil {
					return nil, err
				}
				agg, err := argStr(args, 2, "agg")
				if err != nil {
					return nil, err
				}
				db, err := aiReadOnlyDB()
				if err != nil {
					return nil, err
				}
				since := rc.now.Add(-time.Duration(minutes) * time.Minute).UTC().Format(time.RFC3339)
				// Values recorded with record(name, …) of this house
				if name, ok := strings.CutPrefix(col, "ext:"); ok {
					return scriptExternalHistory(rc.ctx, db, rc.device.InstallationID, strings.TrimSpace(name), agg, since, rc.now)
				}
				if !scriptHistoryColumn.MatchString(col) || !columnExists("temperature_snapshots", col) {
					return nil, fmt.Errorf("unbekannte Spalte %q", col)
				}
				var query string
				switch agg {
				case "avg", "min", "max", "sum", "count":
					query = fmt.Sprintf("SELECT %s(%s) FROM temperature_snapshots WHERE installation_id = ? AND gateway_id = ? AND device_id = ? AND timestamp >= ?", strings.ToUpper(agg), col)
				case "last":
					query = fmt.Sprintf("SELECT %s FROM temperature_snapshots WHERE installation_id = ? AND gateway_id = ? AND device_id = ? AND timestamp >= ? AND %s IS NOT NULL ORDER BY timestamp DESC LIMIT 1", col, col)
				case "median":
					return scriptHistoryMedian(rc.ctx, db, col, rc.device.InstallationID, rc.device.GatewaySerial, rc.device.DeviceID, since)
				case "kwh":
					return nil, fmt.Errorf("kwh gibt es nur für mit record aufgezeichnete Werte (\"ext:name\") in W oder kW")
				default:
					return nil, fmt.Errorf("agg muss avg, min, max, sum, count, last oder median sein")
				}
				var v any
				err = db.QueryRowContext(rc.ctx, query, rc.device.InstallationID, rc.device.GatewaySerial, rc.device.DeviceID, since).Scan(&v)
				if err != nil {
					return nil, nil // No data in this period
				}
				if b, ok := v.([]byte); ok {
					return string(b), nil
				}
				return v, nil
			}},

		// --- Time ---
		{Name: "hour", Category: "Zeit", Sig: "hour()", Desc: "Aktuelle Stunde (0–23, lokale Zeit).", Example: "hour() >= 17",
			Impl: func(rc *scriptRun, args []any) (any, error) { return rc.now.Hour(), nil }},
		{Name: "minute", Category: "Zeit", Sig: "minute()", Desc: "Aktuelle Minute (0–59).",
			Impl: func(rc *scriptRun, args []any) (any, error) { return rc.now.Minute(), nil }},
		{Name: "weekday", Category: "Zeit", Sig: "weekday()", Desc: "Wochentag 1 = Montag … 7 = Sonntag.", Example: "weekday() >= 6 // Wochenende",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				wd := int(rc.now.Weekday())
				if wd == 0 {
					wd = 7
				}
				return wd, nil
			}},
		{Name: "timeBetween", Category: "Zeit", Sig: "timeBetween(from, to)", Desc: "true, wenn die aktuelle Uhrzeit im Bereich liegt (\"HH:MM\", inkl. Bereich über Mitternacht).",
			Example: "timeBetween(\"22:00\", \"06:00\")",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				parse := func(i int) (int, error) {
					s, err := argStr(args, i, "time")
					if err != nil {
						return 0, err
					}
					t, err := time.Parse("15:04", s)
					if err != nil {
						return 0, fmt.Errorf("Uhrzeit %q muss HH:MM sein", s)
					}
					return t.Hour()*60 + t.Minute(), nil
				}
				from, err := parse(0)
				if err != nil {
					return nil, err
				}
				to, err := parse(1)
				if err != nil {
					return nil, err
				}
				cur := rc.now.Hour()*60 + rc.now.Minute()
				if from <= to {
					return cur >= from && cur < to, nil
				}
				return cur >= from || cur < to, nil
			}},
		// Replaces the expr builtin date(), which fails with the Timezone option (expr v1.17.8 dereferences the location)
		{Name: "date", Category: "Zeit", Sig: "date(value[, layout[, timezone]])",
			Desc: "Zeitpunkt aus Text oder Unix-Zeitstempel (Sekunden oder Millisekunden), z.B. für Zeitstempel externer Daten. Erkennt " +
				"\"2026-10-26T12:00:00+01:00\" (RFC3339), \"2026-10-26 12:00:00\", \"2026-10-26\" und \"12:00:00\", sonst ein Go-Layout angeben. " +
				"Ohne Zeitzone gilt lokale Zeit. now() - date(...) ergibt eine Dauer. nil, wenn value nil ist.",
			Example: "now() - date(ts) < duration(\"15m\")",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				if len(args) == 0 {
					return nil, fmt.Errorf("Parameter value fehlt")
				}
				if args[0] == nil {
					return nil, nil
				}
				loc := time.Local
				if len(args) > 2 {
					name, err := argStr(args, 2, "timezone")
					if err != nil {
						return nil, err
					}
					if loc, err = time.LoadLocation(name); err != nil {
						return nil, fmt.Errorf("unbekannte Zeitzone %q", name)
					}
				}
				if n, ok := toFloat(args[0]); ok {
					if math.Abs(n) > 1e11 { // Milliseconds
						return time.UnixMilli(int64(n)).In(loc), nil
					}
					sec, frac := math.Modf(n)
					return time.Unix(int64(sec), int64(frac*1e9)).In(loc), nil
				}
				s, err := argStr(args, 0, "value")
				if err != nil {
					return nil, err
				}
				s = strings.TrimSpace(s)
				layouts := []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02", "15:04:05",
					time.RFC1123Z, time.RFC1123, time.RFC822Z, time.RFC822, time.RFC850}
				if len(args) > 1 {
					layout, err := argStr(args, 1, "layout")
					if err != nil {
						return nil, err
					}
					layouts = []string{layout}
				}
				for _, layout := range layouts {
					if t, err := time.ParseInLocation(layout, s, loc); err == nil {
						return t, nil
					}
				}
				return nil, fmt.Errorf("Zeitpunkt %q nicht erkannt, Layout angeben, z.B. date(text, \"02.01.2006 15:04\")", s)
			}},

		// --- State & output ---
		{Name: "get", Category: "Variablen & Ausgabe", Sig: "get(key[, default])", Desc: "Liest eine dauerhaft gespeicherte Variable dieses Skripts (bleibt zwischen Läufen erhalten).",
			Example: "get(\"mode\", \"normal\")",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				key, err := argStr(args, 0, "key")
				if err != nil {
					return nil, err
				}
				if v, ok := rc.state[key]; ok && v != nil {
					return v, nil
				}
				if len(args) > 1 {
					return args[1], nil
				}
				return nil, nil
			}},
		{Name: "set", Category: "Variablen & Ausgabe", Sig: "set(key, value)", Desc: "Speichert eine Variable dauerhaft (nicht im Testlauf). Gibt value zurück.",
			Example: "set(\"mode\", \"sommer\")",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				key, err := argStr(args, 0, "key")
				if err != nil {
					return nil, err
				}
				if len(args) < 2 {
					return nil, fmt.Errorf("Parameter value fehlt")
				}
				rc.state[key] = args[1]
				rc.stateSet[key] = true
				return args[1], nil
			}},
		{Name: "log", Category: "Variablen & Ausgabe", Sig: "log(values...)", Desc: "Schreibt eine Zeile in das Ausführungsprotokoll. Gibt true zurück.",
			Example: "log(\"Außen:\", outsideTemp())",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				parts := make([]string, len(args))
				for i, a := range args {
					parts[i] = fmt.Sprint(a)
				}
				rc.logs = append(rc.logs, strings.Join(parts, " "))
				return true, nil
			}},

		// --- Actions ---
		{Name: "setDhwTemperature", Category: "Aktionen", Action: true, Sig: "setDhwTemperature(celsius)", Desc: "Setzt die Warmwasser-Solltemperatur.",
			Example: "setDhwTemperature(50)",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				t, err := argFloat(args, 0, "celsius")
				if err != nil {
					return nil, err
				}
				cur, err := rc.firstFeatureValue("heating.dhw.temperature.main")
				if err != nil {
					return nil, err
				}
				return rc.action("setDhwTemperature", args, sameNumber(cur, t), dhwTemperatureSetHandler, map[string]any{"temperature": t})
			}},
		{Name: "setDhwTemperature2", Category: "Aktionen", Action: true, Sig: "setDhwTemperature2(celsius)", Desc: "Setzt die zweite Warmwasser-Solltemperatur (temp2).",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				t, err := argFloat(args, 0, "celsius")
				if err != nil {
					return nil, err
				}
				cur, err := rc.firstFeatureValue("heating.dhw.temperature.temp2")
				if err != nil {
					return nil, err
				}
				return rc.action("setDhwTemperature2", args, sameNumber(cur, t), dhwTemperature2SetHandler, map[string]any{"temperature": t})
			}},
		{Name: "setDhwHysteresis", Category: "Aktionen", Action: true, Sig: "setDhwHysteresis(type, kelvin)", Desc: "Setzt die Warmwasser-Hysterese, type \"on\" (Einschalten) oder \"off\" (Ausschalten).",
			Example: "setDhwHysteresis(\"on\", 5)",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				typ, err := argStr(args, 0, "type")
				if err != nil {
					return nil, err
				}
				v, err := argFloat(args, 1, "kelvin")
				if err != nil {
					return nil, err
				}
				prop := map[string]string{"on": "switchOnValue", "off": "switchOffValue"}[typ]
				if prop == "" {
					return nil, fmt.Errorf("type muss \"on\" oder \"off\" sein")
				}
				cur, err := rc.featureProp("heating.dhw.temperature.hysteresis", prop)
				if err != nil {
					return nil, err
				}
				return rc.action("setDhwHysteresis", args, sameNumber(cur, v), dhwHysteresisSetHandler, map[string]any{"type": typ, "value": v})
			}},
		{Name: "setDhwMode", Category: "Aktionen", Action: true, Sig: "setDhwMode(mode)", Desc: "Setzt die Warmwasser-Betriebsart (Werte je nach Gerät, siehe dhwMode()).",
			Example: "setDhwMode(\"efficient\")",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				mode, err := argStr(args, 0, "mode")
				if err != nil {
					return nil, err
				}
				cur, err := rc.firstFeatureValue("heating.dhw.operating.modes.active")
				if err != nil {
					return nil, err
				}
				return rc.action("setDhwMode", args, cur == mode, dhwModeSetHandler, map[string]any{"mode": mode})
			}},
		{Name: "startDhwOneTimeCharge", Category: "Aktionen", Action: true, Sig: "startDhwOneTimeCharge()", Desc: "Startet eine einmalige Warmwasserbereitung (übersprungen, wenn sie bereits läuft).",
			Example: "hour() == 17 && minute() == 0 ? startDhwOneTimeCharge() : false",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				active, err := rc.featureProp("heating.dhw.oneTimeCharge", "active")
				if err != nil {
					return nil, err
				}
				return rc.action("startDhwOneTimeCharge", args, active == true, dhwOneTimeChargeHandler, map[string]any{})
			}},
		{Name: "setHeatingCurve", Category: "Aktionen", Action: true, Sig: "setHeatingCurve(circuit, slope, shift)", Desc: "Setzt die Heizkurve: Neigung 0.2–3.5, Niveau -13 bis 40.",
			Example: "setHeatingCurve(0, 0.6, 2)",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				name, circuit, err := circuitFeature(args, 0, "heating.circuits.%d.heating.curve")
				if err != nil {
					return nil, err
				}
				slope, err := argFloat(args, 1, "slope")
				if err != nil {
					return nil, err
				}
				shift, err := argFloat(args, 2, "shift")
				if err != nil {
					return nil, err
				}
				curSlope, err := rc.featureProp(name, "slope")
				if err != nil {
					return nil, err
				}
				curShift, _ := rc.featureProp(name, "shift")
				return rc.action("setHeatingCurve", args, sameNumber(curSlope, slope) && sameNumber(curShift, shift), heatingCurveSetHandler,
					map[string]any{"circuit": circuit, "slope": slope, "shift": int(shift)})
			}},
		{Name: "setHeatingMode", Category: "Aktionen", Action: true, Sig: "setHeatingMode(circuit, mode)", Desc: "Setzt die Betriebsart eines Heizkreises: \"heating\", \"standby\", \"cooling\", \"heatingCooling\".",
			Example: "setHeatingMode(0, \"standby\")",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				name, circuit, err := circuitFeature(args, 0, "heating.circuits.%d.operating.modes.active")
				if err != nil {
					return nil, err
				}
				mode, err := argStr(args, 1, "mode")
				if err != nil {
					return nil, err
				}
				cur, err := rc.firstFeatureValue(name)
				if err != nil {
					return nil, err
				}
				return rc.action("setHeatingMode", args, cur == mode, heatingModeSetHandler, map[string]any{"circuit": circuit, "mode": mode})
			}},
		{Name: "setSupplyTempMax", Category: "Aktionen", Action: true, Sig: "setSupplyTempMax(circuit, celsius)", Desc: "Setzt die maximale Vorlauftemperatur eines Heizkreises.",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				name, circuit, err := circuitFeature(args, 0, "heating.circuits.%d.temperature.levels")
				if err != nil {
					return nil, err
				}
				t, err := argFloat(args, 1, "celsius")
				if err != nil {
					return nil, err
				}
				cur, err := rc.featureProp(name, "max")
				if err != nil {
					return nil, err
				}
				return rc.action("setSupplyTempMax", args, sameNumber(cur, t), supplyTempMaxSetHandler, map[string]any{"circuit": circuit, "temperature": int(t)})
			}},
		{Name: "setRoomTemperature", Category: "Aktionen", Action: true, Sig: "setRoomTemperature(circuit, program, celsius)", Desc: "Setzt die Raum-Solltemperatur eines Programms: \"normal\", \"comfort\", \"reduced\".",
			Example: "setRoomTemperature(0, \"normal\", 21)",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				c, err := argFloat(args, 0, "circuit")
				if err != nil {
					return nil, err
				}
				program, err := argStr(args, 1, "program")
				if err != nil {
					return nil, err
				}
				t, err := argFloat(args, 2, "celsius")
				if err != nil {
					return nil, err
				}
				// Many devices expose e.g. "normalHeating" instead of "normal" (like the dashboard does)
				var cur any
				resolved := program
				for _, cand := range []string{program, program + "Heating"} {
					f, err := rc.findFeature(fmt.Sprintf("heating.circuits.%d.operating.programs.%s", int(c), cand))
					if err != nil {
						return nil, err
					}
					if f != nil {
						resolved = cand
						if p, ok := f.Properties["temperature"].(map[string]any); ok {
							cur = p["value"]
						}
						break
					}
				}
				return rc.action("setRoomTemperature", args, sameNumber(cur, t), roomTempSetHandler,
					map[string]any{"circuit": int(c), "program": resolved, "temperature": int(t)})
			}},
		{Name: "setNoiseReductionMode", Category: "Aktionen", Action: true, Sig: "setNoiseReductionMode(mode)",
			Desc: "Setzt die Geräuschreduzierung: \"notReduced\", \"slightlyReduced\", \"maxReduced\". Viele Wärmepumpen bieten das über die " +
				"Viessmann-API nicht an; dann bricht das Skript mit einer Fehlermeldung ab, ohne die API aufzurufen.",
			Example: "setNoiseReductionMode(timeBetween(\"22:00\", \"06:00\") ? \"maxReduced\" : \"notReduced\")",
			Impl: func(rc *scriptRun, args []any) (any, error) {
				mode, err := argStr(args, 0, "mode")
				if err != nil {
					return nil, err
				}
				f, err := rc.findFeature(noiseReductionFeature)
				if err != nil {
					return nil, err
				}
				if !f.canExecute("setMode") {
					return nil, fmt.Errorf("%s", noiseReductionUnavailable)
				}
				cur, err := rc.featureProp(noiseReductionFeature, "value")
				if err != nil {
					return nil, err
				}
				return rc.action("setNoiseReductionMode", args, cur == mode, noiseReductionModeSetHandler, map[string]any{"mode": mode})
			}},
	}
	funcs = append(funcs, scriptWeatherFunctions()...)
	funcs = append(funcs, scriptRecordFunctions()...)
	funcs = append(funcs, scriptRoomFunctions()...)
	funcs = append(funcs, scriptExternalFunctions()...)
	return append(funcs, scriptWarningFunctions()...)
}

// scriptCompileOptions builds the expr options; rc is nil for syntax checks only
func scriptCompileOptions(rc *scriptRun) []expr.Option {
	opts := []expr.Option{expr.Env(map[string]any{}), expr.Timezone(time.Local.String())}
	for _, f := range scriptFunctions() {
		f := f
		opts = append(opts, expr.Function(f.Name, func(params ...any) (any, error) {
			if rc == nil {
				return nil, fmt.Errorf("nicht ausführbar")
			}
			if err := rc.ctx.Err(); err != nil {
				return nil, err
			}
			defer rc.publish(f.Name == "set")
			return f.Impl(rc, params)
		}))
	}
	return opts
}

// validateScript checks the syntax of a script
func validateScript(code string) error {
	_, err := expr.Compile(code, scriptCompileOptions(nil)...)
	return err
}

// Scripts with a run that has not ended yet, also one given up at the time limit while a function
// still waits: such a script does not start again before, so it hangs once and not once a minute
var (
	scriptActiveRuns   = map[string]bool{}
	scriptActiveRunsMu sync.Mutex
)

// runScript executes a script for its device. In a dry run no actions are executed and no state is stored.
func runScript(ctx context.Context, scriptID string, device scriptDevice, code string, dryRun bool) *scriptRunResult {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, scriptRunTimeout)
	defer cancel()

	rc := &scriptRun{
		ctx: ctx, scriptID: scriptID, device: device, dryRun: dryRun, now: time.Now(),
		state: map[string]any{}, stateSet: map[string]bool{},
	}
	if scriptID != "" && !dryRun {
		scriptActiveRunsMu.Lock()
		busy := scriptActiveRuns[scriptID]
		if !busy {
			scriptActiveRuns[scriptID] = true
		}
		scriptActiveRunsMu.Unlock()
		if busy {
			return &scriptRunResult{Status: "error", Error: "Der vorige Lauf dieses Skripts ist noch nicht beendet, dieser Lauf wurde übersprungen",
				Logs: []string{}, Actions: []scriptAction{}, Duration: "0s"}
		}
		rc.finished = func() {
			scriptActiveRunsMu.Lock()
			delete(scriptActiveRuns, scriptID)
			scriptActiveRunsMu.Unlock()
		}
	}
	if scriptID != "" {
		rc.state = scriptLoadState(scriptID)
	}
	res := rc.run(code)
	res.Duration = time.Since(start).Round(time.Millisecond).String()
	return res
}

// scriptStopped is the error of a run that ran out of time or was ended (shutdown, request gone)
func scriptStopped(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("Zeitlimit von %d Sekunden überschritten, Lauf abgebrochen", int(scriptRunTimeout.Seconds()))
	}
	return errors.New("Lauf abgebrochen")
}

func (rc *scriptRun) run(code string) *scriptRunResult {
	dryRun := rc.dryRun
	scriptID := rc.scriptID
	res := &scriptRunResult{DryRun: dryRun}

	// The script runs in a goroutine of its own: expr does not know the context, and a function may
	// wait for a lock or the cloud. When the time is up, the run ends with what it has done so far;
	// the goroutine stops at the next function call.
	type outcome struct {
		result any
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		var o outcome
		defer func() {
			if p := recover(); p != nil {
				o = outcome{err: fmt.Errorf("interner Fehler: %v", p)}
			}
			if rc.finished != nil {
				rc.finished()
			}
			done <- o
		}()
		program, err := expr.Compile(code, scriptCompileOptions(rc)...)
		if err == nil {
			o.result, err = expr.Run(program, map[string]any{})
		}
		o.err = err
	}()

	var err error
	var logs []string
	var actions []scriptAction
	var state map[string]any
	select {
	case o := <-done:
		res.Result, err = o.result, o.err
		if err != nil && rc.ctx.Err() != nil {
			err = scriptStopped(rc.ctx)
		}
		logs, actions = rc.logs, rc.actions
		if len(rc.stateSet) > 0 {
			state = map[string]any{}
			for k := range rc.stateSet {
				state[k] = rc.state[k]
			}
		}
	case <-rc.ctx.Done():
		err = scriptStopped(rc.ctx)
		rc.mu.Lock()
		logs = append([]string(nil), rc.doneLogs...)
		actions = append([]scriptAction(nil), rc.doneActions...)
		state = rc.doneState
		rc.mu.Unlock()
	}
	if err != nil {
		res.Status = "error"
		res.Error = scriptErrorText(err)
	} else {
		res.Status = "ok"
	}

	if state != nil {
		res.State = state
		if !dryRun && scriptID != "" {
			scriptSaveState(scriptID, res.State)
		}
	}
	res.Logs = logs
	res.Actions = actions
	if res.Logs == nil {
		res.Logs = []string{}
	}
	if res.Actions == nil {
		res.Actions = []scriptAction{}
	}
	return res
}

var scriptHTMLError = regexp.MustCompile(`(?s)<!DOCTYPE.*|<html.*`)

// scriptErrorText shortens errors, e.g. Viessmann error pages returned as HTML
// expr refuses variables named like its built-in functions (all, values, keys …)
var scriptBuiltinRedeclared = regexp.MustCompile(`cannot redeclare builtin (\w+)`)

func scriptErrorText(err error) string {
	msg := scriptHTMLError.ReplaceAllString(err.Error(), "[HTML-Fehlerseite der Viessmann-Cloud]")
	msg = scriptBuiltinRedeclared.ReplaceAllString(msg, "$1 ist eine eingebaute Funktion und kann kein Variablenname sein, bitte umbenennen")
	return truncateString(msg, 600)
}
