package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/gin-gonic/gin"
	"github.com/jakekeeys/givforecast/internal/api"
	"github.com/jakekeeys/givforecast/internal/assist"
	"github.com/jakekeeys/givforecast/internal/chargewindow"
	"github.com/jakekeeys/givforecast/internal/forecaster"
	"github.com/jakekeeys/givforecast/internal/givenergy"
	"github.com/jakekeeys/givforecast/internal/givtcp"
	"github.com/jakekeeys/givforecast/internal/solcast"
	"github.com/jakekeeys/givforecast/internal/supervisor"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))
	slog.SetDefault(logger)

	// ponytail: as a Home Assistant app, options arrive in /data/options.json; keys are env var names
	if b, err := os.ReadFile("/data/options.json"); err == nil {
		var opts map[string]any
		if err := json.Unmarshal(b, &opts); err != nil {
			panic(err)
		}
		for k, v := range opts {
			if os.Getenv(k) == "" {
				os.Setenv(k, fmt.Sprint(v))
			}
		}
	}

	r := gin.Default()

	tzl := os.Getenv("TZ_LOCATION")
	if tzl != "" {
		loc, err := time.LoadLocation(tzl)
		if err != nil {
			panic(err)
		}
		time.Local = loc
	}

	// The charge window defaults to the old Economy 7 00:35-07:25 UTC. When the
	// EMS charge slot times are set they define it, as local wall-clock times,
	// which may cross midnight (e.g. EDF GoElectric 23:05-05:55).
	cw, err := chargewindow.New(0, 35, 7, 25, time.UTC)
	if err != nil {
		panic(err)
	}
	if os.Getenv("HA_CHARGE_PERIOD_START_OPTION_VALUE") != "" || os.Getenv("HA_CHARGE_PERIOD_END_OPTION_VALUE") != "" {
		cw, err = chargewindow.Parse(os.Getenv("HA_CHARGE_PERIOD_START_OPTION_VALUE"), os.Getenv("HA_CHARGE_PERIOD_END_OPTION_VALUE"), time.Local)
		if err != nil {
			panic(err)
		}
	}
	slog.Info("charge window", "window", cw.String())

	hac := assist.New(context.Background(), http.DefaultClient, os.Getenv("HA_TOKEN"), os.Getenv("HA_URL"))
	supervisor, err := supervisor.New(supervisor.Config{
		PollInterval:                   60 * time.Second,
		ChargeWindow:                   cw,
		HAChargePeriodStartOptionValue: os.Getenv("HA_CHARGE_PERIOD_START_OPTION_VALUE"),
		HAChargePeriodEndOptionValue:   os.Getenv("HA_CHARGE_PERIOD_END_OPTION_VALUE"),
	}, context.Background(), hac)
	if err != nil {
		panic(err)
	}
	supervisor.Start()

	sc := solcast.NewClient(os.Getenv("SOLCAST_API_KEY"), os.Getenv("SOLCAST_RESOURCE_ID"), os.Getenv("CACHE_DIR"))
	gec := givenergy.NewClient(strings.Split(os.Getenv("GIVENERGY_SERIALS"), ","), os.Getenv("GIVENERGY_API_KEY"), os.Getenv("GIVENERGY_EMS") == "true")
	f := forecaster.New(sc, gec, forecaster.WithChargeWindow(cw))
	gtcpc := givtcp.NewClient()
	s := api.NewServer(f, sc, gtcpc, gec, hac)

	r.GET("/", s.RootHandler)

	r.GET("/forecast", s.ForecastHandler)
	r.GET("/forecast/now", s.ForecastNowHandler)
	r.GET("/forecast/config", s.ConfigHandler)
	r.PUT("/forecast/config", s.SetConfigHandler)
	r.PUT("/forecast/config/consumptionaverage", s.SetConsumptionAverage)
	r.PUT("/forecast/config/batteryupper", s.SetBatteryUpper)
	r.PUT("/forecast/config/batterylower", s.SetBatteryLower)
	r.PUT("/forecast/config/automatictargets", s.SetAutomaticTargets)

	r.POST("/givtcp/chargetarget", s.UpdateChargeTargetHandler)
	r.PUT("/givtcp/chargetarget", s.SetChargeTargetHandler)

	r.POST("/soclast/forecast", s.UpdateForecastDataHandler)
	r.PUT("/solcast/forecast", s.SetForecastDataHandler)
	r.GET("/solcast/forecast", s.GetForecastDataHandler)
	//r.POST("/solcast/actuals", s.SubmitSolarActualsHandler)

	//r.POST("/givenergy/consumptionaverages", s.UpdateConsumptionAveragesHandler)
	//r.GET("/givenergy/consumptionaverages", s.GetConsumptionAveragesHandler)
	//r.PUT("/givenergy/consumptionaverages", s.SetConsumptionAveragesHandler)
	//r.GET("/givenergy/batterydata", s.GetBatteryDataHandler)

	// todo post actual measurements production measurement from ge to solcast

	// UPDATE_TARGET_CRON is in UTC unless it starts with CRON_TZ=, e.g.
	// "CRON_TZ=Europe/London 15 22,23,0-4 * * *" for a window from 23:05 local.
	c := cron.New(cron.WithLocation(time.UTC))

	uc := os.Getenv("UPDATE_TARGET_CRON")
	if uc != "" {
		_, err := c.AddFunc(uc, func() {
			err := s.UpdateChargeTarget()
			if err != nil {
				println(fmt.Errorf("err updating charge target: %w", err).Error())
			}
		})
		if err != nil {
			panic(fmt.Errorf("err scheduling UpdateChargeTarget: %w", err))
		}
	}

	//ss := os.Getenv("SUBMIT_SOLAR_CRON")
	//if ss != "" {
	//	_, err := c.AddFunc(ss, func() {
	//		err := s.SubmitSolarActuals()
	//		if err != nil {
	//			println(fmt.Errorf("err submitting solar measurements: %w", err).Error())
	//		}
	//	})
	//	if err != nil {
	//		panic(fmt.Errorf("err scheduling UpdateChargeTarget: %w", err))
	//	}
	//}

	c.Start()

	err = r.Run(":8080")
	if err != nil {
		panic(err)
	}
}
