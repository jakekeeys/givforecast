// Package chargewindow describes the daily cheap-rate battery charge window as
// wall-clock times in a location. The window may cross midnight, e.g. an
// EDF GoElectric slot of 23:05-05:55.
package chargewindow

import (
	"fmt"
	"strings"
	"time"
)

type Window struct {
	startMin int // minutes after midnight
	endMin   int // minutes after midnight
	loc      *time.Location
}

// Parse reads start and end as HH:MM or HH:MM:SS wall-clock times in loc.
func Parse(start, end string, loc *time.Location) (Window, error) {
	s, err := parseClock(start)
	if err != nil {
		return Window{}, fmt.Errorf("charge window start: %w", err)
	}
	e, err := parseClock(end)
	if err != nil {
		return Window{}, fmt.Errorf("charge window end: %w", err)
	}
	return New(s/60, s%60, e/60, e%60, loc)
}

func New(startHour, startMinute, endHour, endMinute int, loc *time.Location) (Window, error) {
	if loc == nil {
		loc = time.Local
	}
	w := Window{startMin: startHour*60 + startMinute, endMin: endHour*60 + endMinute, loc: loc}
	if w.startMin == w.endMin {
		return Window{}, fmt.Errorf("charge window start and end are both %s", w.StartClock())
	}
	return w, nil
}

// ClockMinutes reads an HH:MM or HH:MM:SS clock time as minutes after midnight.
func ClockMinutes(v string) (int, error) { return parseClock(v) }

func parseClock(v string) (int, error) {
	v = strings.TrimSpace(v)
	for _, layout := range []string{"15:04:05", "15:04"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.Hour()*60 + t.Minute(), nil
		}
	}
	return 0, fmt.Errorf("%q is not HH:MM or HH:MM:SS", v)
}

func (w Window) StartClock() string { return fmt.Sprintf("%02d:%02d", w.startMin/60, w.startMin%60) }
func (w Window) EndClock() string   { return fmt.Sprintf("%02d:%02d", w.endMin/60, w.endMin%60) }
func (w Window) Location() *time.Location {
	return w.loc
}

func (w Window) String() string {
	return fmt.Sprintf("%s-%s %s", w.StartClock(), w.EndClock(), w.loc)
}

// CrossesMidnight reports whether the window starts on one day and ends on the next.
func (w Window) CrossesMidnight() bool { return w.startMin > w.endMin }

// at returns wall-clock minute min, in the window's location, on the local
// calendar day of day. Days throughout givforecast are local calendar days.
func (w Window) at(day time.Time, min int) time.Time {
	y, m, d := day.In(time.Local).Date()
	return time.Date(y, m, d, min/60, min%60, 0, 0, w.loc)
}

// ends returns the window ends on the local days around t, in order.
func (w Window) ends(t time.Time) []time.Time {
	day := midnightLocal(t)
	return []time.Time{
		w.at(day.AddDate(0, 0, -1), w.endMin),
		w.at(day, w.endMin),
		w.at(day.AddDate(0, 0, 1), w.endMin),
		w.at(day.AddDate(0, 0, 2), w.endMin),
	}
}

// Contains reports whether t is inside the window, start inclusive, end exclusive.
func (w Window) Contains(t time.Time) bool {
	lt := t.In(w.loc)
	m := lt.Hour()*60 + lt.Minute()
	if w.CrossesMidnight() {
		return m >= w.startMin || m < w.endMin
	}
	return m >= w.startMin && m < w.endMin
}

// NextEnd returns the first window end strictly after t: the end of the
// window t is in, or else the end of the next window.
func (w Window) NextEnd(t time.Time) time.Time {
	for _, e := range w.ends(t) {
		if e.After(t) {
			return e
		}
	}
	panic("unreachable: no window end after t")
}

// PrevEnd returns the latest window end at or before t.
func (w Window) PrevEnd(t time.Time) time.Time {
	ends := w.ends(t)
	for i := len(ends) - 1; i >= 0; i-- {
		if !ends[i].After(t) {
			return ends[i]
		}
	}
	panic("unreachable: no window end before t")
}

// TargetDay is the day (midnight, local time) whose solar day the charge
// happening in, or next after, t is for: the day of the next window end.
func (w Window) TargetDay(t time.Time) time.Time {
	return midnightLocal(w.NextEnd(t))
}

// CurrentDay is the day (midnight, local time) whose discharge period t is
// in, i.e. the day of the most recent window end.
func (w Window) CurrentDay(t time.Time) time.Time {
	return midnightLocal(w.PrevEnd(t))
}

// DischargePeriod returns the period from the window end on day until the
// next window start after it, when the battery runs the house.
func (w Window) DischargePeriod(day time.Time) (start, end time.Time) {
	start = w.at(day, w.endMin)
	end = w.at(day, w.startMin)
	if !end.After(start) {
		end = w.at(day.AddDate(0, 0, 1), w.startMin)
	}
	return start, end
}

func midnightLocal(t time.Time) time.Time {
	y, m, d := t.In(time.Local).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.Local)
}

// Slot is one EMS charge slot as HH:MM:SS option values.
type Slot struct {
	Start string
	End   string
}

// EMSSlots returns the EMS charge slots that make up the window. The EMS
// ignores a slot that crosses midnight, so such a window is split into an
// after-midnight slot (00:00-end) first and an evening slot (start-23:59)
// second. The one-minute gap at 23:59 is unavoidable: 24:00 is not a valid
// slot end.
func (w Window) EMSSlots() []Slot {
	clk := func(m int) string { return fmt.Sprintf("%02d:%02d:00", m/60, m%60) }
	const lastMin = 23*60 + 59
	if !w.CrossesMidnight() {
		return []Slot{{Start: clk(w.startMin), End: clk(w.endMin)}}
	}
	var slots []Slot
	if w.endMin > 0 {
		slots = append(slots, Slot{Start: clk(0), End: clk(w.endMin)})
	}
	if w.startMin < lastMin {
		slots = append(slots, Slot{Start: clk(w.startMin), End: clk(lastMin)})
	}
	return slots
}
