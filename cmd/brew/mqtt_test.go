//go:build integration

package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fako1024/brew/db/influx"
	"github.com/fako1024/brew/internal/brewapp"
	"github.com/fako1024/brew/scanner"
	"github.com/fako1024/btscale/pkg/scale"
	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const prefix = "test/kitchen"

type bridge struct {
	mqtt.HookBase
	ready  chan struct{}
	writes chan packets.Packet
	server *mqtt.Server
	stop   func() error
	addr   string
}

func (*bridge) ID() string           { return "test-bridge" }
func (*bridge) Provides(b byte) bool { return b == mqtt.OnSubscribed }
func (b *bridge) OnSubscribed(c *mqtt.Client, _ packets.Packet, _ []byte) {
	if c.ID == "brew-test" {
		b.ready <- struct{}{}
	}
}

func startBridge(t *testing.T, addr string) *bridge {
	t.Helper()

	s := mqtt.New(&mqtt.Options{InlineClient: true, Logger: slog.New(slog.DiscardHandler)})
	stop := sync.OnceValue(s.Close)

	t.Cleanup(func() { require.NoError(t, stop()) })

	ln := listeners.NewTCP(listeners.Config{ID: "test", Address: addr})
	require.NoError(t, s.AddListener(ln))

	b := &bridge{server: s, stop: stop, addr: ln.Address(), ready: make(chan struct{}, 1), writes: make(chan packets.Packet, 8)}
	require.NoError(t, s.AddHook(new(auth.AllowHook), nil))
	require.NoError(t, s.AddHook(b, nil))
	require.NoError(t, s.Serve())
	require.NoError(t, s.Subscribe(prefix+"/write/+", 1, func(_ *mqtt.Client, _ packets.Subscription, p packets.Packet) {
		b.writes <- p
	}))
	b.publish(t, "connected", []byte("false"))

	return b
}

func (b *bridge) publish(t *testing.T, topic string, data []byte) {
	t.Helper()
	require.NoError(t, b.server.Publish(prefix+"/"+topic, data, topic == "connected", 0))
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case v := <-ch:
		return v
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for event")

		var zero T

		return zero
	}
}

func (b *bridge) command(t *testing.T) string {
	t.Helper()

	p := receive(t, b.writes)
	require.Regexp(t, "^"+prefix+`/write/[0-9]{13}-[0-9a-f]{16}$`, p.TopicName)
	require.Equal(t, []byte{'B'}, p.Payload)
	require.False(t, p.FixedHeader.Retain)
	require.Zero(t, p.FixedHeader.Qos)

	return "write_result/" + strings.TrimPrefix(p.TopicName, prefix+"/write/")
}

// Expose registration as a barrier and allow replay through the local Scale
// interface with the exact receipt timestamps of the broker run.
type input struct {
	scale.Scale
	registered chan chan scale.DataPoint
	beeps      chan int
}

func (s *input) SetDataChannel(ch chan scale.DataPoint) {
	if s.Scale != nil {
		s.Scale.SetDataChannel(ch)
	}

	s.registered <- ch
}

func (s *input) SetStateChangeHandler(fn func(scale.ConnectionStatus)) {
	if s.Scale != nil {
		s.Scale.SetStateChangeHandler(fn)
	}
}

func (s *input) BatteryLevel() float64 {
	if s.Scale != nil {
		return s.Scale.BatteryLevel()
	}

	return 0.28
}

func (s *input) Buzz(n int) error {
	s.beeps <- n

	if s.Scale != nil {
		return s.Scale.Buzz(n)
	}

	return nil
}

func scanInto(t *testing.T, ctx context.Context, s scale.Scale, url string) (chan scale.DataPoint, chan int, chan error) {
	t.Helper()

	in := &input{Scale: s, registered: make(chan chan scale.DataPoint, 1), beeps: make(chan int, 2)}
	scan := scanner.New(in, influx.New(url, "", ""), scanner.WithSingleShotBeansWeight(9),
		scanner.WithDoubleShotBeansWeight(18), scanner.WithGrindSetting(0.35))

	done := make(chan error, 1)
	go func() { done <- scan.RunContext(ctx) }()

	return receive(t, in.registered), in.beeps, done
}

func TestMQTTShots(t *testing.T) {
	empty := t.TempDir() + "/password"
	require.NoError(t, os.WriteFile(empty, nil, 0600))

	for _, tc := range []struct {
		class                string
		weight, beeps, beans int
	}{{"single", 30, 1, 9}, {"double", 65, 2, 18}} {
		t.Run(tc.class, func(t *testing.T) {
			t.Parallel()

			b := startBridge(t, "127.0.0.1:0")
			cfg := testConfig(t, "-transport", "mqtt", "-mqttBroker", "tcp://"+b.addr,
				"-mqttPrefix", prefix, "-mqttClientID", "brew-test", "-mqttPasswordFile", empty)

			s, cleanup, err := openScale(cfg, &scale.NullLogger{}, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cleanup()) })

			batches := make(chan string, 8)

			db := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || r.URL.Query().Get("db") != "brews" || r.URL.Query().Get("precision") != "ms" {
					t.Error("invalid InfluxDB request")
				}

				batches <- strings.TrimSpace(string(body))

				w.WriteHeader(http.StatusNoContent)
			}))
			defer db.Close()

			points := make(chan scale.DataPoint, 64)

			s.SetDataHandler(func(p scale.DataPoint) { points <- p })

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			_, beeps, done := scanInto(t, ctx, s, db.URL)
			receive(t, b.ready)
			require.Error(t, s.Tare())

			raw, err := hex.DecodeString("01022b303030303030206743e34f55890d0a")
			require.NoError(t, err)
			require.Len(t, raw, 18)
			require.Equal(t, byte(85), raw[14])

			send := func(weight int) scale.DataPoint {
				packet := append([]byte(nil), raw...)
				copy(packet[3:9], fmt.Sprintf("%06d", weight))
				b.publish(t, "notify", packet)

				p := receive(t, points)
				require.Equal(t, float64(weight)/100, p.Weight)
				require.Equal(t, scale.Unit("g"), p.Unit)

				return p
			}

			for i := 0; i <= 5; i++ {
				send(i * 100)
			}

			require.Equal(t, 137, s.BatteryLevelRaw())
			b.publish(t, "connected", []byte("false"))
			b.publish(t, "connected", []byte("true"))
			send(0)

			for token, status := range map[string]int{"busy": 500, "ok": 200} {
				response := make(chan int, 1)

				go func() {
					var c fasthttp.RequestCtx
					c.Request.SetRequestURI("/toggle_buzzer")
					c.Request.Header.SetMethod("POST")
					brewapp.Control(ctx, s, nil)(&c)

					response <- c.Response.StatusCode()
				}()

				result := b.command(t)
				b.publish(t, result, []byte(token))
				require.Equal(t, status, receive(t, response))
			}

			// Lose the broker with another unfinished shot, then bind the same port.
			for i := 1; i <= 5; i++ {
				send(i * 100)
			}

			require.NoError(t, b.stop())
			b = startBridge(t, b.addr)
			receive(t, b.ready)
			b.publish(t, "connected", []byte("true"))

			replay := make(scale.DataPoints, 0, 27)
			replay = append(replay, send(0), send(0))

			// Receipt time drives the real 10 s lower bound; pace the ramp.
			tick := time.NewTicker(525 * time.Millisecond)
			defer tick.Stop()

			for i := 1; i <= 20; i++ {
				<-tick.C

				replay = append(replay, send(i*tc.weight*5))
				if i == 10 {
					b.publish(t, "connected", []byte("true"))
				}
			}

			for range 4 {
				replay = append(replay, send(tc.weight*100))
			}

			require.Equal(t, tc.beeps, receive(t, beeps))

			result := b.command(t)
			// Hold ACK until several more deliveries have crossed the scanner.
			send(0)
			send(0)
			send(0)

			if tc.beeps == 1 {
				b.publish(t, result, []byte("error"))
			} else {
				cancel()
				require.NoError(t, cleanup())
			}

			summary := receive(t, batches)
			data := receive(t, batches)

			cancel()
			require.NoError(t, cleanup())
			require.NoError(t, receive(t, done))
			require.Empty(t, b.writes)
			require.Empty(t, batches)
			require.Contains(t, summary, "shot_type="+tc.class)
			require.Contains(t, summary, fmt.Sprintf("beans_weight=%d", tc.beans))
			require.Contains(t, summary, "grind_setting=0.35")
			require.Contains(t, summary, "battery_level=0.28")
			require.Contains(t, summary, fmt.Sprintf("start=%di", replay[1].TimeStamp.Unix()*1000))
			require.Contains(t, summary, fmt.Sprintf("end=%di", replay[len(replay)-1].TimeStamp.Unix()*1000))
			require.True(t, strings.HasSuffix(summary, fmt.Sprint(replay[1].TimeStamp.UnixMilli())))
			require.Len(t, strings.Split(data, "\n"), len(replay)-1)

			for i, line := range strings.Split(data, "\n") {
				p := replay[i+1]
				require.True(t, strings.HasSuffix(line, fmt.Sprintf(`unit="g",weight=%g %d`, p.Weight, p.TimeStamp.UnixMilli())), line)
			}

			local, buzz, stopped := scanInto(t, t.Context(), nil, db.URL)
			for _, p := range replay {
				local <- p
			}

			close(local)
			require.NoError(t, receive(t, stopped))
			require.Equal(t, tc.beeps, receive(t, buzz))

			id := regexp.MustCompile(`id=[0-9a-f-]{36}`)
			for _, want := range []string{summary, data} {
				require.Equal(t, id.ReplaceAllString(want, "id=X"), id.ReplaceAllString(receive(t, batches), "id=X"))
			}

			require.Empty(t, batches)
		})
	}
}
