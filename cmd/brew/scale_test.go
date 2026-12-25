package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fako1024/btscale/pkg/felicita"
	"github.com/fako1024/btscale/pkg/scale"
	"github.com/fako1024/gatt"
	"github.com/stretchr/testify/require"
)

func testConfig(t *testing.T, args ...string) config {
	t.Helper()

	cfg, err := parseConfig(flag.NewFlagSet("brew", flag.ContinueOnError), append([]string{"-influxEndpoint", "http://127.0.0.1:1"}, args...))
	require.NoError(t, err)

	return cfg
}

type adapter struct {
	gatt.Device
	initErr       error
	stops, closes int
}

func (a *adapter) Init(func(gatt.Device, gatt.State)) error { return a.initErr }
func (*adapter) Handle(...gatt.Handler)                     {}
func (*adapter) RemoveAllServices() error                   { return nil }
func (a *adapter) StopScanning() error                      { a.stops++; return nil }
func (a *adapter) Close() error                             { a.closes++; return nil }

func TestLocalOwnership(t *testing.T) {
	cfg := testConfig(t)
	require.Equal(t, "gatt", cfg.transport)
	require.Equal(t, "ble/felicita", cfg.MQTTPrefix)
	require.Equal(t, 5*time.Second, cfg.MQTTWriteTimeout)

	cfg.MQTTPasswordFile, cfg.MQTTCAFile = "missing", "missing"

	for _, initErr := range []error{nil, errors.New("init failure")} {
		a := &adapter{initErr: initErr}

		_, cleanup, err := openScale(cfg, &scale.NullLogger{}, func(opts ...gatt.Option) (gatt.Device, error) {
			require.Len(t, opts, 3)

			return a, nil
		})
		require.ErrorIs(t, err, initErr)

		if initErr == nil {
			require.NoError(t, cleanup())
			require.NoError(t, cleanup())
		}

		require.Equal(t, 1, a.stops)
		require.Equal(t, 1, a.closes)
	}
}

func TestMQTTConfig(t *testing.T) {
	t.Setenv("BREW_MQTT_PASSWORD", " env\n")
	cfg := testConfig(t, "-transport", "mqtt", "-mqttBroker", "ssl://localhost:8883",
		"-mqttPrefix", "ha/kitchen", "-mqttUser", "brew", "-mqttClientID", "client",
		"-mqttCAFile", "root.pem", "-mqttWriteTimeout", "3s")

	opts, err := cfg.MQTTConfig()
	require.NoError(t, err)
	require.Equal(t, felicita.MQTTConfig{
		BrokerURL: "ssl://localhost:8883", TopicPrefix: "ha/kitchen", Username: "brew",
		ClientID: "client", Password: " env\n", CAFile: "root.pem", WriteTimeout: 3 * time.Second,
	}, opts)

	cfg.MQTTPasswordFile = filepath.Join(t.TempDir(), "secret")

	_, err = cfg.MQTTConfig()
	require.Error(t, err)

	for input, want := range map[string]string{"a\r\n": "a", " b \n": " b ", "c\n\n": "c\n", "d\r": "d\r", "": ""} {
		require.NoError(t, os.WriteFile(cfg.MQTTPasswordFile, []byte(input), 0600))

		opts, err = cfg.MQTTConfig()
		require.NoError(t, err)
		require.Equal(t, want, opts.Password)
	}
}

func TestInvalidConfig(t *testing.T) {
	_, err := parseConfig(flag.NewFlagSet("brew", flag.ContinueOnError), nil)
	require.Error(t, err)

	for _, args := range [][]string{
		{"-transport", "other"},
		{"-transport", "mqtt"},
		{"-transport", "mqtt", "-mqttBroker", "tcp://user:secret@localhost:1883"},
		{"-transport", "mqtt", "-mqttBroker", "ssl://localhost:8883", "-mqttCAFile", "missing"},
		{"-transport", "mqtt", "-mqttBroker", "tcp://localhost:1883", "-mqttWriteTimeout", "0"},
	} {
		_, _, err := openScale(testConfig(t, args...), &scale.NullLogger{}, nil)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
}

func TestMQTTIdleClose(t *testing.T) {
	t.Setenv("BREW_MQTT_PASSWORD", "")
	cfg := testConfig(t, "-transport", "mqtt", "-mqttBroker", "tcp://127.0.0.1:1")

	// A nil opener also catches accidental adapter access during construction.
	_, cleanup, err := openScale(cfg, &scale.NullLogger{}, nil)
	require.NoError(t, err)
	require.NoError(t, cleanup())
	require.NoError(t, cleanup())
}
