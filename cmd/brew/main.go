package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/fako1024/brew/internal/brewapp"
	"github.com/fako1024/btscale/pkg/felicita"
	"github.com/fako1024/btscale/pkg/scale"
	"github.com/fako1024/gatt"
)

type config struct {
	transport string
	brewapp.Config
}

func parseConfig(flags *flag.FlagSet, args []string) (config, error) {
	var cfg config

	flags.StringVar(&cfg.transport, "transport", "gatt", "Scale transport: gatt or mqtt")

	err := cfg.Parse(flags, args, ":8099")

	return cfg, err
}

func main() {
	cfg, err := parseConfig(flag.CommandLine, os.Args[1:])
	if err == nil {
		err = run(cfg)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(cfg config) error {
	logger := scale.NewDefaultLogger(cfg.Debug)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	s, cleanup, err := openScale(cfg, logger, gatt.NewDevice)
	if err != nil {
		return fmt.Errorf("initialize scale: %w", err)
	}

	return cfg.Serve(ctx, s, cleanup, logger, nil)
}

func openScale(cfg config, logger scale.Logger, open func(...gatt.Option) (gatt.Device, error)) (*felicita.Felicita, func() error, error) {
	switch cfg.transport {
	case "mqtt":
		opts, err := cfg.MQTTConfig()
		if err != nil {
			return nil, nil, err
		}

		return brewapp.OpenMQTT(opts, logger, "")
	case "gatt":
		device, err := open(gatt.LnxMaxConnections(2), gatt.LnxDeviceID(-1, true), gatt.LnxMsgTimeout(10*time.Second))
		if err != nil {
			return nil, nil, fmt.Errorf("open Bluetooth adapter: %w", err)
		}

		s, err := felicita.New(felicita.WithDevice(device), felicita.WithDeviceID("C8:FD:19:8E:3E:3C"), felicita.WithLogger(logger))
		cleanup := sync.OnceValue(func() error {
			var closeErr error
			if s != nil {
				closeErr = s.Close()
			}

			return errors.Join(closeErr, device.Close())
		})

		if err != nil {
			return nil, nil, errors.Join(err, cleanup())
		}

		return s, cleanup, nil
	default:
		return nil, nil, errors.New("-transport must be gatt or mqtt")
	}
}
