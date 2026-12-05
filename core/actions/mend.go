package actions

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/jjmerino/dabs/core/door"
	"github.com/jjmerino/dabs/egressforwarder/engine"
)

// Keeping a live box's host-side processes running. A box with a door depends
// on two processes on the host for as long as it is up: the relay that answers
// its door, and, for a box with proxy egress, the engine the relay couples
// each EGRESS crossing to. Neither is the box's own process, so a box outlives
// either one dying, and from inside the box a dead relay or a dead engine looks
// like a connection that is reset on every request.
//
// The relay keeps the engine: it restarts an engine that stops accepting
// connections (door.Relay.KeepEgress, engine.Keeper). Mend keeps the relay: it
// asks the door whether it answers and starts the relay again, with the
// configuration recorded on the box node, when it does not. Keep runs Mend for
// every box on an interval, which is what a long-running process that boots
// boxes calls; `dabs services keep` runs it from the command line.

// How soon a relay that stopped answering again may be restarted again: the
// pause starts at relayRestartFirst and doubles with every restart in a row,
// up to relayRestartAtMost. A relay that has answered for relaySettled since
// its last restart starts the pause over.
const (
	relayRestartFirst  = time.Second
	relayRestartAtMost = 5 * time.Minute
	relaySettled       = 2 * time.Minute
)

// doorProbeWait is how long Mend waits for a door to answer a PING.
const doorProbeWait = 2 * time.Second

// NodeRelay is what a box's relay was started with, and what Mend has done to
// keep it answering. The first four fields are the relay's configuration, the
// same arguments spawnRelay was given; the rest is the record of restarts.
type NodeRelay struct {
	Door    string      `json:"door"`
	Dir     string      `json:"dir,omitempty"`
	Egress  string      `json:"egress,omitempty"`
	Carries []NodeCarry `json:"carries,omitempty"`
	// Restarts counts the relays started after the first one.
	Restarts int `json:"restarts,omitempty"`
	// LastRestart is when the last restart was attempted, RFC 3339 UTC.
	LastRestart string `json:"lastRestart,omitempty"`
	// LastReason is why the relay was restarted then.
	LastReason string `json:"lastReason,omitempty"`
	// LastError is why the last restart failed, empty when it worked.
	LastError string `json:"lastError,omitempty"`
	// Streak counts the restarts since the relay last settled; it sets the
	// pause before the next one.
	Streak int `json:"streak,omitempty"`
}

// NodeCarry is one carried socket as the node records it (door.Carry).
type NodeCarry struct {
	Listen string `json:"listen"`
	Dial   string `json:"dial"`
}

// newNodeRelay records the configuration a relay was started with.
func newNodeRelay(doorPath, dir, egress string, carries []door.Carry) *NodeRelay {
	rec := &NodeRelay{Door: doorPath, Dir: dir, Egress: egress}
	for _, c := range carries {
		rec.Carries = append(rec.Carries, NodeCarry{Listen: c.Listen, Dial: c.Dial})
	}
	return rec
}

// toCarries returns the recorded carried sockets in the form the relay takes.
func (rel *NodeRelay) toCarries() []door.Carry {
	out := make([]door.Carry, len(rel.Carries))
	for i, c := range rel.Carries {
		out[i] = door.Carry{Listen: c.Listen, Dial: c.Dial}
	}
	return out
}

// computePause returns how long Mend waits after the last restart before the
// next one.
func (rel *NodeRelay) computePause() time.Duration {
	d := relayRestartFirst
	for i := 1; i < rel.Streak && d < relayRestartAtMost; i++ {
		d *= 2
	}
	if d > relayRestartAtMost {
		d = relayRestartAtMost
	}
	return d
}

// parseLastRestart parses LastRestart; the zero time when there is none.
func (rel *NodeRelay) parseLastRestart() time.Time {
	t, err := time.Parse(time.RFC3339, rel.LastRestart)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Mend checks the relay of the box named by instance and starts it again
// when its door does not answer, with the configuration recorded on the box
// node. It reports whether it started a relay. A box with no door has nothing
// to mend. A restart that fails is recorded on the node and returned.
func (r Real) Mend(instance string) (bool, error) {
	nodes, err := r.listNodes()
	if err != nil {
		return false, err
	}
	for _, n := range nodes {
		if n.Kind == KindBox && n.Instance == instance {
			return r.mendRelay(n)
		}
	}
	return false, fmt.Errorf("mend: no box %q", instance)
}

// Keep runs Mend for every box that has a relay, every interval, until stop is
// closed, and reports each restart and each failure to log. One Keep per dabs
// home is enough; two would only find each other's work done.
func (r Real) Keep(stop <-chan struct{}, every time.Duration, log io.Writer) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		r.mendAll(log)
		select {
		case <-stop:
			return
		case <-t.C:
		}
	}
}

// mendAll runs one pass of Keep.
func (r Real) mendAll(log io.Writer) {
	nodes, err := r.listNodes()
	if err != nil {
		fmt.Fprintf(log, "keep: %v\n", err)
		return
	}
	for _, n := range nodes {
		if n.Kind != KindBox || n.RelayPID == 0 {
			continue
		}
		restarted, err := r.mendRelay(n)
		switch {
		case err != nil:
			fmt.Fprintf(log, "keep: box %s: %v\n", n.ID, err)
		case restarted:
			fmt.Fprintf(log, "keep: box %s: its relay did not answer and was started again\n", n.ID)
		}
	}
}

// mendRelay is Mend for one box node.
func (r Real) mendRelay(n Node) (bool, error) {
	if n.RelayPID == 0 {
		return false, nil
	}
	rel := n.Relay
	if rel == nil {
		rel = r.rebuildRelay(n)
		if rel == nil {
			return false, fmt.Errorf("box %s: the configuration of its relay was not recorded, so it cannot be started again", n.ID)
		}
	}
	// Two keepers of one dabs home (two `dabs services keep`, or one beside a
	// program that calls Keep) would otherwise both find the door silent and
	// both start a relay: one of the two loses the door's claim and exits, yet
	// its starter sees the door answer and records the dead pid, leaving the
	// live relay on no node. Holding the box's lock from the probe to the
	// record, and reading the node again under it, has the second keeper find
	// the first one's relay answering. reapSidecars takes the same lock.
	unlock, err := r.lockRelay(n.ID)
	if err != nil {
		return false, fmt.Errorf("box %s: %w", n.ID, err)
	}
	defer unlock()
	cur, err := r.readNode(n.ID)
	if err != nil || cur.RelayPID == 0 {
		return false, nil // removed, or reaped, while this waited for the lock
	}
	n = cur
	if n.Relay != nil {
		rel = n.Relay
	}
	probeErr := r.askDoor(rel.Door)
	now := time.Now()
	if probeErr == nil {
		if rel.Streak > 0 && now.Sub(rel.parseLastRestart()) >= relaySettled {
			rel.Streak = 0
			n.Relay = rel
			return false, r.rewriteNode(n)
		}
		return false, nil
	}
	if rel.Streak > 0 && now.Before(rel.parseLastRestart().Add(rel.computePause())) {
		return false, nil
	}
	logPath, err := r.resolveDoorLog(n.ID)
	if err != nil {
		return false, err
	}
	// What is left of the old relay holds the door's claim if it is alive but
	// not answering; the new one cannot open the door until it is gone.
	r.unrelay(n.RelayPID)
	pid, startErr := r.relay(rel.Door, rel.Dir, logPath, rel.Egress, rel.toCarries())
	// The box may have been removed while the relay was starting. A relay
	// started for a node that is gone would be one nothing reaps.
	cur, err = r.readNode(n.ID)
	if err != nil {
		if startErr == nil {
			r.unrelay(pid)
		}
		return false, fmt.Errorf("box %s was removed while its relay was restarted", n.ID)
	}
	rel.Restarts++
	rel.Streak++
	rel.LastRestart = now.UTC().Format(time.RFC3339)
	rel.LastReason = fmt.Sprintf("the door did not answer: %v", probeErr)
	rel.LastError = ""
	if startErr != nil {
		rel.LastError = startErr.Error()
	} else {
		cur.RelayPID = pid
	}
	cur.Relay = rel
	if err := r.rewriteNode(cur); err != nil {
		return startErr == nil, err
	}
	if startErr != nil {
		return false, fmt.Errorf("box %s: start its relay again: %w", n.ID, startErr)
	}
	return true, nil
}

// rebuildRelay rebuilds the relay configuration of a box node written before
// the configuration was recorded, from what the node does record. A recipe
// that carries sockets cannot be rebuilt this way, since the host paths it
// dialed were resolved at boot and not kept; it returns nil then.
func (r Real) rebuildRelay(n Node) *NodeRelay {
	if n.RecipeSpec == nil || len(n.RecipeSpec.Sockets) > 0 {
		return nil
	}
	doorPath, err := r.resolveDoorPath(n.ID)
	if err != nil {
		return nil
	}
	rel := &NodeRelay{Door: doorPath}
	if n.RecipeSpec.Publish {
		dir, err := r.resolveServicesDir(n.ID)
		if err != nil {
			return nil
		}
		rel.Dir = dir
	}
	if n.ProxyDir != "" {
		rel.Egress = engine.SocketPath(n.ProxyDir)
	}
	return rel
}

// rewriteNode writes a node record back, but only while the node still
// exists: writeNode creates the node's directory, and a record written after
// the box was removed would bring back a node with no box.
func (r Real) rewriteNode(n Node) error {
	dir, err := r.resolveNodeDir(n.ID)
	if err != nil {
		return err
	}
	if _, err := r.data.ReadFile(filepath.Join(dir, nodeFile)); err != nil {
		return fmt.Errorf("box %s: its node is gone: %w", n.ID, err)
	}
	return r.writeNode(n)
}

// relayLockName is the file in a box node's directory that Mend and
// reapSidecars lock while they stop or start the box's relay. The node
// directory is the host's: no recipe mounts it into a box, so a box cannot hold
// the lock.
const relayLockName = "relay.lock"

// relayLockWait bounds how long lockRelay waits: longer than one relay start
// (doorReady), so a keeper waits out another keeper's restart, and short
// enough that a box whose lock is stuck costs a pass one box, not the pass.
const relayLockWait = doorReady + 5*time.Second

// lockRelay takes the lock on the relay of the box node id and returns what
// releases it. A node whose directory is not on this host's disk has no relay
// here to race over, so it gets a lock that does nothing.
func (r Real) lockRelay(id string) (func(), error) {
	dir, err := r.resolveNodeDir(id)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, relayLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if errors.Is(err, fs.ErrNotExist) {
		return func() {}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lock the relay: %w", err)
	}
	deadline := time.Now().Add(relayLockWait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("lock the relay: %w", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// pingDoor is the default door probe.
func pingDoor(doorPath string) error { return door.Ping(doorPath, doorProbeWait) }

// SidecarStatus is the state of one host-side process a box depends on.
type SidecarStatus struct {
	PID       int
	Answering bool
	// Restarts, LastRestart, LastReason and LastError are the record of what
	// was done to keep it running (NodeRelay, engine.Status).
	Restarts    int
	LastRestart string
	LastReason  string
	LastError   string
}

// BoxSidecars is the state of a box's relay and proxy engine. A nil field is a
// process the box does not have.
type BoxSidecars struct {
	Relay  *SidecarStatus
	Engine *SidecarStatus
}

// Sidecars reports the state of the relay and proxy engine of the box named by
// instance: whether each answers now, and how often each was restarted.
func (r Real) Sidecars(instance string) (BoxSidecars, error) {
	nodes, err := r.listNodes()
	if err != nil {
		return BoxSidecars{}, err
	}
	for _, n := range nodes {
		if n.Kind == KindBox && n.Instance == instance {
			return r.readSidecars(n), nil
		}
	}
	return BoxSidecars{}, fmt.Errorf("sidecars: no box %q", instance)
}

// readSidecars is Sidecars for one box node.
func (r Real) readSidecars(n Node) BoxSidecars {
	var out BoxSidecars
	if n.RelayPID != 0 {
		s := &SidecarStatus{PID: n.RelayPID}
		rel := n.Relay
		if rel == nil {
			rel = r.rebuildRelay(n)
		}
		if rel != nil {
			s.Answering = r.askDoor(rel.Door) == nil
			s.Restarts, s.LastRestart, s.LastReason, s.LastError = rel.Restarts, rel.LastRestart, rel.LastReason, rel.LastError
		}
		out.Relay = s
	}
	if n.ProxyPID != 0 && n.ProxyDir != "" {
		s := &SidecarStatus{PID: n.ProxyPID}
		if pid := engine.ReadPID(n.ProxyDir); pid > 0 {
			s.PID = pid
		}
		s.Answering = engine.Probe(n.ProxyDir, doorProbeWait) == nil
		if st, err := engine.ReadStatus(n.ProxyDir); err == nil {
			s.Restarts, s.LastRestart, s.LastReason, s.LastError = st.Restarts, st.LastRestart, st.LastReason, st.LastError
		}
		out.Engine = s
	}
	return out
}

// askDoor asks the door at doorPath whether its relay answers, through
// the probe WithDoorProbe set, else a PING.
func (r Real) askDoor(doorPath string) error {
	if r.probeDoor == nil {
		return pingDoor(doorPath)
	}
	return r.probeDoor(doorPath)
}
