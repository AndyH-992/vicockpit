package main

import (
	"encoding/json"
	"testing"
)

// The setpoint of a room is the current target of the schedule (levels.heating), not the normal level,
// whichever comes later in the answer (#320)
func TestExtractRoomSetpoints(t *testing.T) {
	var features []Feature
	if err := json.Unmarshal([]byte(`[
		{"feature": "rooms.4.temperature.levels.comfort.perceived", "properties": {"temperature": {"type": "number", "unit": "celsius", "value": 23}}},
		{"feature": "rooms.4.temperature.levels.cooling", "properties": {}},
		{"feature": "rooms.4.temperature.levels.heating", "properties": {"temperature": {"type": "number", "unit": "celsius", "value": 23}}},
		{"feature": "rooms.4.temperature.levels.normal.perceived", "properties": {"temperature": {"type": "number", "unit": "celsius", "value": 22.5}}},
		{"feature": "rooms.4.sensors.temperature", "properties": {"status": {"type": "string", "value": "connected"}, "value": {"type": "number", "unit": "celsius", "value": 25.6}}},
		{"feature": "rooms.5.temperature.levels.normal.perceived", "properties": {"temperature": {"type": "number", "unit": "celsius", "value": 21}}}
	]`), &features); err != nil {
		t.Fatal(err)
	}
	rooms := extractRoomData("inst", "acc", "gw", features)
	if len(rooms) != 2 {
		t.Fatalf("rooms = %d, want 2", len(rooms))
	}
	value := func(p *float64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	r := rooms[0]
	if value(r.HeatingSetpoint) != 23.0 || value(r.NormalSetpoint) != 22.5 || value(r.ComfortSetpoint) != 23.0 || r.ReducedSetpoint != nil {
		t.Errorf("room 4: heating %v, normal %v, comfort %v, reduced %v", value(r.HeatingSetpoint), value(r.NormalSetpoint), value(r.ComfortSetpoint), value(r.ReducedSetpoint))
	}
	// Without levels.heating the normal level stands in
	if r := rooms[1]; value(r.HeatingSetpoint) != 21.0 || value(r.NormalSetpoint) != 21.0 {
		t.Errorf("room 5: heating %v, normal %v", value(r.HeatingSetpoint), value(r.NormalSetpoint))
	}
}
