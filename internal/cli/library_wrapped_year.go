// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"time"
)

// Zotero stores dateAdded as a UTC instant, but a year in review is about the
// days its reader remembers. Everything here reads those instants in
// time.Local, which Go takes from TZ on Unix.

const wrappedDateAdded = `json_extract(data,'$.data.dateAdded')`

// startOfLocalDay returns the first instant of a calendar day. Where a
// daylight-saving change skips midnight, time.Date can land on the evening
// before; the day then starts at the change itself.
func startOfLocalDay(year int, month time.Month, day int) time.Time {
	t := time.Date(year, month, day, 0, 0, 0, 0, time.Local)
	if t.Day() != day {
		if _, end := t.ZoneBounds(); !end.IsZero() {
			return end
		}
	}
	return t
}

// wrappedInYearSQL matches rows whose dateAdded, a SQL expression, falls in
// the local calendar year. It takes the arguments of wrappedYearArgs. A value
// without a readable time of day names no instant, so its written date counts.
func wrappedInYearSQL(dateAdded string) string {
	// The fallback must name a real day that wrappedAddedAt can parse.
	// A year prefix alone would inflate rankings and PDF coverage only.
	return fmt.Sprintf(`COALESCE(CASE WHEN LENGTH(%[1]s) > 10 THEN unixepoch(%[1]s) END BETWEEN ? AND ?,
		SUBSTR(%[1]s, 1, 4) = ? AND date(SUBSTR(%[1]s, 1, 10), '+0 days') = SUBSTR(%[1]s, 1, 10))`, dateAdded)
}

func wrappedYearArgs(year int) []any {
	return []any{
		startOfLocalDay(year, time.January, 1).Unix(),
		startOfLocalDay(year+1, time.January, 1).Unix() - 1,
		fmt.Sprintf("%04d", year),
	}
}

// wrappedAddedColumns selects what wrappedAddedAt reads. SQLite parses the
// timestamp here too, so a row cannot match the year and then fail to parse.
func wrappedAddedColumns(dateAdded string) string {
	return fmt.Sprintf(`CASE WHEN LENGTH(%[1]s) > 10 THEN unixepoch(%[1]s) END AS added_unix, SUBSTR(%[1]s, 1, 10) AS added_day`, dateAdded)
}

// wrappedAddedAt returns a time whose calendar fields are the reader's.
func wrappedAddedAt(row map[string]any) (time.Time, bool) {
	if row["added_unix"] != nil {
		return time.Unix(int64(sqlIntValue(row["added_unix"])), 0).In(time.Local), true
	}
	t, err := time.Parse("2006-01-02", sqlStringValue(row["added_day"]))
	return t, err == nil
}

// wrappedCountMonths counts rows per calendar month, January at index 0.
func wrappedCountMonths(rows []map[string]any) [12]int {
	var counts [12]int
	for _, row := range rows {
		if t, ok := wrappedAddedAt(row); ok {
			counts[t.Month()-1]++
		}
	}
	return counts
}
