// Package brewapp shares scale configuration and serving between brew and brewmeater.
package brewapp

import (
	"context"
	"errors"
	"flag"
	"net"
	"time"

	"github.com/fako1024/brew/db/influx"
	"github.com/fako1024/brew/scanner"
	"github.com/fako1024/btscale/pkg/scale"
	"github.com/valyala/fasthttp"
)

type Config struct {
	MQTTBroker, MQTTPrefix, MQTTClientID   string
	MQTTUser, MQTTPasswordFile, MQTTCAFile string
	APIEndpoint                            string

	influxEndpoint string
	influxUser     string
	influxPassword string

	MQTTWriteTimeout  time.Duration
	beansWeightSingle float64
	beansWeightDouble float64
	grindSetting      float64

	Debug bool
}

func (cfg *Config) Parse(flags *flag.FlagSet, args []string, apiDefault string) error {
	flags.StringVar(&cfg.MQTTBroker, "mqttBroker", "", "Required for mqtt: tcp://host:1883 or ssl://host:8883")
	flags.StringVar(&cfg.MQTTPrefix, "mqttPrefix", "ble/felicita", "Home Assistant entry prefix without trailing slash")
	flags.StringVar(&cfg.MQTTClientID, "mqttClientID", "", "MQTT client ID (empty generates a unique ID)")
	flags.StringVar(&cfg.MQTTUser, "mqttUser", "", "MQTT broker username")
	flags.StringVar(&cfg.MQTTPasswordFile, "mqttPasswordFile", "", "MQTT secret file (strip one final LF or CRLF); otherwise use BREW_MQTT_PASSWORD")
	flags.StringVar(&cfg.MQTTCAFile, "mqttCAFile", "", "Additional PEM CA roots for MQTT TLS")
	flags.DurationVar(&cfg.MQTTWriteTimeout, "mqttWriteTimeout", 5*time.Second, "Total deadline per MQTT command")
	flags.StringVar(&cfg.APIEndpoint, "api", apiDefault, "Endpoint for scale API")

	flags.StringVar(&cfg.influxEndpoint, "influxEndpoint", "", "Endpoint for InfluxDB emissions")
	flags.StringVar(&cfg.influxUser, "influxUser", "root", "User for InfluxDB emissions")
	flags.StringVar(&cfg.influxPassword, "influxPassword", "root", "Password for InfluxDB emissions")

	flags.Float64Var(&cfg.beansWeightSingle, "beansWeightSingle", scanner.DefaultSingleShotBeansWeight, "Weight of beans / grounds used for a single shot")
	flags.Float64Var(&cfg.beansWeightDouble, "beansWeightDouble", scanner.DefaultDoubleShotBeansWeight, "Weight of beans / grounds used for a double shot")
	flags.Float64Var(&cfg.grindSetting, "grindSetting", scanner.DefaultGrindSetting, "Relative grinder setting (0.0: Fine -> 1.0: Coarse)")
	flags.BoolVar(&cfg.Debug, "debug", false, "Enable debugging mode (more verbose logging)")

	if err := flags.Parse(args); err != nil {
		return err
	}

	if cfg.influxEndpoint == "" {
		return errors.New("no InfluxDB endpoint specified")
	}

	return nil
}

func (cfg Config) Database() *influx.DB {
	return influx.New(cfg.influxEndpoint, cfg.influxUser, cfg.influxPassword)
}

// Serve takes ownership of scale cleanup, including on listener failure.
func (cfg Config) Serve(ctx context.Context, s scale.Scale, cleanup func() error, logger scale.Logger, metrics fasthttp.RequestHandler, options ...func(*scanner.Scanner)) (err error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	var (
		server *fasthttp.Server
		ln     net.Listener
	)

	served := make(chan error, 1)

	if cfg.APIEndpoint != "" {
		ln, err = net.Listen("tcp", cfg.APIEndpoint)
		if err != nil {
			return errors.Join(err, cleanup())
		}

		server = &fasthttp.Server{Handler: Control(ctx, s, metrics), ReadTimeout: 5 * time.Second}

		go func() { served <- server.Serve(ln) }()
	}

	options = append(options,
		scanner.WithSingleShotBeansWeight(cfg.beansWeightSingle),
		scanner.WithDoubleShotBeansWeight(cfg.beansWeightDouble),
		scanner.WithGrindSetting(cfg.grindSetting),
		scanner.WithLogger(logger),
	)
	scan := scanner.New(s, cfg.Database(), options...)

	scanned := make(chan error, 1)
	go func() { scanned <- scan.RunContext(ctx) }()

	select {
	case <-ctx.Done():
	case err = <-served:
		served = nil
	case err = <-scanned:
		scanned = nil
	}

	stop()

	if ln != nil {
		_ = ln.Close()
	}

	err = errors.Join(err, cleanup())

	if served != nil && server != nil {
		if serveErr := <-served; !errors.Is(serveErr, net.ErrClosed) {
			err = errors.Join(err, serveErr)
		}
	}

	if server != nil {
		// Shutdown drains active requests and closes the already stopped listener.
		if shutdownErr := server.Shutdown(); !errors.Is(shutdownErr, net.ErrClosed) {
			err = errors.Join(err, shutdownErr)
		}
	}

	if scanned != nil {
		err = errors.Join(err, <-scanned)
	}

	return err
}

// btscale/api.New owns an unclosable listener. Keep its one route and error
// convention here so bind failures and shutdown share the scale lifecycle.
func Control(ctx context.Context, s scale.Scale, metrics fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(c *fasthttp.RequestCtx) {
		switch {
		case ctx.Err() != nil:
			c.Error("Shutting down", fasthttp.StatusServiceUnavailable)
		case metrics != nil && string(c.Path()) == "/metrics":
			metrics(c)
		case string(c.Path()) != "/toggle_buzzer":
			c.Error("Not found", fasthttp.StatusNotFound)
		case !c.IsPost():
			c.Error("Method not allowed", fasthttp.StatusMethodNotAllowed)
		default:
			if err := s.ToggleBuzzingOnTouch(); err != nil {
				c.Error(err.Error(), fasthttp.StatusInternalServerError)
			}
		}
	}
}
