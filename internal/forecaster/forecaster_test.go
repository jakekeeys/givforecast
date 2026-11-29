package forecaster

import (
	"testing"
	"time"

	"github.com/jakekeeys/givforecast/internal/chargewindow"
	"github.com/jakekeeys/givforecast/internal/solcast"
)

func testForecaster(t *testing.T, opts ...Option) *Forecaster {
	t.Helper()
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = old })

	// half-hourly solar periods over a few days, 2 kW from 09:00 to 15:00 UTC
	var fcs []solcast.Forecast
	start := time.Date(2026, 6, 29, 0, 30, 0, 0, time.UTC)
	for pe := start; pe.Before(start.AddDate(0, 0, 4)); pe = pe.Add(30 * time.Minute) {
		pv := 0.0
		if h := pe.Hour(); h >= 9 && h < 15 {
			pv = 2
		}
		fcs = append(fcs, solcast.Forecast{PeriodEnd: pe, PvEstimate: pv, Period: "PT30M"})
	}
	for pe := time.Date(2026, 11, 28, 0, 30, 0, 0, time.UTC); pe.Before(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)); pe = pe.Add(30 * time.Minute) {
		fcs = append(fcs, solcast.Forecast{PeriodEnd: pe, PvEstimate: 0, Period: "PT30M"})
	}
	sc := solcast.NewClient("", "", "")
	if err := sc.SetForecast(solcast.ForecastData{Forecasts: fcs}); err != nil {
		t.Fatal(err)
	}

	f := New(sc, nil, opts...)
	f.config.AvgConsumptionKw = 2.5
	f.config.StorageCapacityKwh = 49.2
	f.config.MaxChargeKw = 9
	f.config.MaxDischargeKw = 9
	f.config.BatteryLowerReserve = 10
	return f
}

func TestSimulatedPeriodCrossingMidnight(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/London")
	w, err := chargewindow.Parse("23:05:00", "05:55:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	f := testForecaster(t, WithChargeWindow(w))

	for _, c := range []struct{ day, first, last string }{
		{"2026-11-30", "2026-11-30T06:30:00Z", "2026-11-30T23:00:00Z"},
		{"2026-06-30", "2026-06-30T06:30:00+01:00", "2026-06-30T23:00:00+01:00"},
	} {
		day, _ := time.ParseInLocation("2006-01-02", c.day, time.Local)
		fc, err := f.Forecast(day)
		if err != nil {
			t.Fatal(err)
		}
		if len(fc.Forecasts) == 0 {
			t.Fatalf("%s: no forecast periods", c.day)
		}
		first, last := fc.Forecasts[0].PeriodEnd, fc.Forecasts[len(fc.Forecasts)-1].PeriodEnd
		wantFirst, _ := time.Parse(time.RFC3339, c.first)
		wantLast, _ := time.Parse(time.RFC3339, c.last)
		if !first.Equal(wantFirst) || !last.Equal(wantLast) {
			t.Errorf("%s: simulated %s - %s, want %s - %s", c.day, first, last, wantFirst, wantLast)
		}
		// 06:00-23:00 is 34 half hours
		if len(fc.Forecasts) != 34 {
			t.Errorf("%s: %d periods, want 34", c.day, len(fc.Forecasts))
		}
		if fc.RecommendedChargeTarget <= 10 || fc.RecommendedChargeTarget > 100 {
			t.Errorf("%s: target %.1f out of range", c.day, fc.RecommendedChargeTarget)
		}
	}
}

// Without a configured window the simulation keeps the old Economy 7 range:
// 07:30 UTC to 00:30 UTC the next day.
func TestSimulatedPeriodDefault(t *testing.T) {
	f := testForecaster(t)
	day, _ := time.ParseInLocation("2006-01-02", "2026-06-30", time.Local)
	fc, err := f.Forecast(day)
	if err != nil {
		t.Fatal(err)
	}
	first, last := fc.Forecasts[0].PeriodEnd, fc.Forecasts[len(fc.Forecasts)-1].PeriodEnd
	if !first.Equal(time.Date(2026, 6, 30, 8, 0, 0, 0, time.UTC)) || !last.Equal(time.Date(2026, 7, 1, 0, 30, 0, 0, time.UTC)) {
		t.Errorf("simulated %s - %s", first.UTC(), last.UTC())
	}
}

func TestForecastNowCrossingMidnight(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/London")
	w, err := chargewindow.Parse("23:05:00", "05:55:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	f := testForecaster(t, WithChargeWindow(w))

	// in the window: reports the target, period ending at 05:55 next morning
	now := time.Date(2026, 11, 29, 23, 30, 0, 0, loc)
	fn, err := f.ForecastNow(now)
	if err != nil {
		t.Fatal(err)
	}
	if !fn.PeriodEnd.Equal(time.Date(2026, 11, 30, 5, 55, 0, 0, loc)) {
		t.Errorf("in window: PeriodEnd %s", fn.PeriodEnd)
	}

	// in the evening before the window: today's discharge period
	now = time.Date(2026, 11, 30, 22, 10, 0, 0, loc)
	fn, err = f.ForecastNow(now)
	if err != nil {
		t.Fatal(err)
	}
	if !fn.PeriodEnd.Equal(time.Date(2026, 11, 30, 22, 30, 0, 0, loc)) {
		t.Errorf("evening: PeriodEnd %s", fn.PeriodEnd)
	}
}
