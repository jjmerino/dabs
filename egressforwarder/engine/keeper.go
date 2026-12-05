package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// StatusFile is where a keeper records what it did to the engine in its
// directory: how often it restarted it, when, and why. It sits beside the
// engine's other files, so it lives and is reaped with them.
const StatusFile = "engine.status.json"

// Defaults for a keeper's timings.
const (
	// DefaultKeepEvery is how often a keeper asks the engine's socket whether
	// it still accepts connections.
	DefaultKeepEvery = 2 * time.Second
	// DefaultProbeWait is how long one such question may take.
	DefaultProbeWait = time.Second
	// DefaultRestartFirst is the pause after a restart before the next one
	// may follow; it doubles with every restart in a row.
	DefaultRestartFirst = time.Second
	// DefaultRestartAtMost caps that pause.
	DefaultRestartAtMost = time.Minute
	// DefaultSettled is how long a restarted engine must keep answering before
	// the pause starts again from DefaultRestartFirst.
	DefaultSettled = time.Minute
)

// Status is what a keeper has done to one engine. It is kept in StatusFile and
// carried over by the next keeper of the same directory, so the count covers
// the box's life rather than one keeper's.
type Status struct {
	// PID is the engine started last.
	PID int `json:"pid,omitempty"`
	// Restarts counts the engines started after the first one.
	Restarts int `json:"restarts,omitempty"`
	// LastRestart is when the last restart was attempted, RFC 3339 UTC.
	LastRestart string `json:"lastRestart,omitempty"`
	// LastReason is why the engine was restarted then.
	LastReason string `json:"lastReason,omitempty"`
	// LastError is why the last restart failed, empty when it worked.
	LastError string `json:"lastError,omitempty"`
}

// ReadStatus returns the status recorded in dir, or a zero Status when no
// keeper has recorded one.
func ReadStatus(dir string) (Status, error) {
	b, err := os.ReadFile(filepath.Join(dir, StatusFile))
	if os.IsNotExist(err) {
		return Status{}, nil
	}
	if err != nil {
		return Status{}, err
	}
	var s Status
	if err := json.Unmarshal(b, &s); err != nil {
		return Status{}, fmt.Errorf("proxy engine status %s: %w", dir, err)
	}
	return s, nil
}

// Keeper keeps the engine in one directory accepting connections for as long
// as the box it serves is up. It asks the engine's socket at a fixed interval,
// and at once when asked to (Poke); when the socket refuses, it stops whatever
// is left of the engine and starts it again with Resume, pausing between
// restarts in a row so an engine that cannot start is not started in a loop.
//
// The process that runs a keeper is the box's relay, which lives as long as
// the box and already stands between the box and the engine. Its environment
// is the one the engine was first started with, so a restarted engine runs
// with the same environment as well as the same files.
type Keeper struct {
	// Every, Wait, First, AtMost and Settled are the timings above. They are
	// read by Run, so they are set before it is called.
	Every, Wait, First, AtMost, Settled time.Duration

	dir  string
	say  func(format string, args ...any)
	poke chan struct{}

	mu     sync.Mutex
	status Status
	streak int       // restarts since the engine last settled
	last   time.Time // when the last restart was attempted
}

// NewKeeper returns a keeper for the engine in dir that reports what it does
// through say. It carries over the count a previous keeper recorded there.
func NewKeeper(dir string, say func(format string, args ...any)) *Keeper {
	k := &Keeper{
		Every: DefaultKeepEvery, Wait: DefaultProbeWait,
		First: DefaultRestartFirst, AtMost: DefaultRestartAtMost, Settled: DefaultSettled,
		dir: dir, say: say,
		poke: make(chan struct{}, 1),
	}
	if s, err := ReadStatus(dir); err == nil {
		k.status = s
	}
	return k
}

// Poke asks the keeper to check the engine now rather than at its next tick.
// It never blocks: a check already asked for covers this one.
func (k *Keeper) Poke() {
	select {
	case k.poke <- struct{}{}:
	default:
	}
}

// Run checks the engine once at start, then at every tick and every poke,
// until stop is closed.
func (k *Keeper) Run(stop <-chan struct{}) {
	t := time.NewTicker(k.Every)
	defer t.Stop()
	for {
		k.Check()
		select {
		case <-stop:
			return
		case <-t.C:
		case <-k.poke:
		}
	}
}

// Status returns what the keeper has done so far.
func (k *Keeper) Status() Status {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.status
}

// Check asks the engine's socket whether it accepts a connection and, when it
// does not, restarts the engine unless the pause after the last restart has
// not run out. It reports whether it started an engine.
func (k *Keeper) Check() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	err := probe(filepath.Join(k.dir, socketName), k.Wait)
	now := time.Now()
	if err == nil {
		if k.streak > 0 && now.Sub(k.last) >= k.Settled {
			k.streak = 0
		}
		return false
	}
	if k.streak > 0 && now.Before(k.last.Add(k.computePause())) {
		return false
	}
	// The directory goes when the box is reaped. A keeper still running then
	// must not start an engine nothing would ever stop.
	if !Resumable(k.dir) {
		return false
	}
	// Only one keeper restarts the engine in a directory at a time. A second
	// keeper of the same engine (a relay that has not yet exited beside the one
	// that replaced it) waits here, then finds the engine the first one started
	// answering, instead of killing it and removing its socket.
	unlock, lerr := lockDir(k.dir)
	if lerr != nil {
		k.say("egress: lock the engine directory: %v", lerr)
		return false
	}
	defer unlock()
	if err = probe(filepath.Join(k.dir, socketName), k.Wait); err == nil {
		return false
	}
	reason := fmt.Sprintf("the engine did not accept a connection: %v", err)
	k.say("egress: %s — restarting it", reason)
	// An engine whose process is alive but whose socket refuses is of no use
	// to the box, and a second engine cannot bind beside it.
	if pid := ReadPID(k.dir); pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	k.streak++
	k.last = now
	k.status.Restarts++
	k.status.LastRestart = now.UTC().Format(time.RFC3339)
	k.status.LastReason = reason
	k.status.LastError = ""
	// Recorded before the engine starts: a box's next request may get through
	// as soon as the socket is up, and whoever reads the status then should
	// already see this restart.
	k.record()
	e, rerr := Resume(k.dir)
	if rerr != nil {
		// The error can carry the tail of the engine's log, which holds what
		// the engine and its hook modules print, appended across restarts:
		// hook error messages, whose text a credential-injecting module
		// controls, and upstream errors. say writes to the relay's log, in
		// the box node's tmp space, which the box can have mounted. The full
		// error goes to the status file in the engine's own directory; the
		// relay's log only points there.
		k.status.LastError = rerr.Error()
		k.say("egress: the engine did not restart; why is in %s and %s", filepath.Join(k.dir, StatusFile), filepath.Join(k.dir, logFileName))
	} else {
		k.status.PID = e.PID
		k.say("egress: the engine is answering again (pid %d, restart %d)", e.PID, k.status.Restarts)
	}
	k.record()
	return rerr == nil
}

// computePause returns how long the keeper waits after the last restart
// before the next one, given how many restarts came in a row.
func (k *Keeper) computePause() time.Duration {
	d := k.First
	for i := 1; i < k.streak && d < k.AtMost; i++ {
		d *= 2
	}
	if d > k.AtMost {
		d = k.AtMost
	}
	return d
}

// record writes the status beside the engine. A write that fails costs the
// record only; the engine itself was handled either way.
func (k *Keeper) record() {
	b, err := json.MarshalIndent(k.status, "", "  ")
	if err != nil {
		return
	}
	tmp := filepath.Join(k.dir, StatusFile+".tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		k.say("egress: record engine status: %v", err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(k.dir, StatusFile)); err != nil {
		k.say("egress: record engine status: %v", err)
	}
}

// SocketPath returns the socket of the engine laid out in dir.
func SocketPath(dir string) string { return filepath.Join(dir, socketName) }

// Probe reports whether the engine in dir accepts a connection within wait:
// nil when it does, else why not.
func Probe(dir string, wait time.Duration) error { return probe(SocketPath(dir), wait) }

// probe dials the engine's socket and hangs up. A listening socket accepts the
// dial even before the engine reads from it, so this asks only whether a
// process holds the socket open, which is what a dead engine fails.
//
// A dial refused with EAGAIN counts as an answer: on Linux that is how a unix
// socket whose accept queue is full refuses, and only a live listener has a
// queue. Treating it as a dead engine would kill a busy engine and every
// connection it was serving.
func probe(socket string, wait time.Duration) error {
	c, err := net.DialTimeout("unix", socket, wait)
	if errors.Is(err, syscall.EAGAIN) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.Close()
}

// lockName is the file a keeper locks while it restarts the engine beside it.
const lockName = "engine.lock"

// lockDir takes an exclusive lock on dir's lockName, waiting for it, and
// returns what releases it.
func lockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
