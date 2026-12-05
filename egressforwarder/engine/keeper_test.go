package engine

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// CONTRACT: when a restart fails, what the keeper says (into the relay's log,
// which sits in the box node's tmp space and can be mounted into the box)
// does not carry the engine's log. The engine log holds what the engine and
// its hook modules print, such as a hook's error message; the full error
// goes to the status file in the engine's own directory.
func TestAFailedRestartDoesNotCopyTheEngineLogToTheRelayLog(t *testing.T) {
	const secret = "s3cret-hook-output"
	bin := t.TempDir()
	fake := "#!/bin/sh\nd=$(dirname \"$1\")\necho \"warning: onRequest hook failed for api.example: token " + secret + "\"\n" +
		"if [ -f \"$d/booted\" ]; then exit 1; fi\ntouch \"$d/booted\"\ntouch \"$d/engine.sock\"\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "bun"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	e, err := Start(dir, Policy{}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(e.Stop)
	// The fake engine's socket is a plain file, so the keeper finds it dead.
	var said bytes.Buffer
	k := NewKeeper(dir, func(format string, args ...any) { fmt.Fprintf(&said, format+"\n", args...) })
	if k.Check() {
		t.Fatal("the restart of an engine that exits at once was reported as working")
	}
	if strings.Contains(said.String(), secret) {
		t.Fatalf("the keeper copied the engine log into what it says:\n%s", said.String())
	}
	if st := k.Status(); !strings.Contains(st.LastError, secret) {
		t.Fatalf("the status file lost why the restart failed: %q", st.LastError)
	}
}
