package scanner

import (
	"context"
	"math"
	"time"

	"github.com/fako1024/brew"
	"github.com/fako1024/brew/buffer"
	"github.com/fako1024/brew/db"
	"github.com/fako1024/brew/db/influx"
	"github.com/fako1024/btscale/pkg/scale"
	"github.com/google/uuid"
)

const (
	minBrewTime = 10 * time.Second
	maxBrewTime = 60 * time.Second

	defaultExpectedSingleShotWeight = 30.
	defaultExpectedDoubleShotWeight = 65.

	// DefaultSingleShotBeansWeight denotes the default weight of beans
	// / grounds used for a single shot
	DefaultSingleShotBeansWeight = 8.75

	// DefaultDoubleShotBeansWeight denotes the default weight of beans
	// / grounds used for a double shot
	DefaultDoubleShotBeansWeight = 16.0

	// DefaultGrindSetting denotes the relative grinder setting
	// 0.0: Fine
	// 1.0: Coarse
	DefaultGrindSetting = 0.208695652 // Mahlkönig Vario V2: (23*2 + 2) / 230 (3B setting)
)

// Scanner denotes a brew scanner that constantly analyzes weight data from a scale
// and automatically creates / tracks brews
type Scanner struct {
	scale    scale.Scale // The scale to use for measurement
	influxDB db.DB       // The database endpoint for data submission
	logger   scale.Logger

	dataChan       chan scale.DataPoint // The data channel to receive measurements on
	dataBuf        *buffer.DataBuffer   // The ring buffer to keep the last n measurements
	currentBrew    *brew.Brew           // The currently ongoing brew process
	scanCompleteFn func(b *brew.Brew, batLevel float64) error

	expectedSingleShotWeight float64
	expectedDoubleShotWeight float64
	singleShotBeansWeight    float64
	doubleShotBeansWeight    float64
	grindSetting             float64
}

// New initializes a new brew scanner instance
func New(s scale.Scale, influxDB *influx.DB, options ...func(*Scanner)) *Scanner {
	scanner := &Scanner{
		scale:    s,
		dataBuf:  buffer.NewDataBuffer(5),
		dataChan: make(chan scale.DataPoint),

		expectedSingleShotWeight: defaultExpectedSingleShotWeight,
		expectedDoubleShotWeight: defaultExpectedDoubleShotWeight,

		singleShotBeansWeight: DefaultSingleShotBeansWeight,
		doubleShotBeansWeight: DefaultDoubleShotBeansWeight,
		grindSetting:          DefaultGrindSetting,
		logger:                &scale.NullLogger{},
	}

	if influxDB != nil {
		scanner.influxDB = influxDB
	}

	// Execute functional options, if any
	for _, opt := range options {
		opt(scanner)
	}

	return scanner
}

// Run starts to continuously scan for data and process it (blocking method)
func (s *Scanner) Run() error {
	return s.RunContext(context.Background())
}

// RunContext owns state and data delivery until cancellation. The scale owner
// must close the scale to interrupt outstanding writes and blocked deliveries.
func (s *Scanner) RunContext(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// btscale delivers in order, but its state channel sends are best-effort.
	// Rendezvous on both paths so a disconnect cannot overtake queued samples.
	states := make(chan scale.ConnectionStatus)

	s.scale.SetStateChangeHandler(func(st scale.ConnectionStatus) {
		select {
		case states <- st:
		case <-ctx.Done():
		}
	})
	s.scale.SetDataChannel(s.dataChan)

	// One worker keeps feedback flowing during Buzz and drains completed shots
	// before returning. Only the scanner loop mutates the rolling history.
	type result struct {
		shot    *brew.Brew
		battery float64
	}

	finished := make(chan result)
	done := make(chan struct{})

	go func() {
		defer close(done)

		for r := range finished {
			s.complete(r.shot, r.battery)
		}
	}()

	defer func() {
		close(finished)
		<-done
	}()

	previous := scale.State(-1)

	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return nil
		case st := <-states:
			if st.State == previous {
				continue
			}

			previous = st.State
			s.logger.Infof("scale state change: %v", st)

			if st.State == scale.StateDisconnected {
				s.dataBuf = buffer.NewDataBuffer(5)
				s.currentBrew = nil
			}
		case p, ok := <-s.dataChan:
			if !ok {
				return nil
			}

			if shot := s.track(p); shot != nil {
				finished <- result{shot, s.scale.BatteryLevel()}
			}
		}
	}

	return nil
}

func (s *Scanner) track(p scale.DataPoint) *brew.Brew {
	s.dataBuf.Append(p)

	last5 := s.dataBuf.LastN(5)
	if s.currentBrew == nil {
		if lastNIncreasing(last5, 4) {
			s.currentBrew = &brew.Brew{
				ID:         uuid.NewString(),
				Start:      last5[0].(scale.DataPoint).TimeStamp,
				DataPoints: scale.DataPoints{last5[0].(scale.DataPoint), last5[1].(scale.DataPoint), last5[2].(scale.DataPoint), last5[3].(scale.DataPoint), p},
			}
			s.logger.Infof("starting tracking brew: %v", last5[0])
		}

		return nil
	}

	shot := s.currentBrew
	shot.DataPoints = append(shot.DataPoints, p)

	if !lastNStatic(last5, 4, 0.05) {
		return nil
	}

	s.currentBrew = nil
	shot.End = p.TimeStamp

	elapsed := shot.End.Sub(shot.Start)
	if elapsed < minBrewTime || elapsed > maxBrewTime {
		s.logger.Warnf("brew time outside allowed range (%v), ignoring data points", elapsed)

		return nil
	}

	if math.Abs(s.expectedSingleShotWeight-p.Weight) < math.Abs(s.expectedDoubleShotWeight-p.Weight) {
		shot.ShotType = brew.SingleShot
	} else {
		shot.ShotType = brew.DoubleShot
	}

	return shot
}

func (s *Scanner) complete(shot *brew.Brew, battery float64) {
	beeps, beansWeight := 2, s.doubleShotBeansWeight
	if shot.ShotType == brew.SingleShot {
		beeps, beansWeight = 1, s.singleShotBeansWeight
	}

	if err := s.scale.Buzz(beeps); err != nil {
		s.logger.Warnf("failed to buzz for brew %s: %v", shot.ID, err)
	}

	s.logger.Infof("finished tracking %s brew: %s", shot.ShotType, shot.ID)

	if s.influxDB == nil {
		return
	}

	tags := map[string]string{"id": shot.ID, "shot_type": shot.ShotType.String()}
	points := make(db.DataPoints, 0, len(shot.DataPoints))

	for _, v := range shot.DataPoints {
		points = append(points, db.DataPoint{
			TimeStamp: v.TimeStamp, Tags: tags,
			Data: map[string]interface{}{"unit": v.Unit, "weight": v.Weight},
		})
	}

	last := shot.DataPoints[len(shot.DataPoints)-1]

	summary := db.DataPoints{{
		TimeStamp: shot.Start, Tags: tags,
		Data: map[string]interface{}{
			"start":         shot.Start.Unix() * 1000,
			"end":           shot.End.Unix() * 1000,
			"end_weight":    last.Weight,
			"unit":          last.Unit,
			"battery_level": battery,
			"beans_weight":  beansWeight,
			"grind_setting": s.grindSetting,
		},
	}}
	if err := s.influxDB.EmitDataPoints("brews", "summary", summary); err != nil {
		s.logger.Errorf("failed to emit brew summary to influxDB: %s", err)
	}

	if err := s.influxDB.EmitDataPoints("brews", "brew", points); err != nil {
		s.logger.Errorf("failed to emit brew data points to influxDB: %s", err)
	}

	if s.scanCompleteFn != nil {
		if err := s.scanCompleteFn(shot, battery); err != nil {
			s.logger.Errorf("failed to execute scan completion callback function: %s", err)
		}
	}
}

func lastNIncreasing(data buffer.DataPoints, n int) bool {
	return lastNIncreasingBy(data, n, 0.0)
}

func lastNIncreasingBy(data buffer.DataPoints, n int, change float64) bool {
	// Validate data buffer length is sufficient
	if len(data) < n {
		return false
	}

	for i := 0; i < n; i++ {
		// Check if data point is valid
		if data[i] == nil || data[i+1] == nil {
			return false
		}

		// Check if data has increased from step i to i+1 by change
		if data[i+1].Value() <= data[i].Value()+change {
			return false
		}
	}

	return true
}

func lastNStatic(data buffer.DataPoints, n int, maxChange float64) bool {
	// Validate data buffer length is sufficient
	if len(data) < n {
		return false
	}

	for i := 0; i < n; i++ {
		// Check if data point is valid
		if data[i] == nil || data[i+1] == nil {
			return false
		}

		// Check if data has increased from step i to i+1 by change
		if data[i+1].Value() >= data[i].Value()+maxChange {
			return false
		}
	}

	return true
}
