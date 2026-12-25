package scanner

import (
	"context"
	"testing"
	"time"

	"github.com/fako1024/brew"
	"github.com/fako1024/brew/buffer"
	"github.com/fako1024/btscale/pkg/mock"
	"github.com/fako1024/btscale/pkg/scale"
	jsoniter "github.com/json-iterator/go"
	"github.com/stretchr/testify/require"
)

func TestParseDataPoints(t *testing.T) {
	var dataPoints scale.DataPoints
	if err := jsoniter.Unmarshal([]byte(standardBrewSingle1JSON), &dataPoints); err != nil {
		t.Fatalf("Failed to parse JSON: %s", err)
	}

	if err := jsoniter.Unmarshal([]byte(standardBrewSingle2JSON), &dataPoints); err != nil {
		t.Fatalf("Failed to parse JSON: %s", err)
	}

	if err := jsoniter.Unmarshal([]byte(standardBrewDouble1JSON), &dataPoints); err != nil {
		t.Fatalf("Failed to parse JSON: %s", err)
	}

	if err := jsoniter.Unmarshal([]byte(standardBrewDouble2JSON), &dataPoints); err != nil {
		t.Fatalf("Failed to parse JSON: %s", err)
	}
}

func TestLastNIncreasing(t *testing.T) {
	buf := buffer.NewDataBuffer(1)
	buf.Append(scale.DataPoint{
		Weight: 1.0,
	})

	if lastNIncreasing(buf.LastN(1), 5) {
		t.Fatalf("Unexpected detection of increasing slope for invalid data")
	}

	buf = buffer.NewDataBuffer(100)
	for i := 1; i <= 10; i++ {
		buf.Append(scale.DataPoint{
			Weight: float64(i),
		})
	}

	for i := 2; i <= 10; i++ {
		if !lastNIncreasing(buf.LastN(i), i-1) {
			t.Fatalf("Unexpected failure to detect increasing slope for valid data")
		}
	}

	var dataPoints scale.DataPoints
	if err := jsoniter.Unmarshal([]byte(standardBrewSingle1JSON), &dataPoints); err != nil {
		t.Fatalf("Failed to parse JSON: %s", err)
	}

	buf = buffer.NewDataBuffer(1024)
	for i := 0; i < len(dataPoints); i++ {
		buf.Append(dataPoints[i])

		lastN := buf.LastN(i + 2)
		lastNIncreasing(lastN, i+1)
	}

	for i := 1; i <= len(dataPoints); i++ {
		lastN := buf.LastN(i)
		lastNIncreasing(lastN, i-1)
	}
}

func TestScanDataPointsTable(t *testing.T) {
	testTable := []struct {
		name                string
		data                string
		nExpectedDataPoints int
		expectedWeight      float64
		expectedShotType    brew.ShotType
	}{
		{"standardBrewSingle1", standardBrewSingle1JSON, 255, 48.13, brew.SingleShot},
		{"standardBrewSingle2", standardBrewSingle2JSON, 254, 61.93, brew.SingleShot},
		{"standardBrewDouble1", standardBrewDouble1JSON, 252, 87.01, brew.DoubleShot},
		{"standardBrewDouble2", standardBrewDouble2JSON, 256, 82.79, brew.DoubleShot},
	}

	for _, test := range testTable {
		t.Run(test.name, func(t *testing.T) {
			s, err := mock.New()
			if err != nil {
				t.Fatalf("Failed to initialize mock scale: %s", err)
			}

			scanner := New(s, nil, WithExpectedSingleBrewShotWeight(45.), WithExpectedDoubleBrewShotWeight(90.))

			var dataPoints scale.DataPoints
			if err := jsoniter.Unmarshal([]byte(test.data), &dataPoints); err != nil {
				t.Fatalf("Failed to parse JSON: %s", err)
			}

			var shot *brew.Brew

			for _, dataPoint := range dataPoints {
				if completed := scanner.track(dataPoint); completed != nil {
					require.Nil(t, shot)

					shot = completed
				}
			}

			require.NotNil(t, shot)
			require.Len(t, shot.DataPoints, test.nExpectedDataPoints)
			require.Equal(t, test.expectedWeight, shot.DataPoints[len(shot.DataPoints)-1].Weight)
			require.Equal(t, test.expectedShotType, shot.ShotType)
		})
	}
}

type testScale struct {
	scale.Scale
	state func(scale.ConnectionStatus)
	ready chan struct{}
	buzz  chan int
}

func (s *testScale) SetStateChangeHandler(fn func(scale.ConnectionStatus)) { s.state = fn }
func (s *testScale) SetDataChannel(chan scale.DataPoint)                   { close(s.ready) }
func (*testScale) BatteryLevel() float64                                   { return 0.28 }
func (s *testScale) Buzz(n int) error {
	s.buzz <- n

	return nil
}

func TestSessionBoundary(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	s := &testScale{ready: make(chan struct{}), buzz: make(chan int, 2)}
	scan := New(s, nil)

	done := make(chan error, 1)
	go func() { done <- scan.RunContext(ctx) }()

	<-s.ready

	at := time.Unix(100, 0)
	send := func(weight float64) {
		select {
		case scan.dataChan <- scale.DataPoint{TimeStamp: at, Weight: weight}:
			at = at.Add(2 * time.Second)
		case <-ctx.Done():
			t.Fatal("scanner stopped consuming data")
		}
	}

	s.state(scale.ConnectionStatus{State: scale.StateConnected})

	for i := range 5 {
		send(float64(i))
	}

	s.state(scale.ConnectionStatus{State: scale.StateDisconnected})
	s.state(scale.ConnectionStatus{State: scale.StateConnected})

	// Without reset, this plateau would complete the abandoned shot.
	for range 5 {
		send(5)
	}

	for i := range 6 {
		send(float64(i * 13))
		s.state(scale.ConnectionStatus{State: scale.StateConnected})
	}

	for range 4 {
		send(65)
	}

	s.state(scale.ConnectionStatus{State: scale.StateDisconnected})
	cancel()
	require.NoError(t, <-done)
	require.Len(t, s.buzz, 1)
	require.Equal(t, 2, <-s.buzz)
}

func BenchmarkTrack(b *testing.B) {
	points := make(scale.DataPoints, 255)
	for i := range points {
		points[i] = scale.DataPoint{
			TimeStamp: time.UnixMilli(int64(i) * 100),
			Weight:    float64(min(i, 250)) * 0.12,
			Unit:      scale.UnitGrams,
		}
	}

	s := New(nil, nil)

	b.ReportAllocs()

	for b.Loop() {
		for _, p := range points {
			s.track(p)
		}
	}
}

func BenchmarkLastNIncreasing(b *testing.B) {
	var dataPoints scale.DataPoints
	if err := jsoniter.Unmarshal([]byte(standardBrewSingle1JSON), &dataPoints); err != nil {
		b.Fatalf("Failed to parse JSON: %s", err)
	}

	buf := buffer.NewDataBuffer(1024)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		for i := 0; i < len(dataPoints); i++ {
			buf.Append(dataPoints[i])

			lastN := buf.LastN(i + 2)
			lastNIncreasing(lastN, i+1)
		}

		for i := 1; i <= len(dataPoints); i++ {
			lastN := buf.LastN(i)
			lastNIncreasing(lastN, i-1)
		}
	}
}
