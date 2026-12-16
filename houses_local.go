package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Houses without Viessmann devices ("lokale Häuser"). They are created in the settings and filled by scripts:
// setExternalRoom(name, temperature, …) adds rooms, record(name, value, unit) measurements such as PV power.
// A script belongs to such a house instead of a heating device. The IDs start with "haus-", Viessmann
// installation IDs are numbers.
//
// External rooms can also belong to a Viessmann house, e.g. rooms with Homematic thermostats next to
// the ViCare room control (#313). They appear on the rooms page and in the overview, marked as external.

const (
	localHousePrefix          = "haus-"
	localHouseMaxName         = 60
	externalRoomsMax          = 50                 // Rooms per house
	externalRoomMaxAge        = 7 * 24 * time.Hour // Rooms no script updated for this long disappear
	externalRoomStaleAge      = 30 * time.Minute   // Shown as outdated after this
	externalRoomMaxValves     = 24
	externalRoomMaxCircuit    = 20
	externalRoomMaxHysteresis = 3.0 // K
	// Temperature history of a room in external_values. The colon is not allowed in record() names,
	// so a script cannot write into a room's history by accident.
	externalRoomHistoryPrefix = "Raum: "
	// History of the setpoint: "Raum: name (Soll)". Room names have no brackets, so it is no room of its own.
	externalRoomSetpointSuffix = " (Soll)"
)

// LocalHouse is a house without Viessmann devices
type LocalHouse struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Location  string `json:"location"`
	CreatedAt string `json:"createdAt"`
	Scripts   int    `json:"scripts"`
}

var localHouseIDPattern = regexp.MustCompile(`^haus-[0-9a-f]{8}$`)

func localHousesTableSQL() string {
	return `
	CREATE TABLE IF NOT EXISTS local_houses (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		location TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS external_rooms (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		house_id TEXT NOT NULL,
		name TEXT NOT NULL,
		temperature REAL,
		humidity REAL,
		setpoint REAL,
		window_open INTEGER,
		updated_at TEXT NOT NULL, -- RFC 3339, UTC
		circuit TEXT,             -- heating circuit, e.g. "FBH" (#313)
		valves TEXT,              -- valve openings in %, JSON list
		hysteresis REAL,          -- switching difference of the thermostat in K; default 0.3 on the page
		UNIQUE (house_id, name)
	);
	`
}

var (
	externalRoomColumnsMu sync.Mutex
	externalRoomColumnsDB *sql.DB // Database whose external_rooms already has all columns
)

// ensureExternalRoomColumns adds the columns of later versions to an external_rooms table of v0.3.0
func ensureExternalRoomColumns() error {
	externalRoomColumnsMu.Lock()
	defer externalRoomColumnsMu.Unlock()
	if externalRoomColumnsDB == eventDB {
		return nil
	}
	for _, col := range [][2]string{{"circuit", "TEXT"}, {"valves", "TEXT"}, {"hysteresis", "REAL"}} {
		if columnExists("external_rooms", col[0]) {
			continue
		}
		if _, err := eventDB.Exec(`ALTER TABLE external_rooms ADD COLUMN ` + col[0] + ` ` + col[1]); err != nil {
			return err
		}
	}
	externalRoomColumnsDB = eventDB
	return nil
}

// dewPoint after Magnus, in °C
func dewPoint(temperature, humidity float64) float64 {
	const a, b = 17.62, 243.12
	gamma := math.Log(humidity/100) + a*temperature/(b+temperature)
	return math.Round(b*gamma/(a-gamma)*10) / 10
}

// recordRoomHistory stores the temperature of a room as "Raum: name" and its setpoint as "Raum: name (Soll)",
// each at most once per sample interval of the data recording (and not at all while it is off).
// temperature and setpoint are float64 or nil (no value, nothing stored).
func recordRoomHistory(houseID, name string, temperature, setpoint any, now time.Time) error {
	settings, err := GetTemperatureLogSettings()
	if err != nil || !settings.Enabled {
		return nil
	}
	gap := time.Duration(settings.SampleInterval)*time.Minute - 30*time.Second
	for _, s := range []struct {
		key   string
		value any
	}{
		{externalRoomHistoryPrefix + name, temperature},
		{externalRoomHistoryPrefix + name + externalRoomSetpointSuffix, setpoint},
	} {
		value, ok := s.value.(float64)
		if !ok {
			continue
		}
		var last sql.NullString
		eventDB.QueryRow(`SELECT MAX(timestamp) FROM external_values WHERE house_id = ? AND name = ?`, houseID, s.key).Scan(&last)
		if t, err := time.Parse(time.RFC3339, last.String); err == nil && now.Sub(t) < gap {
			continue
		}
		if err := saveExternalValueUnlimited(eventDB, houseID, s.key, "°C", value, now); err != nil {
			return err
		}
	}
	return nil
}

// scriptTablesIfDatabase opens the database only if it exists already: the navigation and the rooms
// page call this on every page load, they must not create a database just to find nothing
func scriptTablesIfDatabase() bool {
	dbMutex.RLock()
	open := dbInitialized && eventDB != nil
	dbMutex.RUnlock()
	if !open {
		path, err := aiDatabasePath()
		if err != nil {
			return false
		}
		if _, err := os.Stat(path); err != nil {
			return false
		}
	}
	return scriptsEnsureTables() == nil
}

func listLocalHouses() []LocalHouse {
	houses := []LocalHouse{}
	if !scriptTablesIfDatabase() {
		return houses
	}
	rows, err := eventDB.Query(`SELECT h.id, h.name, h.location, h.created_at,
		(SELECT COUNT(*) FROM scripts s WHERE s.installation_id = h.id) FROM local_houses h ORDER BY h.name, h.id`)
	if err != nil {
		return houses
	}
	defer rows.Close()
	for rows.Next() {
		var h LocalHouse
		if rows.Scan(&h.ID, &h.Name, &h.Location, &h.CreatedAt, &h.Scripts) == nil {
			houses = append(houses, h)
		}
	}
	return houses
}

func getLocalHouse(id string) *LocalHouse {
	if !localHouseIDPattern.MatchString(id) || !scriptTablesIfDatabase() {
		return nil
	}
	var h LocalHouse
	err := eventDB.QueryRow(`SELECT id, name, location, created_at FROM local_houses WHERE id = ?`, id).
		Scan(&h.ID, &h.Name, &h.Location, &h.CreatedAt)
	if err != nil {
		return nil
	}
	return &h
}

func isLocalHouse(id string) bool {
	return strings.HasPrefix(id, localHousePrefix) && getLocalHouse(id) != nil
}

// localStructureHouse is a house without Viessmann devices for the navigation: only the rooms page
func localStructureHouse(h LocalHouse) StructureHouse {
	return StructureHouse{
		InstallationID: h.ID,
		Name:           h.Name,
		Location:       h.Location,
		Local:          true,
		Areas:          []StructureArea{{Kind: "rooms", Devices: []StructureDevice{}}},
		Gateways:       []StructureGateway{},
		Other:          []StructureDevice{},
		Absent:         []string{"heating", "ventilation", "energy"},
	}
}

// addExternalRoomsArea shows the rooms page for a Viessmann house that only has external rooms
func addExternalRoomsArea(house *StructureHouse, hasExternalRooms bool) {
	if !hasExternalRooms {
		return
	}
	for _, area := range house.Areas {
		if area.Kind == "rooms" {
			return
		}
	}
	house.Areas = append(house.Areas, StructureArea{Kind: "rooms", Devices: []StructureDevice{}})
	absent := house.Absent[:0]
	for _, kind := range house.Absent {
		if kind != "rooms" {
			absent = append(absent, kind)
		}
	}
	house.Absent = absent
}

// housesWithExternalRooms returns the houses that have current external rooms
func housesWithExternalRooms() map[string]bool {
	out := map[string]bool{}
	if !scriptTablesIfDatabase() {
		return out
	}
	since := time.Now().Add(-externalRoomMaxAge).UTC().Format(time.RFC3339)
	rows, err := eventDB.Query(`SELECT DISTINCT house_id FROM external_rooms WHERE updated_at >= ?`, since)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out[id] = true
		}
	}
	return out
}

// externalRooms returns the current external rooms of a house as rooms of the rooms API. They get
// negative IDs, so they never collide with the room numbers of the ViCare room control.
func externalRooms(houseID string) []Room {
	rooms := []Room{}
	if !scriptTablesIfDatabase() {
		return rooms
	}
	since := time.Now().Add(-externalRoomMaxAge).UTC().Format(time.RFC3339)
	rows, err := eventDB.Query(`SELECT id, name, temperature, humidity, setpoint, window_open, updated_at, circuit, valves, hysteresis
		FROM external_rooms WHERE house_id = ? AND updated_at >= ? ORDER BY name`, houseID, since)
	if err != nil {
		return rooms
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var name, updated string
		var temperature, humidity, setpoint sql.NullFloat64
		var window sql.NullInt64
		var circuit, valves sql.NullString
		var hysteresis sql.NullFloat64
		if rows.Scan(&id, &name, &temperature, &humidity, &setpoint, &window, &updated, &circuit, &valves, &hysteresis) != nil {
			continue
		}
		room := Room{RoomID: -id, RoomName: name, InstallationID: houseID, External: true, UpdatedAt: updated,
			WindowOpen: window.Valid && window.Int64 == 1, Circuit: circuit.String}
		if valves.Valid {
			json.Unmarshal([]byte(valves.String), &room.Valves)
		}
		if hysteresis.Valid {
			v := hysteresis.Float64
			room.Hysteresis = &v
		}
		if temperature.Valid && humidity.Valid && humidity.Float64 > 0 && humidity.Float64 <= 100 {
			v := dewPoint(temperature.Float64, humidity.Float64)
			room.DewPoint = &v
		}
		if t, err := time.Parse(time.RFC3339, updated); err == nil && time.Since(t) > externalRoomStaleAge {
			room.Stale = true
		}
		if temperature.Valid {
			v := temperature.Float64
			room.Temperature, room.TemperatureStatus = &v, "connected"
		}
		if humidity.Valid {
			v := humidity.Float64
			room.Humidity, room.HumidityStatus = &v, "connected"
		}
		if setpoint.Valid {
			v := setpoint.Float64
			room.HeatingSetpoint = &v
		}
		rooms = append(rooms, room)
	}
	return rooms
}

// optionalNumber reads an optional number argument: nil, missing or text that is no number
// ("unavailable" in Home Assistant) give nil
func optionalNumber(args []any, i int) (any, error) {
	if len(args) <= i || args[i] == nil {
		return nil, nil
	}
	if s, ok := args[i].(string); ok {
		if f, ok := externalNumber(s); ok {
			return f, nil
		}
		return nil, nil
	}
	f, ok := externalNumber(args[i])
	if !ok {
		return nil, fmt.Errorf("Parameter %d muss eine Zahl sein, nicht %v", i+1, args[i])
	}
	return f, nil
}

// windowState reads open/closed: true/false, "on"/"off" (Home Assistant), "open"/"closed"
func windowState(v any) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "on", "open", "true", "offen", "1":
			return 1, nil
		case "off", "closed", "false", "zu", "geschlossen", "0":
			return 0, nil
		}
		return nil, nil
	}
	return nil, fmt.Errorf("windowOpen muss true oder false sein, nicht %v", v)
}

// setExternalRoom(name, temperature[, humidity[, setpoint[, windowOpen]]])
func (rc *scriptRun) setExternalRoom(args []any) (any, error) {
	name, err := argStr(args, 0, "name")
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if !externalNamePattern.MatchString(name) {
		return nil, fmt.Errorf("name: 1 bis 40 Zeichen aus Buchstaben, Ziffern, Leerzeichen, _ . -")
	}
	values := make([]any, 3)
	for i := range values {
		if values[i], err = optionalNumber(args, i+1); err != nil {
			return nil, err
		}
	}
	var window any
	if len(args) > 4 {
		if window, err = windowState(args[4]); err != nil {
			return nil, err
		}
	}
	opts, err := parseExternalRoomOptions(args)
	if err != nil {
		return nil, err
	}
	if values[0] == nil && values[1] == nil && values[2] == nil {
		rc.logs = append(rc.logs, fmt.Sprintf("setExternalRoom(%q): keine Werte, Raum nicht aktualisiert", name))
		return false, nil
	}
	if rc.dryRun {
		rc.logs = append(rc.logs, fmt.Sprintf("Testlauf: würde Raum %s setzen: %v °C, %v %%, Soll %v", name, values[0], values[1], values[2]))
		return true, nil
	}
	if err := scriptsEnsureTables(); err != nil {
		return nil, err
	}
	house := rc.device.InstallationID
	now := rc.now.UTC()
	if err := recordRoomHistory(house, name, values[0], values[2], now); err != nil {
		return nil, err
	}
	dbMutex.Lock()
	defer dbMutex.Unlock()
	// Rooms that no script updates any more go after a week
	eventDB.Exec(`DELETE FROM external_rooms WHERE house_id = ? AND updated_at < ?`, house, now.Add(-externalRoomMaxAge).Format(time.RFC3339))
	var known, count int
	eventDB.QueryRow(`SELECT COUNT(*) FROM external_rooms WHERE house_id = ? AND name = ?`, house, name).Scan(&known)
	if known == 0 {
		eventDB.QueryRow(`SELECT COUNT(*) FROM external_rooms WHERE house_id = ?`, house).Scan(&count)
		if count >= externalRoomsMax {
			return nil, fmt.Errorf("höchstens %d Räume pro Haus", externalRoomsMax)
		}
	}
	_, err = eventDB.Exec(`INSERT INTO external_rooms (house_id, name, temperature, humidity, setpoint, window_open, updated_at, circuit, valves, hysteresis)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(house_id, name) DO UPDATE SET temperature = excluded.temperature, humidity = excluded.humidity,
			setpoint = excluded.setpoint, window_open = excluded.window_open, updated_at = excluded.updated_at,
			circuit = excluded.circuit, valves = excluded.valves, hysteresis = excluded.hysteresis`,
		house, name, values[0], values[1], values[2], window, now.Format(time.RFC3339), opts.Circuit, opts.Valves, opts.Hysteresis)
	if err != nil {
		return nil, err
	}
	return true, nil
}

// externalRoomOptions are the values of the 6th parameter of setExternalRoom, NULL-able for the database
type externalRoomOptions struct {
	Circuit    any // Text
	Valves     any // JSON list of numbers
	Hysteresis any // K
}

// parseExternalRoomOptions reads {"circuit": "FBH", "valves": [35, 40], "hysteresis": 0.4}
func parseExternalRoomOptions(args []any) (externalRoomOptions, error) {
	var out externalRoomOptions
	if len(args) < 6 || args[5] == nil {
		return out, nil
	}
	opts, ok := args[5].(map[string]any)
	if !ok {
		return out, fmt.Errorf(`Parameter 6 muss eine Map sein, z.B. {"circuit": "FBH", "valves": [35, 40], "hysteresis": 0.4}`)
	}
	for key := range opts {
		if key != "circuit" && key != "valves" && key != "hysteresis" {
			return out, fmt.Errorf("unbekannte Angabe %q, möglich sind circuit, valves und hysteresis", key)
		}
	}
	if c, ok := opts["circuit"]; ok && c != nil {
		text := strings.TrimSpace(fmt.Sprint(c))
		if len([]rune(text)) > externalRoomMaxCircuit {
			return out, fmt.Errorf("circuit ist zu lang (max. %d Zeichen)", externalRoomMaxCircuit)
		}
		if text != "" {
			out.Circuit = text
		}
	}
	if h, ok := opts["hysteresis"]; ok && h != nil {
		f, ok := externalNumber(h)
		if !ok || f < 0 || f > externalRoomMaxHysteresis {
			return out, fmt.Errorf("hysteresis: Schaltdifferenz in K von 0 bis %v, nicht %v", externalRoomMaxHysteresis, h)
		}
		out.Hysteresis = math.Round(f*100) / 100
	}
	raw, ok := opts["valves"]
	if !ok || raw == nil {
		return out, nil
	}
	list, isList := raw.([]any)
	if !isList {
		list = []any{raw}
	}
	if len(list) > externalRoomMaxValves {
		return out, fmt.Errorf("höchstens %d Ventile pro Raum", externalRoomMaxValves)
	}
	open := []float64{}
	for _, v := range list {
		if v == nil {
			continue
		}
		f, ok := externalNumber(v)
		if !ok {
			if _, text := v.(string); text {
				continue // "unavailable"
			}
			return out, fmt.Errorf("valves: Zahlen von 0 bis 100 (%%), nicht %v", v)
		}
		if f < 0 || f > 100 {
			return out, fmt.Errorf("valves: Zahlen von 0 bis 100 (%%), nicht %v", f)
		}
		open = append(open, math.Round(f*10)/10)
	}
	if len(open) > 0 {
		data, _ := json.Marshal(open)
		out.Valves = string(data)
	}
	return out, nil
}

func scriptRoomFunctions() []scriptFunc {
	return []scriptFunc{
		{Name: "setExternalRoom", Category: "Externe Daten", Sig: "setExternalRoom(name, temperature[, humidity[, setpoint[, windowOpen[, options]]]])",
			Desc: "Zeigt einen Raum aus einem anderen System (z.B. Homematic über Home Assistant) auf der Räume-Seite und in der Übersicht " +
				"dieses Hauses an, nur zum Ansehen, mit Abweichung vom Soll und Taupunkt. Ein erneuter Aufruf mit demselben Namen aktualisiert den Raum. " +
				"Werte dürfen nil oder Text sein; \"unavailable\" zählt als kein Wert. windowOpen: true/false oder \"on\"/\"off\". " +
				"options: {\"circuit\": \"FBH\", \"valves\": [35, 40], \"hysteresis\": 0.4} = Heizkreis, Ventilöffnungen in % (bis 24 je Raum) " +
				"und Schaltdifferenz des Thermostats in K (ohne Angabe 0,3): Liegt der Raum weiter unter dem Soll, erscheint die Abweichung " +
				"in Bernstein und der Raum zählt als „unter Soll“. " +
				"Bei eingeschalteter Datenaufzeichnung werden Temperatur und Sollwert je Aufzeichnungstakt als Verlauf \"Raum: name\" und " +
				"\"Raum: name (Soll)\" gespeichert (Kurve auf der Raumkarte mit dem Soll, Verlauf der Heizungsseite unter „Räume extern“, " +
				"history(\"ext:Raum: name\", …)); unter „Messwerte“ in der Übersicht erscheinen sie nicht. " +
				"Nach 30 Minuten ohne Aktualisierung gilt der Raum als veraltet, nach 7 Tagen verschwindet er. Nicht im Testlauf.",
			Example: "setExternalRoom(\"Wohnzimmer\", 21.4, 48, 21, false, {\"circuit\": \"FBH\", \"valves\": [35, 40]})",
			Impl:    func(rc *scriptRun, args []any) (any, error) { return rc.setExternalRoom(args) }},
	}
}

// --- HTTP ---

// localHousesHandler handles GET /api/local-houses
func localHousesHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"success": true, "houses": listLocalHouses()})
}

// localHouseSaveHandler handles POST /api/local-houses/save {id?, name, location?}: creates or renames a house
func localHouseSaveHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Location string `json:"location"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, map[string]any{"success": false, "error": "Ungültige Anfrage"})
		return
	}
	req.Name, req.Location = strings.TrimSpace(req.Name), strings.TrimSpace(req.Location)
	switch {
	case req.Name == "":
		writeJSON(w, map[string]any{"success": false, "error": "Name fehlt"})
		return
	case len([]rune(req.Name)) > localHouseMaxName || len([]rune(req.Location)) > localHouseMaxName:
		writeJSON(w, map[string]any{"success": false, "error": fmt.Sprintf("Name und Ort höchstens %d Zeichen", localHouseMaxName)})
		return
	}
	if err := scriptsEnsureTables(); err != nil {
		writeJSON(w, map[string]any{"success": false, "error": err.Error()})
		return
	}
	var err error
	if req.ID == "" {
		req.ID = localHousePrefix + randomHex(4)
		_, err = eventDB.Exec(`INSERT INTO local_houses (id, name, location, created_at) VALUES (?, ?, ?, ?)`,
			req.ID, req.Name, req.Location, time.Now().UTC().Format(time.RFC3339))
	} else if getLocalHouse(req.ID) == nil {
		writeJSON(w, map[string]any{"success": false, "error": "Haus nicht gefunden"})
		return
	} else {
		_, err = eventDB.Exec(`UPDATE local_houses SET name = ?, location = ? WHERE id = ?`, req.Name, req.Location, req.ID)
	}
	if err != nil {
		writeJSON(w, map[string]any{"success": false, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"success": true, "house": getLocalHouse(req.ID)})
}

// localHouseDeleteHandler handles POST /api/local-houses/delete {id}. Its scripts have to go first,
// its rooms and recorded values go with the house.
func localHouseDeleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || getLocalHouse(req.ID) == nil {
		writeJSON(w, map[string]any{"success": false, "error": "Haus nicht gefunden"})
		return
	}
	var scripts int
	eventDB.QueryRow(`SELECT COUNT(*) FROM scripts WHERE installation_id = ?`, req.ID).Scan(&scripts)
	if scripts > 0 {
		writeJSON(w, map[string]any{"success": false, "error": fmt.Sprintf("Zu diesem Haus gehören noch %d Skripte. Erst die Skripte löschen.", scripts)})
		return
	}
	dbMutex.Lock()
	defer dbMutex.Unlock()
	for _, q := range []string{`DELETE FROM external_rooms WHERE house_id = ?`, `DELETE FROM external_values WHERE house_id = ?`,
		`DELETE FROM local_houses WHERE id = ?`} {
		if _, err := eventDB.Exec(q, req.ID); err != nil {
			writeJSON(w, map[string]any{"success": false, "error": err.Error()})
			return
		}
	}
	writeJSON(w, map[string]any{"success": true})
}

// localHouseScriptTargets are the houses without Viessmann devices as targets in the script editor
func localHouseScriptTargets() []scriptDeviceOption {
	out := []scriptDeviceOption{}
	for _, h := range listLocalHouses() {
		out = append(out, scriptDeviceOption{scriptDevice: scriptDevice{InstallationID: h.ID}, InstallationName: h.Name, Local: true})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].InstallationName < out[j].InstallationName })
	return out
}
