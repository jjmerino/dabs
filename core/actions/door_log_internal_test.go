package actions

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// CONTRACT: a relay started again for a live box does not follow a symlink
// the box put at its log path. The log is in the node's tmp space, which a
// box can have mounted writable; following the link would have dabs create or
// append to a host file the box chose, with lines the box partly writes.
func TestRelayLogSymlinkIsNotFollowed(t *testing.T) {
	space := t.TempDir()
	host := t.TempDir()
	target := filepath.Join(host, "profile")
	logPath := filepath.Join(space, doorLogFileName)
	if err := os.Symlink(target, logPath); err != nil {
		t.Fatal(err)
	}
	_, err := spawnRelayFrom(filepath.Join(space, "no-such-relay"), filepath.Join(space, doorFileName), "", logPath, "", nil)
	if err == nil {
		t.Fatal("a relay started with a symlinked log")
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("the symlink's target was created through the relay log (lstat: %v)", err)
	}
}

// CONTRACT: a FIFO at the relay log path is refused at once instead of
// holding the restart (and every box mended after it) until something reads.
func TestRelayLogFIFODoesNotBlock(t *testing.T) {
	space := t.TempDir()
	logPath := filepath.Join(space, doorLogFileName)
	if err := syscall.Mkfifo(logPath, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := spawnRelayFrom(filepath.Join(space, "no-such-relay"), filepath.Join(space, doorFileName), "", logPath, "", nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a relay started with a FIFO for its log")
		}
	case <-time.After(3 * time.Second):
		// Unblock the stuck open so the test process can exit.
		if f, err := os.OpenFile(logPath, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			defer f.Close()
		}
		t.Fatal("starting a relay blocked on a FIFO at its log path")
	}
}
