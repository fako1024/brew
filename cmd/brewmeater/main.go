package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/fako1024/brew"
	"github.com/fako1024/brew/db"
	"github.com/fako1024/brew/internal/brewapp"
	"github.com/fako1024/brew/scanner"
	"github.com/fako1024/btmeater"
	"github.com/fako1024/btscale/pkg/felicita"
	"github.com/fako1024/btscale/pkg/scale"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
)

type config struct {
	scaleBuzzerSetting string
	meaterPrefix       string
	brewapp.Config
}

const (
	meaterTTL = 15 * time.Minute
)

var (
	scaleBatteryLevel = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "coffee_scale_battery_level",
		Help: "The coffee scale battery level",
	})
	meaterTemperatureTip = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "meater_temperature_tip",
		Help: "The temperature of the Meater core temperature probe (tip)",
	}, []string{
		"device_id",
	})
	meaterTemperatureAmbient = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "meater_temperature_ambient",
		Help: "The temperature of the Meater core temperature probe (ambient)",
	}, []string{
		"device_id",
	})
	meaterBatteryLevel = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "meater_battery_level",
		Help: "The battery level of the Meater core temperature probe",
	}, []string{
		"device_id",
	})
)

func parseConfig(flags *flag.FlagSet, args []string) (config, error) {
	var cfg config

	flags.StringVar(&cfg.scaleBuzzerSetting, "force-scale-buzzer", "", "Scale touch buzzer on connection: ON, OFF or empty to leave unchanged")
	flags.StringVar(&cfg.meaterPrefix, "mqttMeaterPrefix", "ble/meater", "Home Assistant MEATER MQTT topic prefix without trailing slash")

	err := cfg.Parse(flags, args, ":8080")

	return cfg, err
}

func main() {
	cfg, err := parseConfig(flag.CommandLine, os.Args[1:])
	if err == nil {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		err = run(ctx, cfg)

		stop()
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func meaterConfig(opts felicita.MQTTConfig, prefix string) btmeater.MQTTConfig {
	// MQTT brokers evict the previous session when a client ID is reused.
	// Leave both empty for independently generated IDs.
	id := opts.ClientID
	if id != "" {
		id += "-meater"
	}

	return btmeater.MQTTConfig{
		BrokerURL: opts.BrokerURL, TopicPrefix: prefix, ClientID: id,
		Username: opts.Username, Password: opts.Password, CAFile: opts.CAFile,
	}
}

func run(ctx context.Context, cfg config) (err error) {
	opts, err := cfg.MQTTConfig()
	if err != nil {
		return err
	}

	if opts.TopicPrefix == "" {
		opts.TopicPrefix = "ble/felicita"
	}

	if cfg.meaterPrefix == "" || cfg.meaterPrefix == opts.TopicPrefix {
		return errors.New("-mqttMeaterPrefix must be nonempty and distinct from -mqttPrefix")
	}

	logger := scale.NewDefaultLogger(cfg.Debug)

	s, cleanup, err := brewapp.OpenMQTT(opts, logger, felicita.BuzzerSetting(cfg.scaleBuzzerSetting))
	if err != nil {
		return fmt.Errorf("initialize MQTT scale: %w", err)
	}

	m, err := btmeater.New(btmeater.WithMQTT(meaterConfig(opts, cfg.meaterPrefix)), btmeater.WithLogger(logger))
	if err != nil {
		return errors.Join(fmt.Errorf("initialize MQTT MEATER: %w", err), cleanup())
	}
	defer func() { err = errors.Join(err, m.Close()) }()

	m.SetStateChangeHandler(func(st btmeater.ConnectionStatus) {
		logger.Infof("meater state change: %v", st)
	})

	var workers sync.WaitGroup
	defer workers.Wait()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	workers.Go(func() { pollMeater(ctx, m, cfg.meaterPrefix, cfg.Database(), logger) })

	return cfg.Serve(ctx, s, cleanup, logger, fasthttpadaptor.NewFastHTTPHandler(promhttp.Handler()),
		scanner.WithScanCompleteFn(func(_ *brew.Brew, batLevel float64) error {
			scaleBatteryLevel.Set(batLevel)

			return nil
		}),
	)
}

func pollMeater(ctx context.Context, m *btmeater.Meater, prefix string, influxDB db.DB, logger scale.Logger) {
	// ReadData snapshots the latest live sample; the default freshness limit is 15s.
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	var (
		curData *btmeater.DataPoint
		lastID  string
	)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		meaterData, err := m.ReadData()
		if errors.Is(err, btmeater.ErrUnavailable) {
			if curData != nil && time.Since(curData.TimeStamp) > meaterTTL {
				removeMetrics(lastID)

				curData = nil
			}

			continue
		}

		if err != nil {
			logger.Errorf("failed to get Meater data: %s", err)
			continue
		}

		if curData != nil && curData.TimeStamp.Equal(meaterData.TimeStamp) {
			continue
		}

		meaterID := m.ProbeInfo().Model
		if meaterID == "" {
			meaterID = prefix
		}

		if curData != nil && lastID != meaterID {
			removeMetrics(lastID)

			curData = nil
		}

		battery := m.BatteryLevel()
		meaterBatteryLevel.WithLabelValues(meaterID).Set(battery)

		previous := curData
		curData, lastID = meaterData, meaterID

		if previous != nil && almostEqual(previous.TemperatureAmbient, meaterData.TemperatureAmbient) && almostEqual(previous.TemperatureTip, meaterData.TemperatureTip) {
			continue
		}

		meaterTemperatureTip.WithLabelValues(meaterID).Set(meaterData.TemperatureTip)
		meaterTemperatureAmbient.WithLabelValues(meaterID).Set(meaterData.TemperatureAmbient)

		if err := influxDB.EmitDataPoints("meater", "temp", db.DataPoints{
			{
				TimeStamp: meaterData.TimeStamp,
				Data: map[string]interface{}{
					"tip":     meaterData.TemperatureTip,
					"ambient": meaterData.TemperatureAmbient,
					"bat":     battery,
				},
				Tags: map[string]string{
					"dev": meaterID,
				},
			},
		}); err != nil {
			logger.Errorf("failed to emit meater InfluxDB data: %s", err)
		}
	}
}

func removeMetrics(id string) {
	meaterTemperatureTip.DeleteLabelValues(id)
	meaterTemperatureAmbient.DeleteLabelValues(id)
	meaterBatteryLevel.DeleteLabelValues(id)
}

const float64EqualityThreshold = 1e-9

func almostEqual(a, b float64) bool {
	return math.Abs(a-b) <= float64EqualityThreshold
}
