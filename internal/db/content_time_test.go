package db

import (
	"testing"
	"time"

	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// A datetime with no offset means one instant on every dialect: UTC. Bound
// as text, PostgreSQL would read it in the session's zone and MySQL and SQL
// Server as the wall clock, so it is bound as a UTC time.
func TestBindContentValue_DatetimeTextIsUTC(t *testing.T) {
	f := domain.SchemaField{Name: "at", FieldType: "datetime"}
	want := time.Date(2026, 10, 1, 9, 30, 0, 0, time.UTC)
	for _, in := range []string{
		"2026-10-01T09:30:00Z",
		"2026-10-01T11:30:00+02:00",
		"2026-10-01T09:30:00",
		"2026-10-01 09:30:00",
		"2026-10-01T09:30",
	} {
		bound, err := bindContentValue("postgres", f, in)
		got, ok := bound.(time.Time)
		if err != nil {
			t.Fatalf("bind %q: %v", in, err)
		}
		if !ok || !got.Equal(want) || got.Location() != time.UTC {
			t.Errorf("bind %q = %v, want %v in UTC", in, got, want)
		}
	}
	if got, _ := bindContentValue("postgres", f, "not a time"); got != "not a time" {
		t.Errorf("unparseable text was changed to %v", got)
	}
	if got, _ := bindContentValue("postgres", domain.SchemaField{Name: "t", FieldType: "text"}, "2026-10-01 09:30:00"); got != "2026-10-01 09:30:00" {
		t.Errorf("a text field was bound as a time: %v", got)
	}
}

// A date is the day as written on every dialect. Bound as text with an
// offset, MySQL would move it into the session's zone before it takes the day.
func TestBindContentValue_DateIsTheDayAsWritten(t *testing.T) {
	f := domain.SchemaField{Name: "on", FieldType: "date"}
	for in, want := range map[any]any{
		time.Date(2026, 12, 14, 1, 0, 0, 0, time.FixedZone("", 7200)): "2026-12-14",
		"2026-12-14":                       "2026-12-14",
		"2026-12-14T01:00:00+02:00":        "2026-12-14",
		"2026-12-14T23:30:00.123456-05:00": "2026-12-14",
		"2026-12-14 01:00:00+02:00":        "2026-12-14",
		"2026-12-14T01:00+02:00":           "2026-12-14",
		"2026-12-14T01:00:00Z":             "2026-12-14",
		"2026-12-14 09:00":                 "2026-12-14",
		// What is no date is left for the database to refuse.
		"2026-12-14 or so": "2026-12-14 or so",
		"2026-13-14":       "2026-13-14",
		"soon":             "soon",
	} {
		got, err := bindContentValue("postgres", f, in)
		if err != nil {
			t.Fatalf("bind %v: %v", in, err)
		}
		if got != want {
			t.Errorf("bind %v = %v, want %v", in, got, want)
		}
	}
}
