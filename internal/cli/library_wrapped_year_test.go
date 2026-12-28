// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"testing"
	"time"
)

// useLocalZone sets the reader's time zone for one test. Tests that call it
// must not run in parallel.
func useLocalZone(t *testing.T, name string) {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load zone %s: %v", name, err)
	}
	saved := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = saved })
}

func wrappedZoneReport(t *testing.T, year int, items ...json.RawMessage) libraryWrappedReport {
	t.Helper()
	report, err := queryLibraryWrappedReport(seedStoreWithItems(t, items), year)
	if err != nil {
		t.Fatalf("queryLibraryWrappedReport(%d): %v", year, err)
	}
	return report
}

func wrappedZoneItem(key, dateAdded string) json.RawMessage {
	return json.RawMessage(`{"key":"` + key + `","version":1,"data":{"key":"` + key +
		`","itemType":"journalArticle","title":"` + key + `","publicationTitle":"Venue","creators":[{"lastName":"Author"}],"dateAdded":"` + dateAdded + `"}}`)
}

func TestLibraryWrappedYearFollowsLocalZone(t *testing.T) {
	// 31 December 2025, 20:00 in New York.
	const evening = "2026-01-01T01:00:00Z"
	items := []json.RawMessage{
		wrappedZoneItem("P1", evening),
		mjItem("A1", "attachment", "P1", "a.pdf", evening),
		mjItem("N1", "annotation", "A1", "", evening),
	}
	for _, tc := range []struct {
		zone        string
		year, month int
		otherYear   int
	}{
		{"America/New_York", 2025, 12, 2026},
		{"UTC", 2026, 1, 2025},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			useLocalZone(t, tc.zone)
			r := wrappedZoneReport(t, tc.year, items...)
			if got := wrappedMonthCounts(r.Items.ByMonth); r.Items.Total != 1 || got[tc.month] != 1 {
				t.Errorf("items = %+v, want one in month %d", r.Items, tc.month)
			}
			if len(r.Items.ByItemType) != 1 || len(r.TopVenues) != 1 || len(r.TopAuthors) != 1 {
				t.Errorf("rankings = %+v %+v %+v, want one entry each", r.Items.ByItemType, r.TopVenues, r.TopAuthors)
			}
			if r.PDFCoverage == nil || r.PDFCoverage.WithAttachment != 1 {
				t.Errorf("PDF coverage = %+v, want 1/1", r.PDFCoverage)
			}
			if a := r.Annotations; a == nil || a.Count != 1 || a.BusiestMonth == nil || a.BusiestMonth.Month != tc.month {
				t.Errorf("annotations = %+v, want one in month %d", a, tc.month)
			}
			if p := r.Highlights.MostAnnotated; p == nil || p.Key != "P1" {
				t.Errorf("most annotated = %+v, want P1", p)
			}
			if other := wrappedZoneReport(t, tc.otherYear, items...); other.Items.Total != 0 {
				t.Errorf("%d total = %d, want 0", tc.otherYear, other.Items.Total)
			}
		})
	}
}

func TestLibraryWrappedDaysFollowLocalZone(t *testing.T) {
	// In Perth (UTC+8) these are Monday 2 March 07:00 and 21:00, and Tuesday
	// 3 March 07:00. In UTC they are Sunday, Monday and Monday.
	items := []json.RawMessage{
		wrappedZoneItem("P1", "2026-03-01T23:00:00Z"),
		wrappedZoneItem("P2", "2026-03-02T13:00:00Z"),
		wrappedZoneItem("P3", "2026-03-02T23:00:00Z"),
	}
	useLocalZone(t, "Australia/Perth")
	h := wrappedZoneReport(t, 2026, items...).Highlights
	if h.BusiestDay == nil || *h.BusiestDay != (libraryWrappedDayHighlight{Date: "Mon, Mar 2", Count: 2}) {
		t.Errorf("busiest day = %+v, want Mon, Mar 2 with 2", h.BusiestDay)
	}
	if h.TopWeekday == nil || *h.TopWeekday != (libraryWrappedRankedCount{Name: "Monday", Count: 2}) {
		t.Errorf("weekday = %+v, want Monday 2", h.TopWeekday)
	}
	if h.LongestStreak == nil || *h.LongestStreak != (libraryWrappedStreak{Days: 2, Start: "Mar 2", End: "Mar 3"}) {
		t.Errorf("streak = %+v, want Mar 2 to Mar 3", h.LongestStreak)
	}
}

// The zone's offset changes during the year, so a fixed offset would misplace
// one of these: both are 23:30 on the last day of a month in New York.
func TestLibraryWrappedMonthsFollowDaylightSaving(t *testing.T) {
	useLocalZone(t, "America/New_York")
	r := wrappedZoneReport(t, 2026,
		wrappedZoneItem("P1", "2026-02-01T04:30:00Z"),
		wrappedZoneItem("P2", "2026-07-01T03:30:00Z"))
	if got := wrappedMonthCounts(r.Items.ByMonth); got[1] != 1 || got[6] != 1 {
		t.Errorf("months = %v, want January and June", got)
	}
}

func TestLibraryWrappedTimestampForms(t *testing.T) {
	useLocalZone(t, "America/New_York")
	r := wrappedZoneReport(t, 2026,
		wrappedZoneItem("DAY", "2026-01-01"),                   // no instant: the written day counts
		wrappedZoneItem("OFFSET", "2026-02-01T06:00:00+02:00"), // 31 January 23:00
		wrappedZoneItem("SPACE", "2026-03-01 04:00:00"),        // UTC: 28 February 23:00
		wrappedZoneItem("BROKEN", "2026-04-01Tnoon"),           // unreadable time: the day counts
		wrappedZoneItem("PARTIAL", "2026"),
		wrappedZoneItem("INVALID", "2026-02-29"),
		wrappedZoneItem("EMPTY", ""),
	)
	if got := wrappedMonthCounts(r.Items.ByMonth); r.Items.Total != 4 || got[1] != 2 || got[2] != 1 || got[4] != 1 {
		t.Errorf("total = %d, months = %v, want Jan 2, Feb 1, Apr 1", r.Items.Total, got)
	}
	if r.PDFCoverage == nil || r.PDFCoverage.Total != r.Items.Total {
		t.Errorf("PDF coverage = %+v, want denominator %d", r.PDFCoverage, r.Items.Total)
	}
	if got := wrappedRankCounts(r.Items.ByItemType); len(got) != 1 || got[0] != r.Items.Total {
		t.Errorf("type counts = %v, want the total %d", got, r.Items.Total)
	}
}

// --year accepts 1 to 9999, and the bounds of 9999 reach the year 10000.
func TestLibraryWrappedExtremeYears(t *testing.T) {
	for _, zone := range []string{"America/New_York", "UTC", "Australia/Perth"} {
		useLocalZone(t, zone)
		for year, added := range map[int]string{1: "0001-06-01T12:00:00Z", 9999: "9999-06-01T12:00:00Z"} {
			if got := wrappedZoneReport(t, year, wrappedZoneItem("P1", added)).Items.Total; got != 1 {
				t.Errorf("%s: year %d total = %d, want 1", zone, year, got)
			}
		}
	}
}

func TestParseAnnotationSinceLocalMidnight(t *testing.T) {
	for _, tc := range []struct{ zone, value, want string }{
		{"UTC", "2026-01-02", "2026-01-02T00:00:00Z"},
		{"America/New_York", "2026-01-02", "2026-01-02T05:00:00Z"},
		{"America/New_York", "2026-07-02", "2026-07-02T04:00:00Z"},
		{"Australia/Perth", "2026-01-02", "2026-01-01T16:00:00Z"},
		// Midnight did not exist: the day began at 01:00.
		{"America/Sao_Paulo", "2018-11-04", "2018-11-04T03:00:00Z"},
		// Midnight happened twice: the day began at the first.
		{"America/Havana", "2025-11-02", "2025-11-02T04:00:00Z"},
		// A timestamp names its own instant.
		{"America/New_York", "2026-01-02T00:00:00Z", "2026-01-02T00:00:00Z"},
	} {
		useLocalZone(t, tc.zone)
		got, ok, err := parseAnnotationSince(tc.value)
		if err != nil || !ok || got.UTC().Format(time.RFC3339) != tc.want {
			t.Errorf("%s %s = (%v, %v, %v), want %s", tc.zone, tc.value, got.UTC(), ok, err, tc.want)
		}
	}
}
