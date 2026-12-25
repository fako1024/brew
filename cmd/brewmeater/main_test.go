package main

import (
	"context"
	"flag"
	"testing"

	"github.com/fako1024/brew/internal/brewapp"
	"github.com/fako1024/btmeater"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
)

func TestMQTTRequired(t *testing.T) {
	t.Setenv("BREW_MQTT_PASSWORD", "")

	flags := flag.NewFlagSet("brewmeater", flag.ContinueOnError)

	cfg, err := parseConfig(flags, []string{"-influxEndpoint", "http://127.0.0.1:1"})
	require.NoError(t, err)
	require.Nil(t, flags.Lookup("transport"))
	require.Nil(t, flags.Lookup("disableMeater"))
	require.Equal(t, "ble/meater", cfg.meaterPrefix)
	require.Equal(t, ":8080", cfg.APIEndpoint)
	require.ErrorContains(t, run(t.Context(), cfg), "-mqttBroker")

	cfg.MQTTBroker = "tcp://127.0.0.1:1"
	cfg.scaleBuzzerSetting = "invalid"
	require.ErrorContains(t, run(t.Context(), cfg), "-force-scale-buzzer")

	cfg.scaleBuzzerSetting = ""
	cfg.meaterPrefix = cfg.MQTTPrefix
	require.ErrorContains(t, run(t.Context(), cfg), "-mqttMeaterPrefix")

	cfg.meaterPrefix = "probe/+"
	require.ErrorContains(t, run(t.Context(), cfg), "initialize MQTT MEATER")
}

func TestMeaterConfig(t *testing.T) {
	t.Setenv("BREW_MQTT_PASSWORD", "test-password")

	cfg, err := parseConfig(flag.NewFlagSet("brewmeater", flag.ContinueOnError), []string{
		"-influxEndpoint", "http://127.0.0.1:1", "-mqttBroker", "ssl://localhost:8883",
		"-mqttMeaterPrefix", "kitchen/probe", "-mqttUser", "brew", "-mqttCAFile", "root.pem",
	})
	require.NoError(t, err)

	opts, err := cfg.MQTTConfig()
	require.NoError(t, err)
	require.Equal(t, btmeater.MQTTConfig{
		BrokerURL: "ssl://localhost:8883", TopicPrefix: "kitchen/probe",
		Username: "brew", Password: "test-password", CAFile: "root.pem",
	}, meaterConfig(opts, cfg.meaterPrefix))
}

func TestIdleShutdown(t *testing.T) {
	t.Setenv("BREW_MQTT_PASSWORD", "")

	cfg, err := parseConfig(flag.NewFlagSet("brewmeater", flag.ContinueOnError), []string{
		"-influxEndpoint", "http://127.0.0.1:1", "-mqttBroker", "tcp://127.0.0.1:1", "-api", "",
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, run(ctx, cfg))
}

func TestMetrics(t *testing.T) {
	var c fasthttp.RequestCtx
	c.Request.SetRequestURI("/metrics")
	c.Request.Header.SetMethod("GET")
	brewapp.Control(t.Context(), nil, fasthttpadaptor.NewFastHTTPHandler(promhttp.Handler()))(&c)
	require.Equal(t, 200, c.Response.StatusCode())
	require.Contains(t, string(c.Response.Body()), "coffee_scale_battery_level")
}
