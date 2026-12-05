package engine

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// startRealEngine starts the engine under bun in a fresh directory, and stops
// whatever engine runs from it when the test ends.
func startRealEngine(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not on PATH; the proxy engine runs under bun")
	}
	dir, err := os.MkdirTemp("/tmp", "dabskeeper")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pid := ReadPID(dir); pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		_ = os.RemoveAll(dir)
	})
	if _, err := Start(dir, Policy{}, []HopConfig{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return dir
}

// killEngine kills the engine running from dir and waits until its socket
// refuses.
func killEngine(t *testing.T, dir string) {
	t.Helper()
	if err := syscall.Kill(-ReadPID(dir), syscall.SIGKILL); err != nil {
		t.Fatalf("kill engine: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for Probe(dir, 100*time.Millisecond) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the killed engine still accepts connections")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// CONTRACT: a keeper restarts an engine that stopped accepting connections,
// with the same CA, and records the restart beside it.
func TestKeeperRestartsADeadEngineWithItsCA(t *testing.T) {
	dir := startRealEngine(t)
	ca, err := os.ReadFile(filepath.Join(dir, "ca", "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	k := NewKeeper(dir, t.Logf)
	if k.Check() {
		t.Fatal("the keeper restarted an engine that was answering")
	}
	killEngine(t, dir)
	if !k.Check() {
		t.Fatal("the keeper did not restart a dead engine")
	}
	if err := Probe(dir, time.Second); err != nil {
		t.Fatalf("the restarted engine does not accept connections: %v", err)
	}
	again, err := os.ReadFile(filepath.Join(dir, "ca", "ca.crt"))
	if err != nil || !bytes.Equal(ca, again) {
		t.Error("the restarted engine minted a new CA; the box trusts the first one")
	}
	st, err := ReadStatus(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Restarts != 1 || st.PID != ReadPID(dir) || st.LastRestart == "" || st.LastReason == "" || st.LastError != "" {
		t.Errorf("status = %+v, want one restart of pid %d with its time and reason", st, ReadPID(dir))
	}
	// A later keeper of the same directory carries the count on.
	if got := NewKeeper(dir, t.Logf).Status().Restarts; got != 1 {
		t.Errorf("a new keeper starts from %d restarts, want 1", got)
	}
}

// CONTRACT: a keeper pauses between restarts in a row, and the pause runs
// out.
func TestKeeperPacesRestartsInARow(t *testing.T) {
	dir := startRealEngine(t)
	k := NewKeeper(dir, t.Logf)
	// Long enough that the restart (a bun boot) and the second kill fit
	// inside it on a loaded host.
	k.First = 3 * time.Second
	killEngine(t, dir)
	if !k.Check() {
		t.Fatal("the keeper did not restart a dead engine")
	}
	killEngine(t, dir)
	if k.Check() {
		t.Fatal("the keeper restarted again inside the pause")
	}
	time.Sleep(k.First)
	if !k.Check() {
		t.Fatal("the keeper did not restart once the pause ran out")
	}
	if got := k.Status().Restarts; got != 2 {
		t.Errorf("restarts = %d, want 2", got)
	}
}

// CONTRACT: a keeper whose directory was removed with its box starts nothing.
func TestKeeperStartsNothingForAReapedBox(t *testing.T) {
	dir := startRealEngine(t)
	k := NewKeeper(dir, t.Logf)
	killEngine(t, dir)
	if err := os.Remove(filepath.Join(dir, configName)); err != nil {
		t.Fatal(err)
	}
	if k.Check() {
		t.Fatal("the keeper started an engine for a directory that was reaped")
	}
}

// CONTRACT: the pause between restarts in a row doubles from First and never
// passes AtMost, however long the run of restarts.
func TestKeeperPauseIsBounded(t *testing.T) {
	k := NewKeeper(t.TempDir(), t.Logf)
	for streak, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 6: 32 * time.Second, 7: time.Minute, 1000: time.Minute} {
		k.streak = streak
		if got := k.computePause(); got != want {
			t.Errorf("pause after %d restarts = %s, want %s", streak, got, want)
		}
	}
}
