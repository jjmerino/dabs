package actions

import (
	"testing"
	"time"
)

// CONTRACT: the pause before a relay is restarted again doubles from one
// second and never passes relayRestartAtMost, however long the run.
func TestRelayPauseIsBounded(t *testing.T) {
	for streak, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 9: 256 * time.Second, 10: 5 * time.Minute, 1000: 5 * time.Minute} {
		rel := &NodeRelay{Streak: streak}
		if got := rel.computePause(); got != want {
			t.Errorf("pause after %d restarts = %s, want %s", streak, got, want)
		}
	}
}
