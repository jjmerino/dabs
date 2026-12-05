package actions

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/jjmerino/dabs/core/door"
	"github.com/jjmerino/dabs/core/params"
	"github.com/jjmerino/dabs/core/services"
	"github.com/jjmerino/dabs/core/tui"
)

// servicesSubdir is the directory, inside a box node's tmp space, that the
// box's door relay publishes into. Naming it under tmp is what makes a
// published service die with the box: `rm` reaps that space without asking.
const servicesSubdir = "services"

// portsFileName is the store of name → host port assignments, under ~/.dabs. A
// service keeps its port across boxes, so a URL survives a re-up.
const portsFileName = "service-ports.json"

// resolveServicesDir returns the host directory a box node's relay publishes
// its services into.
func (r Real) resolveServicesDir(nodeID string) (string, error) {
	tmp, err := r.resolveNodeSpace(nodeID, SpaceTmp)
	if err != nil {
		return "", err
	}
	return filepath.Join(tmp, servicesSubdir), nil
}

// resolvePortsFile returns the path of the port-assignment store.
func (r Real) resolvePortsFile() (string, error) {
	home, err := r.data.HomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".dabs", portsFileName), nil
}

// Services runs `dabs services [serve | relay | keep]`: with no subcommand it
// lists what the boxes publish; `serve` forwards each one from a stable
// loopback port and serves an index of them until interrupted; `relay` answers
// ONE box's door, which is what dabs starts for a box whose recipe grants
// publishing; `keep` starts again every relay that stops answering, until
// interrupted.
func (r Real) Services(p params.Services) error {
	switch {
	case p.Relay:
		carries := make([]door.Carry, len(p.Carries))
		for i, c := range p.Carries {
			carries[i] = door.Carry{Listen: c.Listen, Dial: c.Dial}
		}
		return door.Run(p.Door, p.Dir, p.Egress, carries, os.Stderr)
	case p.Serve:
		return r.serveServices()
	case p.Keep:
		return r.keepServices(p.Every)
	}
	return r.listServices()
}

// scanServices reads every box node's services directory and returns what the
// boxes are publishing, each service stamped with the node and instance that
// published it.
func (r Real) scanServices() ([]services.Service, error) {
	nodes, err := r.listNodes()
	if err != nil {
		return nil, err
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
	var out []services.Service
	for _, n := range nodes {
		if n.Kind != KindBox {
			continue
		}
		dir, err := r.resolveServicesDir(n.ID)
		if err != nil {
			return nil, err
		}
		found, err := services.ScanDir(dir)
		if err != nil {
			return nil, err
		}
		for _, s := range found {
			s.Node, s.Instance = n.ID, n.Instance
			out = append(out, s)
		}
	}
	// One name means one host port. Nodes are walked in id order, so which box
	// owns a name is the same answer here and in the serving process.
	return services.MarkConflicts(out), nil
}

// listServices prints one row per published service: what it is called, what
// kind it is, which box publishes it, the host address `dabs services serve`
// gives it, and whether its socket answers right now.
func (r Real) listServices() error {
	found, err := r.scanServices()
	if err != nil {
		return err
	}
	if len(found) == 0 {
		fmt.Fprintln(os.Stdout, tui.Muted("no box is publishing a service"))
		return nil
	}
	path, err := r.resolvePortsFile()
	if err != nil {
		return err
	}
	ports, err := services.LoadPorts(path)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(found))
	for _, s := range found {
		// A name another box claimed first is not reachable at any address, so it
		// gets none — two rows sharing one host port would be a lie about where
		// the bytes go.
		addr, state := tui.Muted("unassigned"), tui.Muted("down")
		switch {
		case s.Conflict:
			addr, state = tui.Muted("-"), tui.Warn("conflict")
		default:
			if port, ok := ports.Port(s.Name); ok {
				addr = fmt.Sprintf("127.0.0.1:%d", port)
			}
			if s.Up() {
				state = tui.Success("up")
			}
		}
		rows = append(rows, []string{tui.Accent(s.Name), s.Type, s.Node, s.Instance, addr, state})
	}
	fmt.Fprintln(os.Stdout, tui.Rows([]string{"NAME", "TYPE", "BOX", "INSTANCE", "HOST", "STATE"}, rows))
	fmt.Fprintln(os.Stdout, tui.Muted("serve them: dabs services serve"))
	return nil
}

// serveServices forwards every published service from its assigned loopback
// port and serves the index, until the terminal interrupts it.
func (r Real) serveServices() error {
	path, err := r.resolvePortsFile()
	if err != nil {
		return err
	}
	ports, err := services.LoadPorts(path)
	if err != nil {
		return err
	}
	srv := services.NewServer(r.scanServices, ports, os.Stdout)
	stop := make(chan struct{})
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigs
		close(stop)
	}()
	defer signal.Stop(sigs)
	return srv.Serve(stop)
}

// defaultKeepEvery is how often `dabs services keep` asks every box's door.
const defaultKeepEvery = 5 * time.Second

// keepServices runs Keep until the terminal interrupts it, every seconds
// apart (defaultKeepEvery when it is 0).
func (r Real) keepServices(every int) error {
	d := defaultKeepEvery
	if every > 0 {
		d = time.Duration(every) * time.Second
	}
	stop := make(chan struct{})
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigs
		close(stop)
	}()
	defer signal.Stop(sigs)
	r.Keep(stop, d, os.Stderr)
	return nil
}
