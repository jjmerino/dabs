// Package engine is the host-side launcher for the dabs proxy engine — the Bun
// program (engine.ts, embedded) that runs a recipe's ordered `proxies:` chain.
// When a box requests proxy egress, dabs Start()s an engine bound to a unix
// socket, mints a CA the box will trust, and hands the driver that socket; the
// in-box forwarder bridges the box's HTTP_PROXY to it. Go owns the lifecycle
// and the config; all interception logic lives in engine.ts and the hook
// modules it loads.
package engine

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed engine.ts
var engineTS []byte

// The files Start lays out in an engine's directory. Resume starts the engine
// again from the same files.
const (
	programName = "engine.ts"
	configName  = "config.json"
	socketName  = "engine.sock"
	logFileName = "engine.log"
	// PIDFile holds the pid of the engine running from the directory. It is
	// rewritten on every restart, so whoever reaps the box stops the engine
	// that runs now, not only the one that was started first.
	PIDFile = "engine.pid"
)

// HopConfig is one resolved chain entry handed to the engine: a built-in
// directive (tls/egress) or a custom executor with an absolute module path.
type HopConfig struct {
	Name     string                 `json:"name,omitempty"`     // a module hop's label
	TLS      string                 `json:"tls,omitempty"`      // "terminate" | "originate" for a tls hop
	Domains  []string               `json:"domains,omitempty"`  // on terminate: only these hosts are decrypted
	FailOpen bool                   `json:"failOpen,omitempty"` // on terminate: tunnel a host we cannot intercept, don't refuse
	Module   string                 `json:"module,omitempty"`   // a module hop's path
	Config   map[string]interface{} `json:"config,omitempty"`
}

// Policy is the engine-enforced CONNECT gate: domain patterns checked on the
// plaintext host before any tunnel, for every protocol. Allow default-denies
// the rest; Deny default-allows it; both empty means every host is allowed.
// The recipe validator guarantees they are mutually exclusive.
type Policy struct {
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

// engineConfig is the JSON the engine reads on boot.
//
// AllowLocal and Upstream are what DABS_EGRESS_ALLOW_LOCAL and
// DABS_UPSTREAM_PROXY held when Start ran. The engine reads each from its
// config before its environment, so writing them here, empty included, fixes
// them for the box's life: an engine resumed later by a process with another
// environment reaches the same addresses by the same route. They are pointers
// so that a config written before they were recorded reads them as nil.
//
// Modules maps each module hop's path to the SHA-256 of the file Start saw.
// The engine imports a module from its host path, which a recipe may also
// mount into the box writable (the bundled confined-claude recipe mounts the
// checkout that holds its broker module). Resume refuses to start an engine
// whose module file no longer matches, so code a box wrote into the module is
// not imported into the engine, beside the credentials, when the engine
// restarts. The engine itself ignores the field. Nil in a config written
// before it was recorded.
type engineConfig struct {
	Socket     string            `json:"socket"`
	CADir      string            `json:"caDir"`
	Allow      []string          `json:"allow,omitempty"`
	Deny       []string          `json:"deny,omitempty"`
	Chain      []HopConfig       `json:"chain"`
	AllowLocal *string           `json:"allowLocal"`
	Upstream   *string           `json:"upstream"`
	Modules    map[string]string `json:"modules"`
}

// The environment variables the engine's egress depends on beyond its config
// (see engineConfig).
const (
	allowLocalEnv = "DABS_EGRESS_ALLOW_LOCAL"
	upstreamEnv   = "DABS_UPSTREAM_PROXY"
)

// Engine is a running proxy engine: its box-facing socket, the CA cert the box
// must trust, the working dir (temp files to reap), the process group id, and a
// stop to end it. PID/Dir are recorded on the box node so a later `dabs rm`
// process — which does not hold this object — can reap the engine too.
type Engine struct {
	Socket   string
	CACert   string // caDir/ca.crt (reference)
	CAPubDir string // caDir/pub — a dir holding ONLY ca.crt, safe to mount into the box
	Dir      string
	PID      int
	cmd      *exec.Cmd
}

// Start materializes the embedded engine into dir, launches it under `bun`, and
// waits for its socket to come up (the engine mints the CA before binding, so a
// live socket means the CA cert exists too). The caller mounts CACert into the
// box and points the box's HTTP_PROXY at the in-box forwarder.
func Start(dir string, policy Policy, chain []HopConfig) (*Engine, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, programName), engineTS, 0o600); err != nil {
		return nil, err
	}
	allowLocal, upstream := os.Getenv(allowLocalEnv), os.Getenv(upstreamEnv)
	sums, err := moduleSums(chain)
	if err != nil {
		return nil, err
	}
	cfg, err := json.Marshal(engineConfig{
		Socket: filepath.Join(dir, socketName), CADir: filepath.Join(dir, "ca"),
		Allow: policy.Allow, Deny: policy.Deny, Chain: chain,
		AllowLocal: &allowLocal, Upstream: &upstream, Modules: sums,
	})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, configName), cfg, 0o600); err != nil {
		return nil, err
	}

	// The engine is a daemon: it outlives this call and runs for the box's life.
	// Its stdio must NOT inherit dabs's — a detached child holding dabs's stderr
	// keeps that pipe open, hanging any caller that reads dabs's output. Log to a
	// file (a debugging trail) and start a new session so it fully detaches.
	logFile, err := os.Create(filepath.Join(dir, logFileName))
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	e, err := launch(dir, logFile, os.Environ())
	if err != nil {
		return nil, err
	}
	relayWarnings(e.logPath()) // surface boot warnings (e.g. a hook outside a tls window)
	return e, nil
}

// Resume starts the engine in dir again from the files Start left there: the
// same engine.ts, the same config.json and the same CA, so a box that trusted
// the CA before trusts the restarted engine too. The log is appended to, so
// what the previous engine wrote before it stopped is kept. A keeper calls it
// when the engine of a live box has stopped answering.
//
// The environment is the caller's with DABS_EGRESS_ALLOW_LOCAL and
// DABS_UPSTREAM_PROXY set to what Start recorded in the config, so the
// environment of whoever resumes the engine cannot give it local addresses or
// another route, and the proxy variables Start's run removed are removed again.
//
// An engine whose module hop files differ from what Start recorded is not
// started: the box stays without egress rather than run module code written
// after it booted, possibly from inside the box.
func Resume(dir string) (*Engine, error) {
	cfg, ok := readPinned(dir)
	if !ok {
		return nil, fmt.Errorf("proxy engine: %s holds no engine to resume", dir)
	}
	if err := checkModules(cfg); err != nil {
		return nil, err
	}
	// The socket file of an engine that died stays behind. Removing it first
	// makes the wait in launch see the new engine's socket, not the old file.
	if err := os.Remove(filepath.Join(dir, socketName)); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	logFile, err := os.OpenFile(filepath.Join(dir, logFileName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	return launch(dir, logFile, pinEnv(os.Environ(), *cfg.AllowLocal, *cfg.Upstream))
}

// Resumable reports whether dir holds an engine that Start set up: its
// program, and a config that records the egress settings Start read from its
// environment. Only such a directory can be resumed. An engine whose config
// predates that record would take them from whoever resumed it, so it is not
// resumed.
func Resumable(dir string) bool {
	_, ok := readPinned(dir)
	return ok
}

// readPinned returns dir's config when dir holds the engine program and a
// config with AllowLocal and Upstream recorded.
func readPinned(dir string) (engineConfig, bool) {
	if _, err := os.Stat(filepath.Join(dir, programName)); err != nil {
		return engineConfig{}, false
	}
	b, err := os.ReadFile(filepath.Join(dir, configName))
	if err != nil {
		return engineConfig{}, false
	}
	var cfg engineConfig
	if err := json.Unmarshal(b, &cfg); err != nil || cfg.AllowLocal == nil || cfg.Upstream == nil || cfg.Modules == nil {
		return engineConfig{}, false
	}
	return cfg, true
}

// moduleSums returns the SHA-256 of each module hop's file in chain, by path.
// The map is never nil, so a chain with no module hops still records that.
func moduleSums(chain []HopConfig) (map[string]string, error) {
	sums := map[string]string{}
	for _, h := range chain {
		if h.Module == "" {
			continue
		}
		sum, err := fileSum(h.Module)
		if err != nil {
			return nil, fmt.Errorf("proxy engine: module %s: %w", h.Module, err)
		}
		sums[h.Module] = sum
	}
	return sums, nil
}

// checkModules returns an error when a module hop's file is gone or differs
// from the sum Start recorded for it. It checks the module file each hop
// names, not the files that module imports in turn.
func checkModules(cfg engineConfig) error {
	for _, h := range cfg.Chain {
		if h.Module == "" {
			continue
		}
		want, ok := cfg.Modules[h.Module]
		if !ok {
			return fmt.Errorf("proxy engine: module %s was not recorded at boot, so the engine is not restarted", h.Module)
		}
		got, err := fileSum(h.Module)
		if err != nil {
			return fmt.Errorf("proxy engine: module %s: %w", h.Module, err)
		}
		if got != want {
			return fmt.Errorf("proxy engine: module %s changed since the box booted, so the engine is not restarted", h.Module)
		}
	}
	return nil
}

// fileSum returns the hex SHA-256 of the file at path.
func fileSum(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// pinEnv returns environ with DABS_EGRESS_ALLOW_LOCAL and DABS_UPSTREAM_PROXY
// set to the recorded values; an empty value leaves the variable out.
func pinEnv(environ []string, allowLocal, upstream string) []string {
	out := make([]string, 0, len(environ)+2)
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if k != allowLocalEnv && k != upstreamEnv {
			out = append(out, kv)
		}
	}
	if allowLocal != "" {
		out = append(out, allowLocalEnv+"="+allowLocal)
	}
	if upstream != "" {
		out = append(out, upstreamEnv+"="+upstream)
	}
	return out
}

// launch runs the engine laid out in dir under bun with environ, less what
// engineEnv removes, logging to logFile, and waits for its socket to come up. The engine leads its own session, so
// killing its process group ends it and anything it started. Its pid is
// written to PIDFile, so a process that did not start it can stop it.
func launch(dir string, logFile *os.File, environ []string) (*Engine, error) {
	socket := filepath.Join(dir, socketName)
	caDir := filepath.Join(dir, "ca")
	logPath := filepath.Join(dir, logFileName)
	cmd := exec.Command("bun", filepath.Join(dir, programName), filepath.Join(dir, configName))
	cmd.Env = engineEnv(environ)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start proxy engine (bun must be on PATH): %w", err)
	}
	pid := cmd.Process.Pid
	// Collect the engine's exit status when it ends, so a dead engine does not
	// stay behind as a zombie while this process lives. Whether the engine is
	// up is judged by its socket, not by this result.
	go func() { _ = cmd.Wait() }()
	if err := os.WriteFile(filepath.Join(dir, PIDFile), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		return nil, fmt.Errorf("proxy engine: record pid: %w", err)
	}
	for i := 0; i < 200; i++ { // up to ~10s for the socket to appear
		if _, e := os.Stat(socket); e == nil {
			return &Engine{Socket: socket, CACert: filepath.Join(caDir, "ca.crt"), CAPubDir: filepath.Join(caDir, "pub"), Dir: dir, PID: pid, cmd: cmd}, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	// The engine died before binding — its log holds the real reason (a module
	// that would not import, a bad chain). Surface it instead of a bare timeout.
	return nil, fmt.Errorf("proxy engine did not start: %s", engineLogTail(logPath))
}

// ReadPID returns the pid recorded in dir's PIDFile, or 0 when there is none.
func ReadPID(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, PIDFile))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// proxyEnv is what engineEnv removes when DABS_UPSTREAM_PROXY is set.
var proxyEnv = map[string]bool{
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true,
	"http_proxy": true, "https_proxy": true, "all_proxy": true,
}

// engineEnv is the environment the engine runs with: the caller's, minus
// HTTP_PROXY, HTTPS_PROXY, ALL_PROXY and their lowercase forms when
// DABS_UPSTREAM_PROXY is set. The engine then reaches every destination
// through that upstream and nothing else. bun reads the proxy variables once
// at start for fetch and node:http, so removing them inside the engine
// (engine.ts does that too) would come too late; they have to be gone
// before bun starts. Without DABS_UPSTREAM_PROXY the environment is passed
// through unchanged.
func engineEnv(environ []string) []string {
	upstream := false
	for _, kv := range environ {
		if v, ok := strings.CutPrefix(kv, "DABS_UPSTREAM_PROXY="); ok && strings.TrimSpace(v) != "" {
			upstream = true
		}
	}
	if !upstream {
		return environ
	}
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if !proxyEnv[k] {
			out = append(out, kv)
		}
	}
	return out
}

// engineLogTail returns the last few non-empty lines of the engine log, for an
// error message — the engine's own diagnostic beats a socket-timeout.
func engineLogTail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "(no engine log)"
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > 6 {
		lines = lines[len(lines)-6:]
	}
	return strings.Join(lines, "\n")
}

// relayWarnings prints any `warning:` lines the engine logged at boot to dabs's
// stderr, so a helpful diagnostic (a hook outside a tls window) is visible where
// the user looks, not buried in the engine log.
func relayWarnings(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "warning:") {
			fmt.Fprintf(os.Stderr, "proxy %s\n", strings.TrimSpace(line))
		}
	}
}

// Stop ends the engine process.
func (e *Engine) Stop() {
	if e != nil && e.cmd != nil && e.cmd.Process != nil {
		_ = e.cmd.Process.Kill()
	}
}

// logPath returns the engine's log file.
func (e *Engine) logPath() string { return filepath.Join(e.Dir, logFileName) }
