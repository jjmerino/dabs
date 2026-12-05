package engine

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// CONTRACT: an engine too busy to accept a connection (its accept queue full,
// which Linux reports to a unix-socket dial as EAGAIN) is answering, so a
// keeper does not kill it and every connection it serves.
func TestProbeCountsAFullAcceptQueueAsAnswering(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "dabsprobe")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "engine.sock")
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: sock}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	// Fill the queue: nothing accepts, so dials succeed until it is full.
	var held []net.Conn
	t.Cleanup(func() {
		for _, c := range held {
			_ = c.Close()
		}
	})
	full := false
	for i := 0; i < 64 && !full; i++ {
		c, err := net.DialTimeout("unix", sock, 100*time.Millisecond)
		if err != nil {
			full = true
			break
		}
		held = append(held, c)
	}
	if !full {
		t.Skip("the accept queue did not fill")
	}
	if err := probe(sock, 100*time.Millisecond); err != nil {
		t.Fatalf("probe of a live engine with a full queue = %v, want it answering", err)
	}
}
