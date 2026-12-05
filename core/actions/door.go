package actions

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jjmerino/dabs/core/door"
	"github.com/jjmerino/dabs/core/proxy"
)

// The policy around the box door: where a box's door socket lives, who is
// allowed one, and the lifetime of the host-side relay that answers it. The
// protocol and the relay itself are core/door; what dabs does with them is
// here.

// doorFileName is the box node's door socket, in its tmp space. The host relay
// listens there and the box dials it; nothing else on the host uses it, and it
// is reaped with the node like any other scratch.
const doorFileName = "door.sock"

// doorLogFileName is where a box's relay writes what it did — a debugging
// trail beside the socket it serves.
const doorLogFileName = "door.log"

// doorReady is how long a boot waits for a freshly started relay to be
// listening. The box is booted next, and a driver that carries a socket into a
// box needs the socket to exist before the box does.
const doorReady = 5 * time.Second

// startRelay starts a box's door relay and returns its pid. It is a field on
// Real so a test can drive the boot without spawning a process; the default
// spawns one (spawnRelay). dir is the registry a box that may publish gets
// ("" for one that may not); egress is the proxy engine's socket the relay
// couples EGRESS crossings to ("" for a box with no proxy egress); carries
// are the recipe's host sockets, one relay listener each.
type startRelay func(doorPath, dir, logPath, egress string, carries []door.Carry) (int, error)

// resolveDoorPath returns the host path of a box node's door socket.
func (r Real) resolveDoorPath(nodeID string) (string, error) {
	tmp, err := r.resolveNodeSpace(nodeID, SpaceTmp)
	if err != nil {
		return "", err
	}
	return filepath.Join(tmp, doorFileName), nil
}

// resolveDoorLog returns the host path of a box node's relay log.
func (r Real) resolveDoorLog(nodeID string) (string, error) {
	tmp, err := r.resolveNodeSpace(nodeID, SpaceTmp)
	if err != nil {
		return "", err
	}
	return filepath.Join(tmp, doorLogFileName), nil
}

// spawnRelay starts a relay for one box as a detached child of this process,
// serving `services relay` from its own executable — dabs, when the CLI is
// what booted the box. A LIBRARY consumer's executable is not dabs and cannot
// serve the verb; it names a dabs binary with WithRelayExecutable instead.
// spawnRelay returns once the relay is listening — the box is booted next, and
// a driver carries a socket into a box by binding a path that must already be
// there.
func spawnRelay(doorPath, dir, logPath, egress string, carries []door.Carry) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("door relay: %w", err)
	}
	return spawnRelayFrom(exe, doorPath, dir, logPath, egress, carries)
}

// spawnRelayFrom starts exe as one box's relay and returns its pid.
//
// The relay outlives the process that started it, so its stdio must not be
// this one's: a child holding this process's stderr keeps that pipe open and
// hangs whoever reads its output. It logs to a file and leads its own session,
// so reaping its pid takes the whole thing.
func spawnRelayFrom(exe, doorPath, dir, logPath, egress string, carries []door.Carry) (int, error) {
	logFile, err := openRelayLog(logPath)
	if err != nil {
		return 0, fmt.Errorf("door relay: %w", err)
	}
	defer logFile.Close()
	args := []string{"services", "relay", "--door", doorPath}
	if dir != "" {
		args = append(args, "--dir", dir)
	}
	if egress != "" {
		args = append(args, "--egress", egress)
	}
	for _, c := range carries {
		args = append(args, "--carry", c.Listen+"="+c.Dial)
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("door relay: %w", err)
	}
	pid := cmd.Process.Pid
	// Collect the relay's exit status when it ends, so a dead relay does not
	// stay a zombie while this process lives.
	go func() { _ = cmd.Wait() }()
	// The relay is ready when it answers on the door. Seeing the socket file is
	// not enough: a relay that died leaves its file behind, and a relay started
	// again for the same box would be taken as ready before it bound.
	deadline := time.Now().Add(doorReady)
	for time.Now().Before(deadline) {
		if err := door.Ping(doorPath, 100*time.Millisecond); err == nil {
			return pid, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	reapRelay(pid)
	// The relay's own log says what stopped it; a bare timeout says nothing.
	return 0, fmt.Errorf("door relay did not open %s: %s", doorPath, relayLogTail(logFile))
}

// relayLogTailBytes is how much of the end of a relay log relayLogTail reads.
const relayLogTailBytes = 64 << 10

// openRelayLog opens a box's relay log for the relay to append to, creating
// it when it is missing. It is appended to, not truncated: a relay started
// again for a live box keeps what the previous one wrote before it stopped.
//
// The log sits in the box node's tmp space, which a box can have mounted
// writable (a detached command's log directory is that space), and Mend
// starts a relay again while the box runs; the box can force that by removing
// its door socket. So the box may have put something else at logPath. A
// symlink there is refused, not followed: following it would have this
// process create or append to whichever host file the box named, with lines
// the box partly chooses (a refused crossing logs the box's opening line).
// Anything but a regular file is refused as well, and the open does not wait:
// a FIFO there would otherwise hold the open, and with it every box Keep
// mends after this one, for as long as nothing reads it.
func openRelayLog(logPath string) (*os.File, error) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_RDWR|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o644)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("relay log %s is not a regular file", logPath)
	}
	return f, nil
}

// relayLogTail returns the last lines a relay wrote to f, for an error
// message. It reads at most relayLogTailBytes from the end of f, through the
// descriptor openRelayLog checked rather than by path.
func relayLogTail(f *os.File) string {
	st, err := f.Stat()
	if err != nil {
		return "(the relay said nothing)"
	}
	off := st.Size() - relayLogTailBytes
	if off < 0 {
		off = 0
	}
	b := make([]byte, st.Size()-off)
	n, _ := f.ReadAt(b, off)
	b = b[:n]
	if len(strings.TrimSpace(string(b))) == 0 {
		return "(the relay said nothing)"
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > 6 {
		lines = lines[len(lines)-6:]
	}
	return strings.Join(lines, "\n")
}

// reapRelay stops a box's door relay — its whole process group, since it leads
// its own session. A zero pid means the box was never granted a door.
func reapRelay(pid int) {
	if pid == 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// reapSidecars stops the host-side processes one box owns — its door relay and
// its proxy engine. Both pids live on the box node, so this must run BEFORE
// the node record is removed, and it works from any dabs process, including one
// that started neither. The relay goes first: it restarts an engine that stops
// answering, so stopping the engine while the relay lives could have the relay
// start another one.
//
// The node forgets its relay once the relay is stopped. A node can outlive its
// box (a teardown keeps a node whose held or volume space holds files), and a
// node that still named a relay would have Mend start one for a box that is
// gone. The relay lock keeps a Mend that is running now from starting a relay
// between the stop and the record.
func (r Real) reapSidecars(instance string) {
	r.reapRelayOf(instance)
	proxy.Reap(r.boxProxy(instance))
}

// reapRelayOf stops the relay of the box named by instance and clears it from
// the box's node.
func (r Real) reapRelayOf(instance string) {
	nodes, err := r.listNodes()
	if err != nil {
		return
	}
	for _, n := range nodes {
		if n.Kind != KindBox || n.Instance != instance {
			continue
		}
		// A box with no door has no relay, and asking to stop one that never
		// existed is not a no-op worth making: the pid is the whole handle, so
		// no pid is no call.
		if n.RelayPID == 0 {
			return
		}
		if unlock, lerr := r.lockRelay(n.ID); lerr == nil {
			defer unlock()
			if cur, rerr := r.readNode(n.ID); rerr == nil {
				n = cur // a Mend before this may have started another relay
			}
		}
		if n.RelayPID != 0 {
			r.unrelay(n.RelayPID)
		}
		n.RelayPID, n.Relay = 0, nil
		_ = r.rewriteNode(n)
		return
	}
}

// boxRelay returns the door relay's pid as recorded on the box node named by
// instance, or 0 when the box has no door.
func (r Real) boxRelay(instance string) int {
	nodes, err := r.listNodes()
	if err != nil {
		return 0
	}
	for _, n := range nodes {
		if n.Kind == KindBox && n.Instance == instance {
			return n.RelayPID
		}
	}
	return 0
}
