package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jakekeeys/givforecast/internal/assist"
	"github.com/jakekeeys/givforecast/internal/chargewindow"
)

// fakeHA is a minimal Home Assistant state store for states and the
// select_option / number set_value services.
type fakeHA struct {
	mu     sync.Mutex
	states map[string]string
	// drop lists select entities whose writes are accepted but never applied,
	// like a GivTCP write that times out talking to the EMS.
	drop   map[string]bool
	writes []string
}

func (f *fakeHA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/states/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/states/")
		v, ok := f.states[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"entity_id": id, "state": v})
	case r.URL.Path == "/api/services/select/select_option":
		var b struct {
			EntityID string `json:"entity_id"`
			Option   string `json:"option"`
		}
		json.NewDecoder(r.Body).Decode(&b)
		f.writes = append(f.writes, b.EntityID+"="+b.Option)
		if !f.drop[b.EntityID] {
			f.states[b.EntityID] = b.Option
		}
		w.Write([]byte("[]"))
	case r.URL.Path == "/api/services/number/set_value":
		var b struct {
			EntityID string `json:"entity_id"`
			Value    string `json:"value"`
		}
		json.NewDecoder(r.Body).Decode(&b)
		f.states[b.EntityID] = b.Value
		w.Write([]byte("[]"))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeHA) get(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.states[id]
}

func (f *fakeHA) setDrop(id string, drop bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drop[id] = drop
}

func (f *fakeHA) writeLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

func (f *fakeHA) set(id, v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[id] = v
}

func newTest(t *testing.T, start, end string) (*Supervisor, *fakeHA) {
	t.Helper()
	loc, _ := time.LoadLocation("Europe/London")
	w, err := chargewindow.Parse(start, end, loc)
	if err != nil {
		t.Fatal(err)
	}
	ha := &fakeHA{drop: map[string]bool{}, states: map[string]string{
		HA_SOC_ENTITY_ID:  "30",
		targetEntityID(1): "100", targetEntityID(2): "100",
		startEntityID(1): "11:11:00", endEntityID(1): "12:12:00",
		startEntityID(2): "13:13:00", endEntityID(2): "14:14:00",
	}}
	srv := httptest.NewServer(ha)
	t.Cleanup(srv.Close)
	s, err := New(Config{PollInterval: time.Hour, ChargeWindow: w}, context.Background(), assist.New(context.Background(), srv.Client(), "token", srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	s.settleTimeout = 50 * time.Millisecond
	s.settlePoll = 5 * time.Millisecond
	return s, ha
}

func mustInit(t *testing.T, s *Supervisor) {
	t.Helper()
	if err := s.initSlots(); err != nil {
		t.Fatal(err)
	}
	s.slotsReady = true
}

func at(t *testing.T, s *Supervisor, clock string) {
	t.Helper()
	loc, _ := time.LoadLocation("Europe/London")
	tm, err := time.ParseInLocation("2006-01-02 15:04", "2026-11-30 "+clock, loc)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return tm }
}

func expect(t *testing.T, ha *fakeHA, want map[string]string) {
	t.Helper()
	for id, v := range want {
		if got := ha.get(id); got != v {
			t.Errorf("%s = %q, want %q", id, got, v)
		}
	}
}

func TestMidnightWindowSplitsIntoTwoSlots(t *testing.T) {
	s, ha := newTest(t, "23:05:00", "05:55:00")
	mustInit(t, s)
	expect(t, ha, map[string]string{
		startEntityID(1): "00:00:00", endEntityID(1): "05:55:00",
		startEntityID(2): "23:05:00", endEntityID(2): "23:59:00",
	})

	// SOC above target in the evening: both slots stop.
	ha.set(targetEntityID(1), "40")
	ha.set(HA_SOC_ENTITY_ID, "45")
	at(t, s, "23:30")
	if err := s.poll(); err != nil {
		t.Fatal(err)
	}
	expect(t, ha, map[string]string{endEntityID(1): "00:00:00", endEntityID(2): "23:05:00"})

	// SOC drops back under target after midnight: both slots restored.
	ha.set(HA_SOC_ENTITY_ID, "38")
	at(t, s, "02:00")
	if err := s.poll(); err != nil {
		t.Fatal(err)
	}
	expect(t, ha, map[string]string{endEntityID(1): "05:55:00", endEntityID(2): "23:59:00"})

	// Outside the window nothing is touched.
	ha.set(HA_SOC_ENTITY_ID, "90")
	at(t, s, "12:00")
	if err := s.poll(); err != nil {
		t.Fatal(err)
	}
	expect(t, ha, map[string]string{endEntityID(1): "05:55:00", endEntityID(2): "23:59:00"})
}

func TestPartlyDisabledSlotsAreReEnabled(t *testing.T) {
	s, ha := newTest(t, "23:05:00", "05:55:00")
	mustInit(t, s)
	ha.set(endEntityID(2), "23:05:00") // slot 2 stopped, slot 1 still on
	at(t, s, "23:20")
	if err := s.poll(); err != nil {
		t.Fatal(err)
	}
	expect(t, ha, map[string]string{endEntityID(1): "05:55:00", endEntityID(2): "23:59:00"})
}

func TestSameDayWindowClearsSlotTwo(t *testing.T) {
	s, ha := newTest(t, "00:35:00", "07:25:00")
	mustInit(t, s)
	expect(t, ha, map[string]string{
		startEntityID(1): "00:35:00", endEntityID(1): "07:25:00",
		startEntityID(2): "00:00:00", endEntityID(2): "00:00:00",
	})
	if got := ChargeTargetEntityIDs(s.cfg.ChargeWindow); len(got) != 1 || got[0] != targetEntityID(1) {
		t.Fatalf("target entities = %v", got)
	}
}

func TestChargeTargetEntitiesForMidnightWindow(t *testing.T) {
	s, _ := newTest(t, "23:05:00", "05:55:00")
	got := ChargeTargetEntityIDs(s.cfg.ChargeWindow)
	if len(got) != 2 || got[0] != targetEntityID(1) || got[1] != targetEntityID(2) {
		t.Fatalf("target entities = %v", got)
	}
}

func clk(m int) string { return fmt.Sprintf("%02d:%02d:00", m/60, m%60) }

// Every plan, for every pair of slot states on a grid, ends at the wanted
// slot and never passes through a state that charges outside it.
func TestPlanSlotWritesNeverActivatesOutsideTarget(t *testing.T) {
	grid := []int{0, 35, 120, 240, 355, 360, 445, 600, 720, 900, 1080, 1260, 1385, 1439}
	active := func(s, e int) bool { return s < e }
	for _, cs := range grid {
		for _, ce := range grid {
			for _, ws := range grid {
				for _, we := range grid {
					if ws > we || (ws == we && ws != 0) {
						continue // wanted slots are inactive 00:00-00:00 or start < end
					}
					cur := chargewindow.Slot{Start: clk(cs), End: clk(ce)}
					want := chargewindow.Slot{Start: clk(ws), End: clk(we)}
					plan, err := planSlotWrites(cur, want)
					if err != nil {
						t.Fatal(err)
					}
					s, e := cs, ce
					for i, w := range plan {
						v, _ := chargewindow.ClockMinutes(w.value)
						if w.end {
							e = v
						} else {
							s = v
						}
						if i < len(plan)-1 && active(s, e) && !(active(ws, we) && s >= ws && e <= we) {
							t.Fatalf("%v -> %v: step %d leaves %s-%s active outside the target (plan %v)", cur, want, i+1, clk(s), clk(e), plan)
						}
					}
					if clk(s) != want.Start || clk(e) != want.End {
						t.Fatalf("%v -> %v: plan %v ends at %s-%s", cur, want, plan, clk(s), clk(e))
					}
				}
			}
		}
	}
}

func TestPlanSlotWritesForTariffSwitches(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cur, want chargewindow.Slot
		plan      []slotWrite
	}{
		{"clear GoElectric evening slot", chargewindow.Slot{Start: "23:05:00", End: "23:59:00"}, chargewindow.Slot{Start: "00:00:00", End: "00:00:00"},
			[]slotWrite{{true, "00:00:00"}, {false, "00:00:00"}}},
		{"Economy 7 to GoElectric slot 1", chargewindow.Slot{Start: "00:35:00", End: "07:25:00"}, chargewindow.Slot{Start: "00:00:00", End: "05:55:00"},
			[]slotWrite{{true, "05:55:00"}, {false, "00:00:00"}}},
		{"GoElectric evening slot from cleared", chargewindow.Slot{Start: "00:00:00", End: "00:00:00"}, chargewindow.Slot{Start: "23:05:00", End: "23:59:00"},
			[]slotWrite{{false, "23:05:00"}, {true, "23:59:00"}}},
		{"GoElectric to Economy 7 slot 1", chargewindow.Slot{Start: "00:00:00", End: "05:55:00"}, chargewindow.Slot{Start: "00:35:00", End: "07:25:00"},
			[]slotWrite{{false, "00:35:00"}, {true, "07:25:00"}}},
		{"already set", chargewindow.Slot{Start: "00:35:00", End: "07:25:00"}, chargewindow.Slot{Start: "00:35:00", End: "07:25:00"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planSlotWrites(tc.cur, tc.want)
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.plan) {
				t.Fatalf("plan = %v, want %v", got, tc.plan)
			}
		})
	}
}

// The 2026-12-01 case: GivTCP times out writing slot 2's end. The start must
// not be written after it, or slot 2 becomes 00:00-23:59 and charges all day.
func TestFailedSlotWriteStopsBeforeOpeningAllDaySlot(t *testing.T) {
	s, ha := newTest(t, "00:35:00", "07:25:00")
	ha.set(startEntityID(2), "23:05:00")
	ha.set(endEntityID(2), "23:59:00")
	ha.setDrop(endEntityID(2), true)
	err := s.initSlots()
	if err == nil || !strings.Contains(err.Error(), "slot 2") {
		t.Fatalf("initSlots err = %v, want a slot 2 failure", err)
	}
	expect(t, ha, map[string]string{
		startEntityID(1): "00:35:00", endEntityID(1): "07:25:00",
		startEntityID(2): "23:05:00", endEntityID(2): "23:59:00",
	})
	for _, w := range ha.writeLog() {
		if strings.HasPrefix(w, startEntityID(2)) {
			t.Fatalf("slot 2 start written after its end failed: %v", ha.writeLog())
		}
	}
}

func TestChargingIsNotManagedUntilSlotsAreSet(t *testing.T) {
	s, ha := newTest(t, "23:05:00", "05:55:00")
	ha.set(targetEntityID(1), "40")
	ha.set(HA_SOC_ENTITY_ID, "45")
	at(t, s, "23:30")
	ha.setDrop(endEntityID(1), true)

	s.tick()
	if s.slotsReady {
		t.Fatal("slotsReady after a failed slot write")
	}
	expect(t, ha, map[string]string{endEntityID(1): "12:12:00", startEntityID(1): "11:11:00", endEntityID(2): "14:14:00"})

	// The EMS accepts writes again: the next tick sets the slots, then stops
	// charging because SOC is above target.
	ha.setDrop(endEntityID(1), false)
	s.tick()
	if !s.slotsReady {
		t.Fatal("slots not ready after a successful retry")
	}
	expect(t, ha, map[string]string{
		startEntityID(1): "00:00:00", endEntityID(1): "00:00:00",
		startEntityID(2): "23:05:00", endEntityID(2): "23:05:00",
	})
}

// If a slot start has been changed by hand, restoring its end could open a
// charge period outside the window, so the supervisor re-sets the slots
// instead.
func TestDriftedSlotStartIsReSetNotExtended(t *testing.T) {
	s, ha := newTest(t, "23:05:00", "05:55:00")
	mustInit(t, s)
	ha.set(startEntityID(2), "00:00:00")
	ha.set(endEntityID(2), "00:00:00")
	at(t, s, "23:20")
	if err := s.poll(); err == nil {
		t.Fatal("poll accepted a drifted slot start")
	}
	expect(t, ha, map[string]string{startEntityID(2): "00:00:00", endEntityID(2): "00:00:00"})

	s.tick()
	expect(t, ha, map[string]string{startEntityID(2): "23:05:00", endEntityID(2): "23:59:00"})
}
