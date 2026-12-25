package server

import (
	"testing"
	"time"

	"tronbyt-server/internal/data"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Recurrence dates are the device's calendar dates, whatever its time zone.
func TestRecurrenceUsesDeviceDate(t *testing.T) {
	tests := []struct {
		name       string
		zone       string
		now        string
		recurrence data.RecurrenceType
		interval   int
		start, end string
		want       bool
	}{
		{"yearly on the day", "America/New_York", "2026-12-25 12:00", data.RecurrenceYearly, 1, "2025-12-25", "", true},
		{"yearly the day after", "America/New_York", "2026-12-26 12:00", data.RecurrenceYearly, 1, "2025-12-25", "", false},
		{"every other day, just after midnight", "Europe/Berlin", "2026-12-03 00:30", data.RecurrenceDaily, 2, "2026-12-01", "", true},
		{"every other day, off day in the evening", "America/New_York", "2026-12-02 20:00", data.RecurrenceDaily, 2, "2026-12-01", "", false},
		{"evening of the last day", "America/New_York", "2026-12-31 20:00", data.RecurrenceDaily, 1, "2026-12-01", "2026-12-31", true},
		{"just after the last day", "Europe/Berlin", "2027-01-01 00:30", data.RecurrenceDaily, 1, "2026-12-01", "2026-12-31", false},
		{"every other month, on the first", "America/New_York", "2026-12-01 12:00", data.RecurrenceMonthly, 2, "2026-10-01", "", true},
		{"UTC", "UTC", "2026-12-25 12:00", data.RecurrenceYearly, 1, "2025-12-25", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tt.zone)
			require.NoError(t, err)
			now, err := time.ParseInLocation("2006-01-02 15:04", tt.now, loc)
			require.NoError(t, err)

			app := &data.App{
				UseCustomRecurrence: true,
				RecurrenceType:      tt.recurrence,
				RecurrenceInterval:  tt.interval,
				RecurrenceStartDate: &tt.start,
				RecurrenceEndDate:   &tt.end,
			}
			assert.Equal(t, tt.want, IsAppScheduleActiveAtTime(app, now))
		})
	}
}
