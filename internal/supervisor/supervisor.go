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
	}, nil
}

func (s *Supervisor) Start() {
	go func() {
		s.initSlots()

		s.logger.Info("starting supervisor", "chargeWindow", s.cfg.ChargeWindow.String(), "emsSlots", fmt.Sprint(s.slots))
		err := s.poll()
		if err != nil {
			s.logger.Error("failed to poll", "err", err)
		}
		for {
			select {
			case <-time.After(s.cfg.PollInterval):
				err := s.poll()
				if err != nil {
					s.logger.Error("failed to poll", "err", err)
				}
			case <-s.ctx.Done():
				return
			}
		}
	}()
}

// initSlots writes the window's slot times to the EMS and clears any managed
// slot the window does not use.
func (s *Supervisor) initSlots() {
	for i := 1; i <= managedSlots; i++ {
		start, end := disabledSlotTime, disabledSlotTime
		if i <= len(s.slots) {
			start, end = s.slots[i-1].Start, s.slots[i-1].End
		}
		if err := s.hac.SetSelectOption(endEntityID(i), end); err != nil {
			s.logger.Error("failed to set charge slot end", "slot", i, "err", err)
		}
		if err := s.hac.SetSelectOption(startEntityID(i), start); err != nil {
			s.logger.Error("failed to set charge slot start", "slot", i, "err", err)
		}
	}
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
