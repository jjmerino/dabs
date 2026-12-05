package door

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"time"

	"github.com/jjmerino/dabs/egressforwarder/engine"
)

// The egress crossing: a proxy box's way out rides the same door as everything
// else that crosses its boundary. The box side (the in-box forwarder) opens one
// crossing per proxied connection — a fresh dial each time, never a stream on a
// shared connection, so what identifies a caller stays attached to the
// connection it made — and the relay dials the host proxy's socket for that
// crossing alone. Past the reply the crossing is raw bytes both ways; the relay
// reads nothing.

// VerbEgress opens a crossing carrying one proxied connection out of the box.
// No arguments: where the bytes go is the relay's, decided when the box was
// booted, never the box's to name.
const VerbEgress = "EGRESS"

// EgressHeader is the header a box opens an egress crossing with.
func EgressHeader() Header {
	return Header{Verb: VerbEgress}
}

// DialEgress opens an egress crossing on a box's door and returns it ready to
// carry bytes: dialed, declared, and answered OK. The returned connection's
// reads start with anything the reply read pulled off the wire, so no byte of
// the proxy's answer is lost.
func DialEgress(doorPath string) (net.Conn, error) {
	conn, err := net.Dial("unix", doorPath)
	if err != nil {
		return nil, err
	}
	if err := WriteHeader(conn, EgressHeader()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	if err := ReadReply(br); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return bufferConn(conn, br), nil
}

// startEgressKeeper starts a keeper for the proxy engine behind r.Egress when
// the relay was asked to keep it (KeepEgress) and the socket sits in a
// directory the engine can be resumed from. It returns the channel that stops
// the keeper, or nil when no keeper was started. An Egress that is some other
// program's socket is only dialed, never restarted.
func (r *Relay) startEgressKeeper() chan struct{} {
	if !r.KeepEgress || r.Egress == "" {
		return nil
	}
	dir := filepath.Dir(r.Egress)
	if !engine.Resumable(dir) {
		return nil
	}
	k := engine.NewKeeper(dir, r.say)
	stop := make(chan struct{})
	r.mu.Lock()
	r.keeper = k
	r.mu.Unlock()
	go k.Run(stop)
	return stop
}

// egressMissed tells the engine's keeper, if there is one, that an egress
// crossing could not reach the engine.
func (r *Relay) egressMissed() {
	r.mu.Lock()
	k := r.keeper
	r.mu.Unlock()
	if k != nil {
		k.Poke()
	}
}

// egress serves one egress crossing: it dials the host proxy's socket for this
// crossing alone and couples the two. The dial is held like a carried one —
// the proxy restarting mid-crossing answers the crossing that caught it down —
// and a crossing that outwaits DialWait is closed by itself. A dial that fails
// pokes the engine's keeper, so an engine that died is started again while
// this crossing still waits for it.
func (r *Relay) egress(conn net.Conn, br *bufio.Reader, h Header) {
	if len(h.Args) != 0 {
		_ = WriteReply(conn, fmt.Errorf("door: %s takes no arguments", VerbEgress))
		_ = conn.Close()
		return
	}
	if r.Egress == "" {
		_ = WriteReply(conn, errors.New("this box has no proxy egress — nothing stands behind this door's "+VerbEgress))
		_ = conn.Close()
		return
	}
	host, err := r.dialHeld(r.Egress, r.egressMissed)
	if err != nil {
		r.say("egress: %s did not answer for %s: %v", r.Egress, r.DialWait, err)
		_ = WriteBusy(conn, fmt.Errorf("door: the egress proxy did not answer"))
		_ = conn.Close()
		return
	}
	if err := WriteReply(conn, nil); err != nil {
		_ = host.Close()
		_ = conn.Close()
		return
	}
	// The crossing carries bytes now, at whatever pace the two ends work; a
	// deadline set for the header would cut a healthy transfer.
	_ = conn.SetDeadline(time.Time{})
	defer conn.Close()
	defer host.Close()
	Couple(bufferConn(conn, br), host)
}
