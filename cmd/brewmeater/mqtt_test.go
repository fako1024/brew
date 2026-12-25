//go:build integration

package main

import (
	"context"
	"encoding/hex"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
	"github.com/stretchr/testify/require"
)

type subscriptions struct {
	mqtt.HookBase
	ready chan string
}

func (*subscriptions) ID() string               { return "test-subscriptions" }
func (*subscriptions) Provides(event byte) bool { return event == mqtt.OnSubscribed }
func (s *subscriptions) OnSubscribed(c *mqtt.Client, _ packets.Packet, _ []byte) {
	if c.ID == "brewmeater-test" || c.ID == "brewmeater-test-meater" {
		s.ready <- c.ID
	}
}

func TestMQTTScaleAndMeater(t *testing.T) {
	t.Setenv("BREW_MQTT_PASSWORD", "")

	broker := mqtt.New(&mqtt.Options{InlineClient: true, Logger: slog.New(slog.DiscardHandler)})

	t.Cleanup(func() { require.NoError(t, broker.Close()) })

	ln := listeners.NewTCP(listeners.Config{ID: "test", Address: "127.0.0.1:0"})
	require.NoError(t, broker.AddListener(ln))
	require.NoError(t, broker.AddHook(new(auth.AllowHook), nil))

	sub := &subscriptions{ready: make(chan string, 2)}
	require.NoError(t, broker.AddHook(sub, nil))
	require.NoError(t, broker.Serve())

	writes := make(chan packets.Packet, 2)

	require.NoError(t, broker.Subscribe("kitchen/write/+", 1, func(_ *mqtt.Client, _ packets.Subscription, p packets.Packet) {
		writes <- p
	}))

	batches := make(chan string, 2)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Query().Get("db") != "meater" || r.URL.Query().Get("precision") != "ms" {
			t.Error("invalid probe write")
		}

		batches <- string(data)

		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	args := []string{
		"-influxEndpoint", server.URL, "-mqttBroker", "tcp://" + ln.Address(),
		"-api", "127.0.0.1:0", "-force-scale-buzzer", "ON", "-mqttPrefix", "kitchen",
		"-mqttClientID", "brewmeater-test", "-mqttWriteTimeout", "30s",
	}

	cfg, err := parseConfig(flag.NewFlagSet("brewmeater", flag.ContinueOnError), args)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)

	go func() {
		done <- run(ctx, cfg)
	}()

	ids := make([]string, 0, 2)

	for range 2 {
		select {
		case id := <-sub.ready:
			ids = append(ids, id)
		case <-ctx.Done():
			t.Fatal("missing MQTT subscriptions")
		}
	}

	require.ElementsMatch(t, []string{"brewmeater-test", "brewmeater-test-meater"}, ids)
	require.NoError(t, broker.Publish("ble/meater/info/model", []byte("probe"), true, 0))
	require.NoError(t, broker.Publish("ble/meater/battery", []byte{7, 0}, true, 0))
	require.NoError(t, broker.Publish("ble/meater/temperature", []byte{0, 1, 0, 0, 0, 0, 0, 0}, false, 0))

	select {
	case line := <-batches:
		require.Regexp(t, `^temp,dev=probe ambient=16\.5,bat=70,tip=16\.5 [0-9]{13}\n$`, line)
	case <-ctx.Done():
		t.Fatal("missing MEATER write with scale offline")
	}

	require.NoError(t, broker.Publish("ble/meater/connected", []byte("false"), true, 0))

	raw, err := hex.DecodeString("01022b303030303030206743e34f55890d0a")
	require.NoError(t, err)
	require.NoError(t, broker.Publish("kitchen/notify", raw, false, 0))

	select {
	case p := <-writes:
		require.Equal(t, []byte{'B'}, p.Payload)
		require.False(t, p.FixedHeader.Retain)
	case <-ctx.Done():
		t.Fatal("missing forced buzzer command")
	}

	// No ACK: cancellation must interrupt the 30s command deadline.
	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)

		require.Empty(t, batches)
		require.Empty(t, writes)
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown blocked on MQTT command")
	}
}
