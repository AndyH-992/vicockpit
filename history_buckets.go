package main

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Fewer points for long periods of the history chart: with points=N the data endpoints
// (/api/temperature-log/data, /api/external-values/data) return at most about N points per series. Each
// point is the mean of a time bucket; on/off values become the share of the time they were on (0…1).
// Up to N recorded points come unchanged (bucket 0). Without points everything stays as it was, so the
// small curves, scripts and the assistant still get every value.

const (
	historyPointsMin = 100
	historyPointsMax = 10000
)

// Bucket widths a person reads easily; above a day whole days
var historyBucketSteps = []time.Duration{
	time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 20 * time.Minute,
	30 * time.Minute, time.Hour, 2 * time.Hour, 3 * time.Hour, 4 * time.Hour, 6 * time.Hour, 12 * time.Hour,
	24 * time.Hour,
}

// historyPoints reads points=N, 0 when not given
func historyPoints(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("points"))
	if err != nil || n <= 0 {
		return 0
	}
	return min(max(n, historyPointsMin), historyPointsMax)
}

// historyBucket is the smallest readable width that splits the period into at most points buckets
func historyBucket(start, end time.Time, points int) time.Duration {
	if points <= 0 || !end.After(start) {
		return 0
	}
	need := (end.Sub(start) + time.Duration(points) - 1) / time.Duration(points)
	for _, step := range historyBucketSteps {
		if step >= need {
			return step
		}
	}
	day := 24 * time.Hour
	return (need + day - 1) / day * day
}

// Columns of the history that are text: from the latest row of a bucket
var snapshotTextColumns = map[string]bool{
	"installation_id": true, "gateway_id": true, "device_id": true, "account_id": true, "account_name": true,
	"four_way_valve": true,
}

// snapshotBucketSelect: every column of snapshotHistoryColumns, numbers and on/off values (stored as 0/1)
// averaged. The status of a secondary heat generator is text; "heating" and "on" count as on, as in the
// chart (#291).
func snapshotBucketSelect() string {
	parts := []string{
		"CAST(AVG(CAST(strftime('%s', timestamp) AS INTEGER)) AS INTEGER) AS bucket_time",
		// The only max(): the text columns come from the row with the latest timestamp
		"MAX(timestamp) AS bucket_latest",
	}
	for _, column := range strings.Split(snapshotHistoryColumns, ",") {
		column = strings.TrimSpace(column)
		switch {
		case column == "timestamp":
		case snapshotTextColumns[column]:
			parts = append(parts, column)
		case column == "secondary_heat_generator_status":
			parts = append(parts, "AVG(CASE WHEN "+column+" IS NULL THEN NULL WHEN lower("+column+") IN ('heating', 'on') THEN 1.0 ELSE 0.0 END) AS "+column)
		default:
			parts = append(parts, "AVG("+column+") AS "+column)
		}
	}
	return strings.Join(parts, ", ")
}

// snapshotCount: number of snapshots in the period, to decide whether buckets are needed
func snapshotCount(installationID, gatewayID, deviceID string, start, end time.Time) (int, error) {
	if !dbInitialized || eventDB == nil {
		return 0, fmt.Errorf("database not initialized")
	}
	query, args := snapshotWhere(installationID, gatewayID, deviceID, start, end)
	dbMutex.RLock()
	defer dbMutex.RUnlock()
	var n int
	err := eventDB.QueryRow("SELECT COUNT(*) FROM temperature_snapshots WHERE "+query, args...).Scan(&n)
	return n, err
}

func snapshotWhere(installationID, gatewayID, deviceID string, start, end time.Time) (string, []any) {
	query := "installation_id = ? AND timestamp >= ? AND timestamp <= ?"
	args := []any{installationID, start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339)}
	if gatewayID != "" {
		query += " AND gateway_id = ?"
		args = append(args, gatewayID)
	}
	if deviceID != "" {
		query += " AND device_id = ?"
		args = append(args, deviceID)
	}
	return query, args
}

// GetTemperatureSnapshotBuckets returns one row per device and bucket, with the JSON names of
// TemperatureSnapshot; timestamp is the mean time of the snapshots in the bucket
func GetTemperatureSnapshotBuckets(installationID, gatewayID, deviceID string, start, end time.Time, bucket time.Duration) ([]map[string]any, error) {
	if !dbInitialized || eventDB == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	where, args := snapshotWhere(installationID, gatewayID, deviceID, start, end)
	seconds := int64(bucket / time.Second)
	args = append(args, seconds)
	query := "SELECT " + snapshotBucketSelect() + " FROM temperature_snapshots WHERE " + where +
		" GROUP BY gateway_id, device_id, CAST(strftime('%s', timestamp) AS INTEGER) / ? ORDER BY bucket_time"

	dbMutex.RLock()
	defer dbMutex.RUnlock()
	rows, err := eventDB.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query temperature buckets: %v", err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	result := []map[string]any{}
	values := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		row := map[string]any{"sample_interval": int(seconds / 60)}
		for i, column := range columns {
			switch column {
			case "bucket_latest":
			case "bucket_time":
				t, ok := values[i].(int64)
				if !ok {
					continue
				}
				row["timestamp"] = time.Unix(t, 0).UTC().Format(time.RFC3339)
			default:
				// Empty fields are left out as in TemperatureSnapshot (omitempty), means rounded to 3 decimals
				switch v := values[i].(type) {
				case nil:
				case []byte:
					row[column] = string(v)
				case float64:
					row[column] = math.Round(v*1000) / 1000
				default:
					row[column] = v
				}
			}
		}
		if _, ok := row["timestamp"]; ok {
			result = append(result, row)
		}
	}
	return result, rows.Err()
}

// getExternalSeriesBuckets is getExternalSeries with the values of each name averaged per bucket
func getExternalSeriesBuckets(houseID string, start, end time.Time, bucket time.Duration) ([]ExternalSeries, error) {
	rows, err := eventDB.Query(`SELECT name,
			CAST(AVG(CAST(strftime('%s', timestamp) AS INTEGER)) AS INTEGER) AS t, AVG(value), MAX(timestamp), unit
		FROM external_values
		WHERE house_id = ? AND timestamp >= ? AND timestamp <= ?
		GROUP BY name, CAST(strftime('%s', timestamp) AS INTEGER) / ?
		ORDER BY name, t LIMIT ?`,
		houseID, start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339), int64(bucket/time.Second), externalSeriesMaxRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	series := []ExternalSeries{}
	for rows.Next() {
		var name, latest string
		var unit *string
		var t int64
		var value float64
		if err := rows.Scan(&name, &t, &value, &latest, &unit); err != nil {
			return nil, err
		}
		if len(series) == 0 || series[len(series)-1].Name != name {
			series = append(series, ExternalSeries{Name: name, Points: [][2]float64{}})
		}
		s := &series[len(series)-1]
		if unit != nil && *unit != "" {
			s.Unit = *unit // The unit of the latest bucket counts, as in getExternalSeries
		}
		s.Points = append(s.Points, [2]float64{float64(t * 1000), math.Round(value*1000) / 1000})
	}
	return series, rows.Err()
}
