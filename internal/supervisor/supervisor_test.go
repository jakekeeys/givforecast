package supervisor

import (
	"context"
	"encoding/json"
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
		f.states[b.EntityID] = b.Option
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
	ha := &fakeHA{states: map[string]string{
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
	return s, ha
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
	s.initSlots()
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
	s.initSlots()
	ha.set(endEntityID(2), "23:05:00") // slot 2 stopped, slot 1 still on
	at(t, s, "23:20")
	if err := s.poll(); err != nil {
		t.Fatal(err)
	}
	expect(t, ha, map[string]string{endEntityID(1): "05:55:00", endEntityID(2): "23:59:00"})
}

func TestSameDayWindowClearsSlotTwo(t *testing.T) {
	s, ha := newTest(t, "00:35:00", "07:25:00")
	s.initSlots()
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
