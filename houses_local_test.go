package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A house without Viessmann devices: created in the settings, rooms and values come from its scripts
func TestLocalHouseWithExternalRooms(t *testing.T) {
	withTestEventDB(t)

	w := httptest.NewRecorder()
	localHouseSaveHandler(w, httptest.NewRequest("POST", "/api/local-houses/save", strings.NewReader(`{"name":" MarktSchwaben "}`)))
	var saved struct {
		Success bool        `json:"success"`
		House   *LocalHouse `json:"house"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil || !saved.Success || saved.House == nil {
		t.Fatalf("save: %s", w.Body.String())
	}
	id := saved.House.ID
	if !localHouseIDPattern.MatchString(id) || saved.House.Name != "MarktSchwaben" || !isLocalHouse(id) {
		t.Fatalf("house = %+v", saved.House)
	}
	if isLocalHouse("2504195") || isLocalHouse("haus-00000000") {
		t.Error("unknown IDs count as local houses")
	}

	// A script belongs to the house, not to a device
	s := &Script{Name: "HA", Schedule: "*/5 * * * *", scriptDevice: scriptDevice{InstallationID: id, DeviceID: "0"}, Code: `true`}
	if err := validateScriptDefinition(s); err != nil || s.AccountID != "" || s.GatewaySerial != "" || s.DeviceID != "" {
		t.Fatalf("validate: %v %+v", err, s)
	}
	if err := validateScriptDefinition(&Script{Name: "x", Schedule: "* * * * *", scriptDevice: scriptDevice{InstallationID: "haus-00000000"}, Code: "true"}); err == nil {
		t.Error("script for an unknown house accepted")
	}

	// Rooms from Home Assistant: text values, "unavailable", window as "on"
	rc := &scriptRun{ctx: context.Background(), device: scriptDevice{InstallationID: id}, now: time.Now(),
		state: map[string]any{}, stateSet: map[string]bool{}, httpCache: map[string]any{}}
	res := rc.run(`setExternalRoom("Wohnzimmer", "21.4", 48, 21) && setExternalRoom("Keller", 16.2, "unavailable", nil, "on")`)
	if res.Status != "ok" || res.Result != true {
		t.Fatalf("setExternalRoom: %+v", res)
	}
	// Updating keeps one room
	rc.now = time.Now()
	if res := rc.run(`setExternalRoom("Wohnzimmer", 21.6, 47, 21)`); res.Status != "ok" {
		t.Fatalf("update: %+v", res)
	}
	// Device values and actions are not there
	if res := rc.run(`outsideTemp()`); res.Status != "error" || !strings.Contains(res.Error, "ohne Viessmann") {
		t.Errorf("outsideTemp in a house without Viessmann: %+v", res)
	}
	if res := rc.run(`requestSnapshot()`); res.Status != "error" && rc.actions[len(rc.actions)-1].Status != "error" {
		t.Errorf("requestSnapshot in a house without Viessmann: %+v", res)
	}
	// Test run writes nothing
	dry := &scriptRun{ctx: context.Background(), device: scriptDevice{InstallationID: id}, dryRun: true, now: time.Now(),
		state: map[string]any{}, stateSet: map[string]bool{}}
	if res := dry.run(`setExternalRoom("Bad", 22)`); res.Status != "ok" {
		t.Fatalf("dry run: %+v", res)
	}

	rooms := externalRooms(id)
	if len(rooms) != 2 || rooms[0].RoomName != "Keller" || rooms[1].RoomName != "Wohnzimmer" {
		t.Fatalf("rooms = %+v", rooms)
	}
	keller, wohnzimmer := rooms[0], rooms[1]
	if keller.Humidity != nil || !keller.WindowOpen || *keller.Temperature != 16.2 || keller.RoomID >= 0 || !keller.External {
		t.Errorf("Keller = %+v", keller)
	}
	if *wohnzimmer.Temperature != 21.6 || *wohnzimmer.Humidity != 47 || *wohnzimmer.HeatingSetpoint != 21 || wohnzimmer.TemperatureStatus != "connected" {
		t.Errorf("Wohnzimmer = %+v", wohnzimmer)
	}

	// /api/rooms answers without Viessmann account
	w = httptest.NewRecorder()
	roomsHandler(w, httptest.NewRequest("GET", "/api/rooms?installationId="+id, nil))
	var resp RoomsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || len(resp.Rooms) != 2 || resp.Description != "MarktSchwaben" {
		t.Fatalf("rooms handler: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	smartClimateDevicesHandler(w, httptest.NewRequest("GET", "/api/smartclimate/devices?installationId="+id, nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"categories":[]`) {
		t.Errorf("smartclimate handler: %d %s", w.Code, w.Body.String())
	}

	// Navigation: the house with only the rooms page
	house := localStructureHouse(*getLocalHouse(id))
	if !house.Local || len(house.Areas) != 1 || house.Areas[0].Kind != "rooms" {
		t.Errorf("structure = %+v", house)
	}
	// A Viessmann house with external rooms gets the rooms page
	viessmann := StructureHouse{Absent: []string{"rooms", "energy"}}
	addExternalRoomsArea(&viessmann, true)
	if len(viessmann.Areas) != 1 || len(viessmann.Absent) != 1 || viessmann.Absent[0] != "energy" {
		t.Errorf("Viessmann house with external rooms = %+v", viessmann)
	}

	// Script editor: the house is a target
	targets := localHouseScriptTargets()
	if len(targets) != 1 || !targets[0].Local || targets[0].InstallationID != id {
		t.Errorf("targets = %+v", targets)
	}

	// Deleting: not while scripts belong to it, then with rooms and values
	if _, err := saveScript(s); err != nil {
		t.Fatal(err)
	}
	del := func() map[string]any {
		w := httptest.NewRecorder()
		localHouseDeleteHandler(w, httptest.NewRequest("POST", "/api/local-houses/delete", bytes.NewBufferString(`{"id":"`+id+`"}`)))
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	if out := del(); out["success"] != false {
		t.Errorf("deleted with a script: %v", out)
	}
	eventDB.Exec(`DELETE FROM scripts WHERE installation_id = ?`, id)
	if out := del(); out["success"] != true {
		t.Fatalf("delete: %v", out)
	}
	if isLocalHouse(id) || len(externalRooms(id)) != 0 {
		t.Error("house or rooms left after deleting")
	}
}

// The documented Home Assistant example against a fake /api/states: rooms from climate entities, PV recorded
func TestLocalHouseHomeAssistantExample(t *testing.T) {
	withTestEventDB(t)
	eventDB.Exec(`UPDATE temperature_log_settings SET enabled = 1`)
	eventDB.Exec(`INSERT INTO local_houses (id, name, location, created_at) VALUES ('haus-0000abcd', 'Test', '', '2026-12-12T00:00:00Z')`)

	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer TOKEN" || r.URL.Path != "/api/states" {
			http.Error(w, "401: Unauthorized", http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`[
			{"entity_id": "climate.wohnzimmer", "state": "heat", "attributes": {"current_temperature": 21.5, "current_humidity": 45, "temperature": 21.0}},
			{"entity_id": "climate.kueche", "state": "heat", "attributes": {"current_temperature": 20.1, "temperature": 20.5}},
			{"entity_id": "climate.other", "state": "heat", "attributes": {"current_temperature": 5}},
			{"entity_id": "sensor.pv_leistung", "state": "3120.4", "attributes": {"unit_of_measurement": "W"}}
		]`))
	}))
	defer ha.Close()

	docs := scriptDocs()
	start := strings.Index(docs, "**Alle Thermostate aus Home Assistant als Räume**")
	blocks := strings.Split(docs[start:], "```")
	code := strings.ReplaceAll(blocks[1], "http://homeassistant:8123", ha.URL)

	rc := &scriptRun{ctx: context.Background(), device: scriptDevice{InstallationID: "haus-0000abcd"}, now: time.Now(),
		state: map[string]any{}, stateSet: map[string]bool{}, httpCache: map[string]any{}}
	res := rc.run(code)
	if res.Status != "ok" || res.Result != 2 {
		t.Fatalf("example: %+v\n%s", res, code)
	}
	rooms := externalRooms("haus-0000abcd")
	if len(rooms) != 2 || rooms[0].RoomName != "Küche" || rooms[0].Humidity != nil || *rooms[1].Humidity != 45 {
		t.Fatalf("rooms = %+v", rooms)
	}
	series, _ := getExternalSeries(eventDB, "haus-0000abcd", time.Now().Add(-time.Hour), time.Now().Add(time.Minute))
	if len(series) != 1 || series[0].Name != "PV" || series[0].Points[0][1] != 3120.4 {
		t.Fatalf("series = %+v", series)
	}
}
