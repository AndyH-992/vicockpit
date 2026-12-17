package main

import (
	"fmt"
	"testing"
	"time"
)

// Newest first across time zones, unreadable timestamps last in the order they came
func TestSortEventsByTimestamp(t *testing.T) {
	events := []Event{
		{EventTimestamp: "kaputt-1"},
		{EventTimestamp: "2026-12-17T10:00:00+01:00"}, // 09:00 UTC
		{EventTimestamp: "2026-12-17T09:30:00Z"},
		{EventTimestamp: ""},
		{EventTimestamp: "2026-12-16T23:59:59Z"},
		{EventTimestamp: "2026-12-17T11:00:00+01:00"}, // 10:00 UTC
	}
	sortEventsByTimestamp(events)
	got := ""
	for _, e := range events {
		got += e.EventTimestamp + "|"
	}
	want := "2026-12-17T11:00:00+01:00|2026-12-17T09:30:00Z|2026-12-17T10:00:00+01:00|2026-12-16T23:59:59Z|kaputt-1||"
	if got != want {
		t.Fatalf("order\n got %s\nwant %s", got, want)
	}
}

// A year of an archive (tens of thousands of events) sorts in well under a second; the bubble sort before
// took minutes for it and made the events page hang
func TestSortEventsByTimestampYear(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := make([]Event, 80000)
	for i := range events {
		// Shuffled order: every 7919th minute, wrapped around the year
		at := start.Add(time.Duration((i*7919)%len(events)) * 6 * time.Minute)
		events[i] = Event{EventTimestamp: at.Format(time.RFC3339), FeatureName: fmt.Sprint(i)}
	}
	began := time.Now()
	sortEventsByTimestamp(events)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("sorting %d events took %v", len(events), took)
	}
	for i := 1; i < len(events); i++ {
		if events[i-1].EventTimestamp < events[i].EventTimestamp {
			t.Fatalf("not descending at %d: %s before %s", i, events[i-1].EventTimestamp, events[i].EventTimestamp)
		}
	}
}
