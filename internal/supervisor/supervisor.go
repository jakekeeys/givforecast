package supervisor

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/jakekeeys/givforecast/internal/assist"
	"github.com/jakekeeys/givforecast/internal/chargewindow"
)

const (
	HA_SOC_ENTITY_ID                 = "sensor.battery_soc"
	HA_SOC_TARGET_ENTITY_ID          = "number.givtcp_ems2503039_ems_charge_target_soc_1"
	HA_CHARGE_PERIOD_START_ENTITY_ID = "select.givtcp_ems2503039_ems_charge_start_time_slot_1"
	HA_CHARGE_PERIOD_END_ENTITY_ID   = "select.givtcp_ems2503039_ems_charge_end_time_slot_1"

	//HA_CHARGE_PERIOD_START_OPTION_VALUE = "01:30:00"
	//HA_CHARGE_PERIOD_END_OPTION_VALUE   = "08:30:00"
)

type Supervisor struct {
	cfg    Config
	ctx    context.Context
	hac    *assist.Client
	logger *slog.Logger
}

type Config struct {
	PollInterval time.Duration
	// ChargeWindow is when the supervisor manages charging; it should match
	// the charge period option values below.
	ChargeWindow                   chargewindow.Window
	HAChargePeriodStartOptionValue string
	HAChargePeriodEndOptionValue   string
}

func New(cfg Config, ctx context.Context, hac *assist.Client) (*Supervisor, error) {
	logger := slog.Default().With("component", "supervisor")
	return &Supervisor{
		cfg:    cfg,
		ctx:    ctx,
		hac:    hac,
		logger: logger,
	}, nil
}

func (s *Supervisor) Start() {
	go func() {
		// init charge opts
		err := s.hac.SetSelectOption(HA_CHARGE_PERIOD_END_ENTITY_ID, s.cfg.HAChargePeriodEndOptionValue)
		if err != nil {
			s.logger.Error("failed to set charge period end option", "err", err)
		}
		err = s.hac.SetSelectOption(HA_CHARGE_PERIOD_START_ENTITY_ID, s.cfg.HAChargePeriodStartOptionValue)
		if err != nil {
			s.logger.Error("failed to set charge period start option", "err", err)
		}

		s.logger.Info("starting supervisor", "chargeWindow", s.cfg.ChargeWindow.String())
		err = s.poll()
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

func (s *Supervisor) poll() error {
	if !s.cfg.ChargeWindow.Contains(time.Now()) {
		s.logger.Debug("not in charging period")
		return nil
	}

	state, err := s.getState()
	if err != nil {
		return err
	}
	s.logger.Debug("got state", "state", state)

	switch {
	case state.SOC <= state.Target && !s.chargingEnabled(state):
		err := s.enableCharging()
		if err != nil {
			return err
		}
		s.logger.Info("enabled charging")
	case state.SOC > state.Target && s.chargingEnabled(state):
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

type State struct {
	Target int
	SOC    int
	Start  string
	End    string
}

func (s *Supervisor) chargingEnabled(state *State) bool {
	return !(state.Start == state.End)
}

func (s *Supervisor) enableCharging() error {
	return s.hac.SetSelectOption(HA_CHARGE_PERIOD_END_ENTITY_ID, s.cfg.HAChargePeriodEndOptionValue)
}

func (s *Supervisor) disableCharging() error {
	return s.hac.SetSelectOption(HA_CHARGE_PERIOD_END_ENTITY_ID, s.cfg.HAChargePeriodStartOptionValue)
}

func (s *Supervisor) getState() (*State, error) {
	target, err := s.hac.GetState(HA_SOC_TARGET_ENTITY_ID)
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

	start, err := s.hac.GetState(HA_CHARGE_PERIOD_START_ENTITY_ID)
	if err != nil {
		return nil, err
	}

	end, err := s.hac.GetState(HA_CHARGE_PERIOD_END_ENTITY_ID)
	if err != nil {
		return nil, err
	}

	return &State{
		Target: int(targetFloat),
		SOC:    int(socFloat),
		Start:  start.State,
		End:    end.State,
	}, nil
}
