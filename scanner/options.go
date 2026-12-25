package scanner

import (
	"github.com/fako1024/brew"
	"github.com/fako1024/btscale/pkg/scale"
)

// WithExpectedSingleBrewShotWeight sets a custom expected single shot weight
func WithExpectedSingleBrewShotWeight(weight float64) func(*Scanner) {
	return func(s *Scanner) {
		s.expectedSingleShotWeight = weight
	}
}

// WithExpectedDoubleBrewShotWeight sets a custom expected double shot weight
func WithExpectedDoubleBrewShotWeight(weight float64) func(*Scanner) {
	return func(s *Scanner) {
		s.expectedDoubleShotWeight = weight
	}
}

// WithSingleShotBeansWeight sets a custom weight for the beans / grounds
// used for a single shot
func WithSingleShotBeansWeight(weight float64) func(*Scanner) {
	return func(s *Scanner) {
		s.singleShotBeansWeight = weight
	}
}

// WithDoubleShotBeansWeight sets a custom weight for the beans / grounds
// used for a double shot
func WithDoubleShotBeansWeight(weight float64) func(*Scanner) {
	return func(s *Scanner) {
		s.doubleShotBeansWeight = weight
	}
}

// WithGrindSetting sets a custom relative grinder setting:
// 0.0: finest
// 1.0: coarsest
func WithGrindSetting(setting float64) func(*Scanner) {
	return func(s *Scanner) {
		s.grindSetting = setting
	}
}

// WithLogger sets a logger
func WithLogger(logger scale.Logger) func(*Scanner) {
	return func(f *Scanner) {
		f.logger = logger
	}
}

// WithScanCompleteFn sets a callback function to trigger once a scan has been completed
func WithScanCompleteFn(fn func(b *brew.Brew, batLevel float64) error) func(*Scanner) {
	return func(f *Scanner) {
		f.scanCompleteFn = fn
	}
}
