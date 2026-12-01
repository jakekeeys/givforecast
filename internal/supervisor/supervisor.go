package supervisor

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jakekeeys/givforecast/internal/assist"
	"github.com/jakekeeys/givforecast/internal/chargewindow"
)

const (
	HA_SOC_ENTITY_ID = "sensor.battery_soc"

	haEntityPrefix = "givtcp_ems2503039_ems_charge"

	// managedSlots is how many EMS charge slots givforecast owns, from slot 1.
	// A window that crosses midnight needs two; with one, slot 2 is cleared.
	managedSlots = 2

	// disabledSlotTime clears an EMS slot: start and end both 00:00.
	disabledSlotTime = "00:00:00"

	// GivTCP changes a select entity only once the EMS has accepted the
	// write; a failed write (e.g. a Modbus timeout) leaves the old value, even
	// though Home Assistant's service call succeeds. The entity state is
	// therefore the read-back for a slot write.
	defaultSettleTimeout = 90 * time.Second
	defaultSettlePoll    = 5 * time.Second
)

func startEntityID(slot int) string {
	return fmt.Sprintf("select.%s_start_time_slot_%d", haEntityPrefix, slot)
}

func endEntityID(slot int) string {
	return fmt.Sprintf("select.%s_end_time_slot_%d", haEntityPrefix, slot)
}

func targetEntityID(slot int) string {
	return fmt.Sprintf("number.%s_target_soc_%d", haEntityPrefix, slot)
}

// ChargeTargetEntityIDs returns the charge target SOC entities of the EMS
// slots the window uses; the forecast target is written to each of them.
func ChargeTargetEntityIDs(w chargewindow.Window) []string {
	var ids []string
	for i := range w.EMSSlots() {
		ids = append(ids, targetEntityID(i+1))
	}
	return ids
}

type Supervisor struct {
	cfg    Config
	slots  []chargewindow.Slot
	ctx    context.Context
	hac    *assist.Client
	logger *slog.Logger
	now    func() time.Time

	// slotsReady is set once initSlots has written and read back every
	// managed slot. Until then charging is not touched.
	slotsReady bool
	// settleTimeout is how long a slot write may take to show in Home
	// Assistant; settlePoll is how often it is re-read meanwhile.
	settleTimeout time.Duration
	settlePoll    time.Duration
}

type Config struct {
	PollInterval time.Duration
	// ChargeWindow is when the supervisor manages charging. It is written to
	// the EMS as one slot, or two when it crosses midnight.
	ChargeWindow chargewindow.Window
}

func New(cfg Config, ctx context.Context, hac *assist.Client) (*Supervisor, error) {
	logger := slog.Default().With("component", "supervisor")
	slots := cfg.ChargeWindow.EMSSlots()
	if len(slots) == 0 || len(slots) > managedSlots {
		return nil, fmt.Errorf("charge window %s needs %d EMS slots, want 1-%d", cfg.ChargeWindow, len(slots), managedSlots)
	}
	return &Supervisor{
		cfg:    cfg,
		slots:  slots,
		ctx:    ctx,
		hac:    hac,
		logger: logger,
		now:    time.Now,

		settleTimeout: defaultSettleTimeout,
		settlePoll:    defaultSettlePoll,
	}, nil
}

func (s *Supervisor) Start() {
	go func() {
		s.logger.Info("starting supervisor", "chargeWindow", s.cfg.ChargeWindow.String(), "emsSlots", fmt.Sprint(s.slots))
		s.tick()
		for {
			select {
			case <-time.After(s.cfg.PollInterval):
				s.tick()
			case <-s.ctx.Done():
				return
			}
		}
	}()
}

// tick sets the EMS slots if they are not set yet, then polls. Charging is
// only managed once every slot has been written and read back, so a failed
// slot write is retried on the next tick instead of being built upon.
func (s *Supervisor) tick() {
	if !s.slotsReady {
		if err := s.initSlots(); err != nil {
			s.logger.Error("failed to set EMS charge slots; charge control paused, retrying next poll", "err", err)
			return
		}
		s.slotsReady = true
		s.logger.Info("EMS charge slots set", "emsSlots", fmt.Sprint(s.slots))
	}
	if err := s.poll(); err != nil {
		s.logger.Error("failed to poll", "err", err)
	}
}

// initSlots writes the window's slot times to the EMS and clears any managed
// slot the window does not use. Every write is read back before the next one,
// writes are ordered so that a half-written slot is never active outside its
// target (see planSlotWrites), and it stops at the first write that fails.
func (s *Supervisor) initSlots() error {
	for i := 1; i <= managedSlots; i++ {
		want := chargewindow.Slot{Start: disabledSlotTime, End: disabledSlotTime}
		if i <= len(s.slots) {
			want = s.slots[i-1]
		}
		if err := s.setSlot(i, want); err != nil {
			return fmt.Errorf("slot %d: %w", i, err)
		}
	}
	return nil
}

func (s *Supervisor) setSlot(slot int, want chargewindow.Slot) error {
	start, err := s.hac.GetState(startEntityID(slot))
	if err != nil {
		return err
	}
	end, err := s.hac.GetState(endEntityID(slot))
	if err != nil {
		return err
	}
	cur := chargewindow.Slot{Start: start.State, End: end.State}
	writes, err := planSlotWrites(cur, want)
	if err != nil {
		return err
	}
	for _, w := range writes {
		id := startEntityID(slot)
		if w.end {
			id = endEntityID(slot)
		}
		if err := s.setSelectVerified(id, w.value); err != nil {
			return err
		}
	}
	if len(writes) > 0 {
		s.logger.Info("set EMS charge slot", "slot", slot, "from", fmt.Sprint(cur), "to", fmt.Sprint(want))
	}
	return nil
}

// setSelectVerified sets a select entity and waits until Home Assistant
// shows the new value.
func (s *Supervisor) setSelectVerified(entityID, option string) error {
	if err := s.hac.SetSelectOption(entityID, option); err != nil {
		return err
	}
	deadline := time.Now().Add(s.settleTimeout)
	last := ""
	for {
		st, err := s.hac.GetState(entityID)
		if err == nil {
			last = st.State
			if last == option {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s still %q %s after setting %q; the EMS write probably failed (check the GivTCP log)", entityID, last, s.settleTimeout, option)
		}
		select {
		case <-time.After(s.settlePoll):
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
}

type slotWrite struct {
	end   bool // false: start time
	value string
}

// planSlotWrites orders the writes that take an EMS slot from cur to want so
// that each slot state on the way is either inactive or inside want. If a
// write then fails, the slot cannot be left charging outside the window, as a
// half-applied clear of 23:05-23:59 to 00:00-00:00 (00:00-23:59) would. The
// EMS charges only in a slot whose start is before its end; it ignores one
// that crosses midnight.
func planSlotWrites(cur, want chargewindow.Slot) ([]slotWrite, error) {
	cs, err := chargewindow.ClockMinutes(cur.Start)
	if err != nil {
		return nil, fmt.Errorf("current start: %w", err)
	}
	ce, err := chargewindow.ClockMinutes(cur.End)
	if err != nil {
		return nil, fmt.Errorf("current end: %w", err)
	}
	ws, err := chargewindow.ClockMinutes(want.Start)
	if err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	we, err := chargewindow.ClockMinutes(want.End)
	if err != nil {
		return nil, fmt.Errorf("end: %w", err)
	}
	safe := func(start, end int) bool {
		return start >= end || (ws < we && start >= ws && end <= we)
	}
	setStart := slotWrite{value: want.Start}
	setEnd := slotWrite{end: true, value: want.End}
	switch {
	case cur == want:
		return nil, nil
	case cur.Start == want.Start:
		return []slotWrite{setEnd}, nil
	case cur.End == want.End:
		return []slotWrite{setStart}, nil
	case safe(ws, ce):
		return []slotWrite{setStart, setEnd}, nil
	case safe(cs, we):
		return []slotWrite{setEnd, setStart}, nil
	}
	// Neither order is safe directly: turn the slot off (end = start) first.
	// From (cs, cs) one of the two orders always is.
	off := slotWrite{end: true, value: cur.Start}
	if safe(ws, cs) {
		return []slotWrite{off, setStart, setEnd}, nil
	}
	return []slotWrite{off, setEnd, setStart}, nil
}

func (s *Supervisor) poll() error {
	if !s.cfg.ChargeWindow.Contains(s.now()) {
		s.logger.Debug("not in charging period")
		return nil
	}

	state, err := s.getState()
	if err != nil {
		return err
	}
	s.logger.Debug("got state", "state", state)

	// Stopping or restarting charging only moves end times. On a slot whose
	// start is not the configured one that could open a charge period outside
	// the window (e.g. start 00:00 with end 23:59), so re-set the slots first.
	for i, sl := range state.Slots {
		if sl.Start != s.slots[i].Start {
			s.slotsReady = false
			return fmt.Errorf("EMS charge slot %d starts at %s, not %s; re-setting the slots before managing charging", i+1, sl.Start, s.slots[i].Start)
		}
	}

	enabled := s.enabledSlots(state)
	switch {
	case state.SOC <= state.Target && enabled < len(s.slots):
		err := s.enableCharging()
		if err != nil {
			return err
		}
		s.logger.Info("enabled charging")
	case state.SOC > state.Target && enabled > 0:
		// debounce
		if !(state.SOC > state.Target+2) {
			s.logger.Debug("waiting for soc to exceed target+threshold before disabling charging")
			return nil
		}

		err := s.disableCharging()
		if err != nil {
			return err
		}
		s.logger.Info("disabled charging")
	default:
		s.logger.Debug("no action required")
	}

	return nil
}

type SlotState struct {
	Start string
	End   string
}

type State struct {
	Target int
	SOC    int
	Slots  []SlotState
}

// enabledSlots counts the window's slots that can charge (start != end).
func (s *Supervisor) enabledSlots(state *State) int {
	n := 0
	for _, sl := range state.Slots {
		if sl.Start != sl.End {
			n++
		}
	}
	return n
}

// enableCharging restores every slot's end time.
func (s *Supervisor) enableCharging() error {
	for i, sl := range s.slots {
		if err := s.hac.SetSelectOption(endEntityID(i+1), sl.End); err != nil {
			return err
		}
	}
	return nil
}

// disableCharging sets every slot's end to its start, so no slot charges.
func (s *Supervisor) disableCharging() error {
	for i, sl := range s.slots {
		if err := s.hac.SetSelectOption(endEntityID(i+1), sl.Start); err != nil {
			return err
		}
	}
	return nil
}

func (s *Supervisor) getState() (*State, error) {
	target, err := s.hac.GetState(targetEntityID(1))
	if err != nil {
		return nil, err
	}
	targetFloat, err := strconv.ParseFloat(target.State, 64)
	if err != nil {
		return nil, err
	}

	soc, err := s.hac.GetState(HA_SOC_ENTITY_ID)
	if err != nil {
		return nil, err
	}
	socFloat, err := strconv.ParseFloat(soc.State, 64)
	if err != nil {
		return nil, err
	}

	state := &State{
		Target: int(targetFloat),
		SOC:    int(socFloat),
	}
	for i := range s.slots {
		start, err := s.hac.GetState(startEntityID(i + 1))
		if err != nil {
			return nil, err
		}
		end, err := s.hac.GetState(endEntityID(i + 1))
		if err != nil {
			return nil, err
		}
		state.Slots = append(state.Slots, SlotState{Start: start.State, End: end.State})
	}
	return state, nil
}
