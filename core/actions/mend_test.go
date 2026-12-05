package actions_test

// Contract tests for Mend: a box's relay that stops answering is started
// again with the configuration its node recorded at boot, each restart is
// counted on the node, restarts in a row are paced, and the relay that runs
// now is the one a teardown reaps.

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/jjmerino/dabs/core/actions"
	"github.com/jjmerino/dabs/core/params"
	"github.com/jjmerino/dabs/core/sandbox"
)

const publishRecipe = `recipes:
  m:
    image: img
    command: [sh]
    publish: true
`

// bootPublishingBox boots a box whose recipe grants publishing, so it has a
// door and a relay, and leaves it up. The door probe answers with what the
// returned error points at: nil, the door answers.
func bootPublishingBox(t *testing.T) (actions.Real, *fakeData, *error) {
	t.Helper()
	fd := baseData()
	drv := &fakeDriver{built: map[string]bool{"img": true}, infos: []sandbox.Info{{Name: "img-inst", Driver: "fake"}}}
	var down error
	r := newReal(publishRecipe, fd, drv).WithDoorProbe(func(string) error { return down })
	captureStdout(t, func() {
		if err := r.Recipe(params.Recipe{Args: []string{"m"}, NoCommand: true, NodeName: "mybox"}); err != nil {
			t.Fatalf("Recipe: %v", err)
		}
	})
	if len(fd.relays) != 1 {
		t.Fatalf("relays started = %+v, want exactly one", fd.relays)
	}
	return r, fd, &down
}

// boxRecord reads the box node's record back.
func boxRecord(t *testing.T, fd *fakeData) actions.Node {
	t.Helper()
	var n actions.Node
	if err := json.Unmarshal(fd.files["/home/t/.dabs/nodes/mybox/dabs-node.json"], &n); err != nil {
		t.Fatalf("box node: %v", err)
	}
	return n
}

// CONTRACT: a box's node records what its relay was started with, so the
// relay can be started again the same way.
func TestABoxRecordsItsRelayConfiguration(t *testing.T) {
	_, fd, _ := bootPublishingBox(t)
	n := boxRecord(t, fd)
	if n.Relay == nil {
		t.Fatal("the box node does not record its relay's configuration")
	}
	if n.Relay.Door != fd.relays[0].door || n.Relay.Dir != fd.relays[0].dir || n.Relay.Egress != fd.relays[0].egress {
		t.Errorf("recorded relay = %+v, want the arguments it was started with %+v", n.Relay, fd.relays[0])
	}
}

// CONTRACT: Mend leaves a relay that answers alone.
func TestMendLeavesAnAnsweringRelayAlone(t *testing.T) {
	r, fd, _ := bootPublishingBox(t)
	restarted, err := r.Mend("img-inst")
	if err != nil || restarted {
		t.Fatalf("Mend = %v, %v; want nothing done", restarted, err)
	}
	if len(fd.relays) != 1 || len(fd.reaped) != 0 {
		t.Errorf("relays started %d, reaped %v; want no change", len(fd.relays), fd.reaped)
	}
}

// CONTRACT: a relay whose door does not answer is stopped and started again
// with the same arguments; the node records the new pid and the restart.
func TestMendRestartsARelayThatDoesNotAnswer(t *testing.T) {
	r, fd, down := bootPublishingBox(t)
	*down = errors.New("connection refused")
	restarted, err := r.Mend("img-inst")
	if err != nil || !restarted {
		t.Fatalf("Mend = %v, %v; want the relay started again", restarted, err)
	}
	if len(fd.reaped) != 1 || fd.reaped[0] != 4001 {
		t.Errorf("reaped = %v, want the old relay (4001)", fd.reaped)
	}
	if len(fd.relays) != 2 {
		t.Fatalf("relays started = %d, want 2", len(fd.relays))
	}
	first, again := fd.relays[0], fd.relays[1]
	if again.door != first.door || again.dir != first.dir || again.egress != first.egress || again.log != first.log {
		t.Errorf("restarted with %+v, want the first relay's arguments %+v", again, first)
	}
	n := boxRecord(t, fd)
	if n.RelayPID != 4002 {
		t.Errorf("node relay pid = %d, want the new relay's 4002", n.RelayPID)
	}
	if n.Relay.Restarts != 1 || n.Relay.LastRestart == "" || n.Relay.LastReason == "" {
		t.Errorf("node relay record = %+v, want one restart with its time and reason", n.Relay)
	}
	s, err := r.Sidecars("img-inst")
	if err != nil {
		t.Fatal(err)
	}
	if s.Relay == nil || s.Relay.Restarts != 1 || s.Relay.PID != 4002 {
		t.Errorf("Sidecars relay = %+v, want pid 4002 after 1 restart", s.Relay)
	}
}

// CONTRACT: a relay that does not answer again right after a restart waits
// out the pause before it is restarted again.
func TestMendPacesRestartsInARow(t *testing.T) {
	r, fd, down := bootPublishingBox(t)
	*down = errors.New("connection refused")
	if _, err := r.Mend("img-inst"); err != nil {
		t.Fatal(err)
	}
	restarted, err := r.Mend("img-inst")
	if err != nil || restarted {
		t.Fatalf("second Mend = %v, %v; want it to wait out the pause", restarted, err)
	}
	if len(fd.relays) != 2 {
		t.Errorf("relays started = %d, want 2", len(fd.relays))
	}
}

// CONTRACT: a restart that fails is recorded on the node and returned, and
// the node keeps the pid it had.
func TestMendRecordsARestartThatFailed(t *testing.T) {
	r, fd, down := bootPublishingBox(t)
	*down = errors.New("connection refused")
	fd.relayErr = errors.New("no executable")
	restarted, err := r.Mend("img-inst")
	if err == nil || restarted {
		t.Fatalf("Mend = %v, %v; want the failure returned", restarted, err)
	}
	n := boxRecord(t, fd)
	if n.Relay.LastError == "" || n.Relay.Restarts != 1 {
		t.Errorf("node relay record = %+v, want the failed restart recorded", n.Relay)
	}
}

// CONTRACT: removing a box after its relay was restarted reaps the relay that
// runs now, not only the one that was started first.
func TestRemovingAMendedBoxReapsTheRelayThatRunsNow(t *testing.T) {
	r, fd, down := bootPublishingBox(t)
	*down = errors.New("connection refused")
	if _, err := r.Mend("img-inst"); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() {
		if err := r.Rm(params.Rm{Node: "mybox", Yes: true}); err != nil {
			t.Fatalf("Rm: %v", err)
		}
	})
	if last := fd.reaped[len(fd.reaped)-1]; last != 4002 {
		t.Errorf("reaped = %v, want the restarted relay (4002) last", fd.reaped)
	}
}

// CONTRACT: a box node that outlives its box (a teardown keeps a node whose
// volume space holds files) no longer names a relay, so Mend does not start a
// relay for a box that is gone.
func TestMendLeavesTheNodeOfARemovedBoxAlone(t *testing.T) {
	r, fd, down := bootPublishingBox(t)
	vol := "/home/t/.dabs/nodes/mybox/volume"
	fd.dirs[vol] = []string{"keep.txt"}
	fd.files[vol+"/keep.txt"] = []byte("kept")
	captureStdout(t, func() {
		if err := r.Rm(params.Rm{Node: "mybox", Yes: true}); err != nil {
			t.Fatalf("Rm: %v", err)
		}
	})
	if _, ok := fd.files["/home/t/.dabs/nodes/mybox/dabs-node.json"]; !ok {
		t.Fatal("the node was removed; this test needs a node that outlives its box")
	}
	if n := boxRecord(t, fd); n.RelayPID != 0 || n.Relay != nil {
		t.Errorf("node after its box was removed = relay pid %d, relay %+v; want neither", n.RelayPID, n.Relay)
	}
	*down = errors.New("connection refused")
	restarted, err := r.Mend("img-inst")
	if err != nil || restarted {
		t.Fatalf("Mend = %v, %v; want nothing done for a box that is gone", restarted, err)
	}
	if len(fd.relays) != 1 {
		t.Errorf("relays started = %d, want only the first", len(fd.relays))
	}
}
