package rebalance

import (
	"fmt"
	"slices"
	"time"
)

// Defaults; cmd/main.go overrides each from its env var.
const (
	// EAO data older than this is ignored by the rules; above the EAO's 10-minute updates, so a Hold holds in between
	DefaultEAOStaleAfter = 15 * time.Minute
	// Time window to prevent flip-flop moves
	DefaultFlipMoveActionWindow = 30 * time.Minute
	// Share of its request a pod may use, on average or at its peak, before the app needs more
	DefaultGrowAbove = 0.8
	// Share of each request every pod must stay under with one pod less, before the app gives one up
	DefaultShrinkBelow = 0.6
	// Share of the current request a resize adds
	DefaultResizeStep = 0.5
)

// risk conditions
var DefaultRiskConditions = []string{"MemoryPressure", "DiskPressure", "PIDPressure", "NetworkUnavailable"}

// Config holds the configuration for the rebalance logic.
type Config struct {
	EAOStaleAfter        time.Duration
	FlipMoveActionWindow time.Duration
	RiskConditions       []string
	// The app policy every model is given: grow above GrowAbove, shrink below ShrinkBelow, resize by ResizeStep.
	GrowAbove   float64
	ShrinkBelow float64
	ResizeStep  float64
}

// DefaultConfig returns the rebalance settings with every default applied.
func DefaultConfig() Config {
	return Config{
		EAOStaleAfter:        DefaultEAOStaleAfter,
		FlipMoveActionWindow: DefaultFlipMoveActionWindow,
		RiskConditions:       slices.Clone(DefaultRiskConditions),
		GrowAbove:            DefaultGrowAbove,
		ShrinkBelow:          DefaultShrinkBelow,
		ResizeStep:           DefaultResizeStep,
	}
}

// Validate checks that the rebalance configuration is valid.
func (c Config) Validate() error {
	if c.EAOStaleAfter <= 0 {
		return fmt.Errorf("EAOStaleAfter must be > 0, got %v", c.EAOStaleAfter)
	}
	if c.FlipMoveActionWindow <= 0 {
		return fmt.Errorf("FlipMoveActionWindow must be > 0, got %v", c.FlipMoveActionWindow)
	}
	if len(c.RiskConditions) == 0 {
		return fmt.Errorf("RiskConditions must not be empty")
	}
	if c.GrowAbove <= 0 {
		return fmt.Errorf("GrowAbove must be > 0, got %v", c.GrowAbove)
	}
	// At or above GrowAbove, the app would grow back right after giving up a pod.
	if c.ShrinkBelow <= 0 || c.ShrinkBelow >= c.GrowAbove {
		return fmt.Errorf("ShrinkBelow must be > 0 and below GrowAbove (%v), got %v", c.GrowAbove, c.ShrinkBelow)
	}
	if c.ResizeStep <= 0 {
		return fmt.Errorf("ResizeStep must be > 0, got %v", c.ResizeStep)
	}
	return nil
}
