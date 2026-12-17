package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHistoryBucket(t *testing.T) {
	day := 24 * time.Hour
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		period time.Duration
		points int
		want   time.Duration
	}{
		{2 * day, 2000, 2 * time.Minute},   // 48 h: 1.44 min → 2 min
		{14 * day, 2000, 15 * time.Minute}, // 7 days view: 10.08 min → 15 min
		{60 * day, 2000, time.Hour},        // 30 days view: 43.2 min → 1 h
		{180 * day, 2000, 3 * time.Hour},   // 90 days view: 2.16 h → 3 h
		{20 * 365 * day, 2000, 4 * day},    // beyond a day: whole days
		{day, 0, 0},                        // without points: none
	} {
		if got := historyBucket(start, start.Add(c.period), c.points); got != c.want {
			t.Errorf("%v / %d: %v, want %v", c.period, c.points, got, c.want)
		}
	}
}

func f64(v float64) *float64 { return &v }
func boolp(v bool) *bool     { return &v }

// More snapshots than points: means per bucket, on/off as share, text from the latest snapshot.
// Up to points snapshots come as before.
func TestTemperatureLogDataBuckets(t *testing.T) {
	withTestEventDB(t)
	start := time.Now().UTC().Truncate(time.Hour).Add(-48 * time.Hour)
	// 48 hours every 5 minutes: 576 snapshots; outside 0…5.75 °C rising per hour, compressor on in the
	// first half of every hour, the generator heating in the first quarter
	for i := 0; i < 576; i++ {
		at := start.Add(time.Duration(i) * 5 * time.Minute)
		minute := (i % 12) * 5
		status := "standby"
		if minute < 15 {
			status = "heating"
		}
		valve := "heating"
		if i == 575 {
			valve = "domesticHotWater"
		}
		err := SaveTemperatureSnapshot(&TemperatureSnapshot{
			Timestamp: at, InstallationID: "1", GatewayID: "g", DeviceID: "0", AccountID: "a",
			OutsideTemp: f64(float64(i/12) * 0.125), CompressorActive: boolp(minute < 30),
			SecondaryHeatGeneratorStatus: &status, FourWayValve: &valve,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	get := func(points string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/api/temperature-log/data?installationId=1&gatewayId=g&deviceId=0&startTime="+
			start.Format(time.RFC3339)+"&endTime="+start.Add(48*time.Hour).Format(time.RFC3339)+points, nil)
		rec := httptest.NewRecorder()
		handleTemperatureLogData(rec, req)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%v: %s", err, rec.Body.String())
		}
		return body
	}

	// Without points and with more points than snapshots: every snapshot, as before
	for _, points := range []string{"", "&points=1000"} {
		body := get(points)
		data := body["data"].([]any)
		if len(data) != 576 || body["bucket"].(float64) != 0 {
			t.Fatalf("%q: %d rows, bucket %v", points, len(data), body["bucket"])
		}
		if first := data[0].(map[string]any); first["compressor_active"] != true || first["secondary_heat_generator_status"] != "heating" {
			t.Fatalf("%q: first row %v", points, first)
		}
	}

	// 100 points for 48 hours: buckets of 30 minutes, 96 of them
	body := get("&points=100")
	data := body["data"].([]any)
	if body["bucket"].(float64) != 1800 || len(data) != 96 || body["recorded"].(float64) != 576 {
		t.Fatalf("bucket %v, %d rows, recorded %v", body["bucket"], len(data), body["recorded"])
	}
	first, second := data[0].(map[string]any), data[1].(map[string]any)
	near := func(got any, want float64) bool { v, ok := got.(float64); return ok && math.Abs(v-want) < 1e-9 }
	// First half hour: compressor on all the time, generator heating in 3 of 6 snapshots, mean time 12:30 min
	if !near(first["compressor_active"], 1) || !near(first["secondary_heat_generator_status"], 0.5) || !near(first["outside_temp"], 0) {
		t.Fatalf("first bucket %v", first)
	}
	if !near(second["compressor_active"], 0) || !near(second["secondary_heat_generator_status"], 0) {
		t.Fatalf("second bucket %v", second)
	}
	if first["timestamp"] != start.Add(12*time.Minute+30*time.Second).Format(time.RFC3339) || first["device_id"] != "0" {
		t.Fatalf("first bucket time/ids %v", first)
	}
	if last := data[95].(map[string]any); last["four_way_valve"] != "domesticHotWater" || !near(last["outside_temp"], 47*0.125) {
		t.Fatalf("last bucket %v", last)
	}
}

// External values: a busy series in buckets, a sparse one keeps its points
func TestExternalValuesDataBuckets(t *testing.T) {
	withTestEventDB(t)
	if err := scriptsEnsureTables(); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Truncate(time.Hour).Add(-24 * time.Hour)
	for i := 0; i < 1440; i++ { // every minute
		if err := saveExternalValueUnlimited(eventDB, "h", "PV", "W", float64(i%60), start.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		saveExternalValueUnlimited(eventDB, "h", "Zähler", "kWh", float64(100+i), start.Add(time.Duration(i)*8*time.Hour+7*time.Minute))
	}
	get := func(points string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/api/external-values/data?installationId=h&startTime="+
			start.Format(time.RFC3339)+"&endTime="+start.Add(24*time.Hour).Format(time.RFC3339)+points, nil)
		rec := httptest.NewRecorder()
		externalValuesDataHandler(rec, req)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%v: %s", err, rec.Body.String())
		}
		return body
	}
	points := func(body map[string]any, name string) []any {
		for _, s := range body["series"].([]any) {
			if s.(map[string]any)["name"] == name {
				return s.(map[string]any)["points"].([]any)
			}
		}
		return nil
	}

	raw := get("&points=2000")
	if raw["bucket"].(float64) != 0 || len(points(raw, "PV")) != 1440 {
		t.Fatalf("raw: bucket %v, %d PV points", raw["bucket"], len(points(raw, "PV")))
	}
	body := get("&points=100") // 24 h / 100 → 15 minutes
	pv, meter := points(body, "PV"), points(body, "Zähler")
	if body["bucket"].(float64) != 900 || len(pv) != 96 || len(meter) != 3 {
		t.Fatalf("bucket %v, %d PV points, %d meter points", body["bucket"], len(pv), len(meter))
	}
	// First 15 minutes: 0…14, mean 7 at 7 minutes
	if p := pv[0].([]any); p[1].(float64) != 7 || int64(p[0].(float64)) != start.Add(7*time.Minute).UnixMilli() {
		t.Fatalf("first PV bucket %v", p)
	}
	// The sparse series keeps its values and times
	if p := meter[1].([]any); p[1].(float64) != 101 || int64(p[0].(float64)) != start.Add(8*time.Hour+7*time.Minute).UnixMilli() {
		t.Fatalf("meter point %v", p)
	}
}
