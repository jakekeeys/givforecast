package chargewindow

import (
	"testing"
	"time"

	"github.com/robfig/cron/v3"
)

func london(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func withLocal(t *testing.T, loc *time.Location) {
	t.Helper()
	old := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = old })
}

func at(loc *time.Location, s string) time.Time {
	tm, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
	if err != nil {
		panic(err)
	}
	return tm
}

func TestParse(t *testing.T) {
	loc := london(t)
	for _, c := range []struct{ start, end, want string }{
		{"23:05:00", "05:55:00", "23:05-05:55"},
		{"23:05", "05:55", "23:05-05:55"},
		{" 00:35:00", "07:25:00 ", "00:35-07:25"},
	} {
		w, err := Parse(c.start, c.end, loc)
		if err != nil {
			t.Fatalf("Parse(%q, %q): %v", c.start, c.end, err)
		}
		if got := w.StartClock() + "-" + w.EndClock(); got != c.want {
			t.Errorf("Parse(%q, %q) = %s, want %s", c.start, c.end, got, c.want)
		}
	}
	for _, c := range [][2]string{{"", "05:55"}, {"23:05", "5.55"}, {"25:00", "05:00"}, {"05:55", "05:55:00"}} {
		if _, err := Parse(c[0], c[1], loc); err == nil {
			t.Errorf("Parse(%q, %q) succeeded, want error", c[0], c[1])
		}
	}
}

// EDF GoElectric slot 23:05-05:55 local, crossing midnight.
func TestCrossingMidnight(t *testing.T) {
	loc := london(t)
	withLocal(t, loc)
	w, err := Parse("23:05:00", "05:55:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	if !w.CrossesMidnight() {
		t.Fatal("want CrossesMidnight")
	}

	for _, c := range []struct {
		now        string
		contains   bool
		targetDay  string
		currentDay string
	}{
		{"2026-11-29 22:15", false, "2026-11-30", "2026-11-29"}, // pre-charge target update is for tomorrow
		{"2026-11-29 23:04", false, "2026-11-30", "2026-11-29"},
		{"2026-11-29 23:05", true, "2026-11-30", "2026-11-29"},
		{"2026-11-29 23:15", true, "2026-11-30", "2026-11-29"},
		{"2026-11-30 00:15", true, "2026-11-30", "2026-11-29"},
		{"2026-11-30 04:15", true, "2026-11-30", "2026-11-29"},
		{"2026-11-30 05:54", true, "2026-11-30", "2026-11-29"},
		{"2026-11-30 05:55", false, "2026-12-01", "2026-11-30"},
		{"2026-11-30 12:00", false, "2026-12-01", "2026-11-30"},
		// clocks go forward 01:00 GMT -> 02:00 BST on 2026-03-29
		{"2026-03-28 23:30", true, "2026-03-29", "2026-03-28"},
		{"2026-03-29 03:00", true, "2026-03-29", "2026-03-28"},
		{"2026-03-29 06:00", false, "2026-03-30", "2026-03-29"},
		// clocks go back 02:00 BST -> 01:00 GMT on 2026-10-25
		{"2026-10-24 23:30", true, "2026-10-25", "2026-10-24"},
		{"2026-10-25 05:00", true, "2026-10-25", "2026-10-24"},
		{"2026-10-25 22:15", false, "2026-10-26", "2026-10-25"},
	} {
		now := at(loc, c.now)
		if got := w.Contains(now); got != c.contains {
			t.Errorf("%s Contains = %v, want %v", c.now, got, c.contains)
		}
		if got := w.TargetDay(now).Format("2006-01-02"); got != c.targetDay {
			t.Errorf("%s TargetDay = %s, want %s", c.now, got, c.targetDay)
		}
		if got := w.CurrentDay(now).Format("2006-01-02"); got != c.currentDay {
			t.Errorf("%s CurrentDay = %s, want %s", c.now, got, c.currentDay)
		}
	}

	for _, c := range []struct{ day, start, end string }{
		{"2026-11-30", "2026-11-30 05:55", "2026-11-30 23:05"},
		{"2026-07-01", "2026-07-01 05:55", "2026-07-01 23:05"}, // BST: still local wall clock
	} {
		s, e := w.DischargePeriod(at(loc, c.day+" 00:00"))
		if !s.Equal(at(loc, c.start)) || !e.Equal(at(loc, c.end)) {
			t.Errorf("DischargePeriod(%s) = %s - %s, want %s - %s", c.day, s, e, c.start, c.end)
		}
	}
}

// The original default: Economy 7 slot 00:35-07:25 UTC that does not move with BST.
func TestDefaultEconomy7UTC(t *testing.T) {
	loc := london(t)
	withLocal(t, loc)
	w, err := New(0, 35, 7, 25, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if w.CrossesMidnight() {
		t.Fatal("did not want CrossesMidnight")
	}

	for _, c := range []struct {
		now        string
		contains   bool
		targetDay  string
		currentDay string
	}{
		{"2026-11-30 00:15", false, "2026-11-30", "2026-11-29"}, // matches the old 00:15 UTC cron behaviour
		{"2026-11-30 00:40", true, "2026-11-30", "2026-11-29"},
		{"2026-11-30 07:30", false, "2026-12-01", "2026-11-30"},
		{"2026-07-01 01:40", true, "2026-07-01", "2026-06-30"}, // 00:40 UTC
		{"2026-07-01 08:20", true, "2026-07-01", "2026-06-30"}, // 07:20 UTC
		{"2026-07-01 08:30", false, "2026-07-02", "2026-07-01"},
	} {
		now := at(loc, c.now)
		if got := w.Contains(now); got != c.contains {
			t.Errorf("%s Contains = %v, want %v", c.now, got, c.contains)
		}
		if got := w.TargetDay(now).Format("2006-01-02"); got != c.targetDay {
			t.Errorf("%s TargetDay = %s, want %s", c.now, got, c.targetDay)
		}
		if got := w.CurrentDay(now).Format("2006-01-02"); got != c.currentDay {
			t.Errorf("%s CurrentDay = %s, want %s", c.now, got, c.currentDay)
		}
	}

	// the old code simulated 07:30 UTC on the day to 00:30 UTC the next day
	s, e := w.DischargePeriod(at(loc, "2026-07-01 00:00"))
	if !s.Equal(time.Date(2026, 7, 1, 7, 25, 0, 0, time.UTC)) || !e.Equal(time.Date(2026, 7, 2, 0, 35, 0, 0, time.UTC)) {
		t.Errorf("DischargePeriod = %s - %s", s, e)
	}
}

// The add-on's cron spec relies on robfig/cron honouring a CRON_TZ prefix
// over the UTC location the scheduler is created with.
func TestCronTZSpec(t *testing.T) {
	loc := london(t)
	p := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
	sched, err := p.Parse("CRON_TZ=Europe/London 15 22,23,0,1,2,3,4 * * *")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{
		{"2026-11-29 21:00", "2026-11-29 22:15"},
		{"2026-11-30 04:15", "2026-11-30 22:15"},
		{"2026-07-01 21:00", "2026-07-01 22:15"}, // BST: 22:15 local, 21:15 UTC
	} {
		got := sched.Next(at(loc, c[0]).In(time.UTC)).In(loc)
		if !got.Equal(at(loc, c[1])) {
			t.Errorf("Next(%s) = %s, want %s", c[0], got, c[1])
		}
	}
}

func TestEMSSlots(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/London")
	cases := []struct {
		start, end string
		want       []Slot
	}{
		{"23:05", "05:55", []Slot{{"00:00:00", "05:55:00"}, {"23:05:00", "23:59:00"}}},
		{"00:35", "07:25", []Slot{{"00:35:00", "07:25:00"}}},
		{"23:00", "00:00", []Slot{{"23:00:00", "23:59:00"}}},
		{"23:59", "05:00", []Slot{{"00:00:00", "05:00:00"}}},
	}
	for _, c := range cases {
		w, err := Parse(c.start, c.end, loc)
		if err != nil {
			t.Fatal(err)
		}
		got := w.EMSSlots()
		if len(got) != len(c.want) {
			t.Fatalf("%s-%s: got %v, want %v", c.start, c.end, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%s-%s: got %v, want %v", c.start, c.end, got, c.want)
			}
		}
	}
}
