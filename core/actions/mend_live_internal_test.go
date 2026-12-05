package actions

// A live test of keeping a box's egress up: a real relay process, a real proxy
// engine under bun, and the real in-box forwarder on a loopback port, with an
// HTTPS origin behind them. It kills the relay and the engine the way a host
// process manager stopping a service would, and then the engine alone, and
// checks that the next request through the forwarder succeeds each time.

import (
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jjmerino/dabs/core/data"
	"github.com/jjmerino/dabs/core/door"
	"github.com/jjmerino/dabs/core/sandbox"
	"github.com/jjmerino/dabs/egressforwarder/engine"
	"github.com/jjmerino/dabs/egressforwarder/forwarder"
)

// relayChildEnv makes the test binary act as `dabs services relay`, so a test
// can start a relay as a process of its own, the way dabs does.
const relayChildEnv = "DABS_TEST_RELAY_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(relayChildEnv) == "1" && len(os.Args) > 2 && os.Args[1] == "services" && os.Args[2] == "relay" {
		os.Exit(runRelayChild(os.Args[3:]))
	}
	os.Exit(m.Run())
}

// runRelayChild serves a relay from the flags spawnRelayFrom passes.
func runRelayChild(args []string) int {
	fs := flag.NewFlagSet("relay", flag.ContinueOnError)
	doorPath := fs.String("door", "", "")
	dir := fs.String("dir", "", "")
	egress := fs.String("egress", "", "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := door.Run(*doorPath, *dir, *egress, nil, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func TestEgressComesBackAfterTheRelayAndEngineAreKilled(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not on PATH; the proxy engine runs under bun")
	}
	home, err := os.MkdirTemp("/tmp", "dabskeep")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv(relayChildEnv, "1")
	// The origin is on loopback, which the engine refuses unless told.
	t.Setenv("DABS_EGRESS_ALLOW_LOCAL", "127.0.0.1")

	r := New(map[string]sandbox.Driver{}, nil, fstest.MapFS{}, data.OS{}).WithRelayExecutable(os.Args[0])

	engineDir := filepath.Join(home, "engine")
	eng, err := engine.Start(engineDir, engine.Policy{}, []engine.HopConfig{})
	if err != nil {
		t.Fatalf("start engine: %v", err)
	}
	const id, instance = "livebox", "livebox-inst"
	doorPath, err := r.resolveDoorPath(id)
	if err != nil {
		t.Fatal(err)
	}
	logPath, err := r.resolveDoorLog(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(doorPath), 0o700); err != nil {
		t.Fatal(err)
	}
	pid, err := r.relay(doorPath, "", logPath, eng.Socket, nil)
	if err != nil {
		t.Fatalf("start relay: %v", err)
	}
	if err := r.writeNode(Node{
		ID: id, Kind: KindBox, Instance: instance, Created: stampNow(),
		ProxyPID: eng.PID, ProxyDir: engineDir,
		RelayPID: pid, Relay: newNodeRelay(doorPath, "", eng.Socket, nil),
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(logPath)
			t.Logf("relay log:\n%s", b)
			b, _ = os.ReadFile(filepath.Join(engineDir, "engine.log"))
			t.Logf("engine log:\n%s", b)
		}
		r.reapSidecars(instance)
	})

	// The in-box half: what the box's https_proxy points at.
	port := freePort(t)
	go func() { _, _ = forwarder.Run(doorPath, port, nil) }()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "origin answered")
	}))
	t.Cleanup(origin.Close)
	get := proxiedGet(t, origin, port)

	if err := get(); err != nil {
		t.Fatalf("a request before anything was killed failed: %v", err)
	}

	// A process manager stopping the service that booted the box kills every
	// host process it started and leaves the box running.
	killGroup(t, pid)
	killGroup(t, engine.ReadPID(engineDir))
	waitRefused(t, doorPath)
	if err := get(); err == nil {
		t.Fatal("a request with the relay and the engine dead succeeded; the test is not killing them")
	}
	restarted, err := r.Mend(instance)
	if err != nil || !restarted {
		t.Fatalf("Mend = %v, %v; want the relay started again", restarted, err)
	}
	if err := get(); err != nil {
		t.Fatalf("the first request after Mend failed: %v", err)
	}
	s, err := r.Sidecars(instance)
	if err != nil {
		t.Fatal(err)
	}
	if s.Relay == nil || !s.Relay.Answering || s.Relay.Restarts != 1 {
		t.Errorf("relay = %+v; want answering after 1 restart", s.Relay)
	}
	if s.Engine == nil || !s.Engine.Answering || s.Engine.Restarts != 1 {
		t.Errorf("engine = %+v; want answering after 1 restart", s.Engine)
	}

	// The engine alone dies: the relay brings it back with no Mend at all.
	killGroup(t, engine.ReadPID(engineDir))
	if err := get(); err != nil {
		t.Fatalf("the first request after the engine was killed failed: %v", err)
	}
	if st, err := engine.ReadStatus(engineDir); err != nil || st.Restarts != 2 {
		t.Errorf("engine status = %+v, %v; want 2 restarts", st, err)
	}
	if restarted, err := r.Mend(instance); err != nil || restarted {
		t.Errorf("Mend on a relay that answers = %v, %v; want nothing done", restarted, err)
	}
}

// proxiedGet returns a function that fetches origin through the forwarder on
// port, with a new connection every time, and checks the body.
func proxiedGet(t *testing.T, origin *httptest.Server, port int) func() error {
	t.Helper()
	proxyURL, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig := origin.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			TLSClientConfig:   tlsConfig,
			DisableKeepAlives: true,
		},
	}
	return func() error {
		resp, err := client.Get(origin.URL)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "origin answered") {
			return fmt.Errorf("status %d, body %q", resp.StatusCode, body)
		}
		return nil
	}
}

// freePort returns a loopback TCP port nothing listens on.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// killGroup kills the process group pid leads and waits until it is gone.
func killGroup(t *testing.T, pid int) {
	t.Helper()
	if pid <= 0 {
		t.Fatalf("no pid to kill")
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill %d: %v", pid, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitRefused waits until the door at path no longer answers.
func waitRefused(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if door.Ping(path, 100*time.Millisecond) != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the door %s still answers", path)
}

// Two keepers of one dabs home find the same relay dead at once. Exactly one
// starts a relay, and the pid the node records is the relay that answers, so
// the relay that runs is the one a teardown reaps.
func TestTwoKeepersAtOnceStartOneRelayAndRecordIt(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "dabskeep2")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv(relayChildEnv, "1")
	r := New(map[string]sandbox.Driver{}, nil, fstest.MapFS{}, data.OS{}).WithRelayExecutable(os.Args[0])

	const id, instance = "twobox", "twobox-inst"
	doorPath, err := r.resolveDoorPath(id)
	if err != nil {
		t.Fatal(err)
	}
	logPath, err := r.resolveDoorLog(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(doorPath), 0o700); err != nil {
		t.Fatal(err)
	}
	pid, err := r.relay(doorPath, "", logPath, "", nil)
	if err != nil {
		t.Fatalf("start relay: %v", err)
	}
	if err := r.writeNode(Node{
		ID: id, Kind: KindBox, Instance: instance, Created: stampNow(),
		RelayPID: pid, Relay: newNodeRelay(doorPath, "", "", nil),
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.reapSidecars(instance) })
	killGroup(t, pid)
	waitRefused(t, doorPath)

	type result struct {
		restarted bool
		err       error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			restarted, err := r.Mend(instance)
			results <- result{restarted, err}
		}()
	}
	starts := 0
	for i := 0; i < 2; i++ {
		res := <-results
		if res.err != nil {
			t.Errorf("Mend: %v", res.err)
		}
		if res.restarted {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("relays started = %d, want 1", starts)
	}
	n, err := r.readNode(id)
	if err != nil {
		t.Fatal(err)
	}
	if n.RelayPID == 0 || syscall.Kill(n.RelayPID, 0) != nil {
		t.Fatalf("the node records relay pid %d, which is not running", n.RelayPID)
	}
	if n.Relay == nil || n.Relay.Restarts != 1 {
		t.Errorf("node relay record = %+v, want 1 restart", n.Relay)
	}
	// The recorded relay is the one that answers: stopping it silences the door.
	killGroup(t, n.RelayPID)
	waitRefused(t, doorPath)
}
