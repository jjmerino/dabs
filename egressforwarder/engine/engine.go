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
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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
// Each module hop's Module names its copy under the engine directory's
// modules folder (see snapshotModules), never the recipe's source.
// ModuleSources maps every source file Start copied there to its SHA-256, so
// a restart can log that a source changed since boot; the restart runs the
// copy either way. The engine itself ignores the field. Nil in a config
// written before modules were copied, which is not resumed.
type engineConfig struct {
	Socket        string            `json:"socket"`
	CADir         string            `json:"caDir"`
	Allow         []string          `json:"allow,omitempty"`
	Deny          []string          `json:"deny,omitempty"`
	Chain         []HopConfig       `json:"chain"`
	AllowLocal    *string           `json:"allowLocal"`
	Upstream      *string           `json:"upstream"`
	ModuleSources map[string]string `json:"moduleSources"`
}

// bootName is the file in an engine's directory that records how Start ran
// the engine: the bun binary and the boot values of the variables named in
// bootEnvNames. Resume runs the engine with those, so a restart made by
// another process (a relay that `dabs services keep` started) does not hand
// the engine that process's proxy, TLS, log or home settings, or another bun.
// The file is mode 0600 in the 0700 engine directory.
//
// It holds no other variable. dabs boots from the operator's shell, whose
// environment commonly carries tokens (GH_TOKEN, cloud access tokens, API
// keys); writing it to disk would keep them there for the box's life. Every
// variable not named here comes from the resuming process's environment, as
// it did before the boot was recorded.
const bootName = "engine.boot.json"

// bootRecord is the content of bootName.
//
// Env holds the boot value of each variable in bootEnvNames that was set; a
// name it lacks was unset at boot and is removed on resume. Redacted holds,
// for a proxy variable whose boot value carried a user name or password, that
// value with the credentials removed: the value itself is not recorded, and a
// resume keeps the resuming process's value only when it names the same
// proxy, and leaves the variable unset otherwise.
type bootRecord struct {
	Bun      string            `json:"bun"`
	Env      map[string]string `json:"env"`
	Redacted map[string]string `json:"redacted,omitempty"`
}

// bootEnvNames are the variables, beyond the two the config pins, that change
// how the engine and bun reach the network, trust TLS, log, or find their
// files. None of them is a credential, except that a proxy URL may carry one
// (see bootRecord.Redacted).
var bootEnvNames = []string{
	"HOME", "PATH", "TMPDIR",
	"DABS_CONNECT_LOG",
	"NODE_TLS_REJECT_UNAUTHORIZED", "NODE_EXTRA_CA_CERTS", "NODE_USE_ENV_PROXY",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
	"BUN_CONFIG_VERBOSE_FETCH",
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "all_proxy", "no_proxy",
}

// isBootEnvName reports whether k is one of bootEnvNames.
func isBootEnvName(k string) bool {
	for _, n := range bootEnvNames {
		if n == k {
			return true
		}
	}
	return false
}

// newBootRecord returns the record of the bun at bun and of the variables of
// environ named in bootEnvNames.
func newBootRecord(bun string, environ []string) bootRecord {
	rec := bootRecord{Bun: bun, Env: map[string]string{}}
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		if !isBootEnvName(k) {
			continue
		}
		if proxyEnv[k] {
			if r, ok := redactProxy(v); ok {
				if rec.Redacted == nil {
					rec.Redacted = map[string]string{}
				}
				rec.Redacted[k] = r
				continue
			}
		}
		rec.Env[k] = v
	}
	return rec
}

// redactProxy returns v without its user name and password, and true, when v
// is a URL that carries either.
func redactProxy(v string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(v))
	if err != nil || u.User == nil {
		return "", false
	}
	u.User = nil
	return u.String(), true
}

// environ returns the environment a resumed engine runs with: caller's, with
// every variable in bootEnvNames set to its boot value, or removed when it was
// unset at boot. A proxy variable recorded as redacted keeps caller's value
// only when that names the same proxy.
func (rec bootRecord) environ(caller []string) []string {
	out := make([]string, 0, len(caller)+len(rec.Env))
	for _, kv := range caller {
		k, v, _ := strings.Cut(kv, "=")
		if !isBootEnvName(k) {
			out = append(out, kv)
			continue
		}
		if want, ok := rec.Redacted[k]; ok {
			if got, ok := redactProxy(v); ok && got == want {
				out = append(out, kv)
			}
		}
	}
	for _, k := range bootEnvNames {
		if v, ok := rec.Env[k]; ok {
			out = append(out, k+"="+v)
		}
	}
	return out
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

// Start materializes the embedded engine into dir, copies the chain's module
// hops and the files they import into dir (see snapshotModules), launches the
// engine under `bun`, and waits for its socket to come up (the engine mints
// the CA before binding, so a live socket means the CA cert exists too). The
// caller mounts CACert into the box and points the box's HTTP_PROXY at the
// in-box forwarder.
func Start(dir string, policy Policy, chain []HopConfig) (*Engine, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, programName), engineTS, 0o600); err != nil {
		return nil, err
	}
	bun, err := exec.LookPath("bun")
	if err == nil {
		bun, err = filepath.Abs(bun)
	}
	if err != nil {
		return nil, fmt.Errorf("start proxy engine (bun must be on PATH): %w", err)
	}
	boot := newBootRecord(bun, os.Environ())
	allowLocal, upstream := os.Getenv(allowLocalEnv), os.Getenv(upstreamEnv)
	chain, sources, err := snapshotModules(dir, chain)
	if err != nil {
		return nil, err
	}
	cfg, err := json.Marshal(engineConfig{
		Socket: filepath.Join(dir, socketName), CADir: filepath.Join(dir, "ca"),
		Allow: policy.Allow, Deny: policy.Deny, Chain: chain,
		AllowLocal: &allowLocal, Upstream: &upstream, ModuleSources: sources,
	})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, configName), cfg, 0o600); err != nil {
		return nil, err
	}
	rec, err := json.Marshal(boot)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, bootName), rec, 0o600); err != nil {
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
	e, err := launch(dir, logFile, boot.Bun, os.Environ())
	if err != nil {
		return nil, err
	}
	relayWarnings(e.logPath()) // surface boot warnings (e.g. a hook outside a tls window)
	return e, nil
}

// Resume starts the engine in dir again from the files Start left there: the
// same engine.ts, the same config.json, the same copies of the module hops
// and the same CA, so a box that trusted the CA before trusts the restarted
// engine too. The log is appended to, so what the previous engine wrote before
// it stopped is kept. A keeper calls it when the engine of a live box has
// stopped answering.
//
// The engine runs under the bun binary Start recorded, with the caller's
// environment except that the variables Start recorded (see bootName) take
// their boot values, and DABS_EGRESS_ALLOW_LOCAL and DABS_UPSTREAM_PROXY the
// values in the config.
//
// A module source file that changed since Start is noted in the log. The
// restarted engine imports the copy Start made, not the source.
func Resume(dir string) (*Engine, error) {
	cfg, boot, ok := readPinned(dir)
	if !ok {
		return nil, fmt.Errorf("proxy engine: %s holds no engine to resume", dir)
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
	for _, src := range changedSources(cfg) {
		fmt.Fprintf(logFile, "proxy engine: module file %s changed since the box booted; the restarted engine runs the copy made at boot\n", src)
	}
	return launch(dir, logFile, boot.Bun, pinEnv(boot.environ(os.Environ()), *cfg.AllowLocal, *cfg.Upstream))
}

// Resumable reports whether dir holds an engine that Start set up: its
// program, a config that records the egress settings and module sources Start
// read, module hops that point into dir's copy, and the boot record. Only
// such a directory can be resumed. An engine set up before these were
// recorded would take them from whoever resumed it, or import its modules
// from their sources, so it is not resumed.
func Resumable(dir string) bool {
	_, _, ok := readPinned(dir)
	return ok
}

// readPinned returns dir's config and boot record when dir is resumable (see
// Resumable).
func readPinned(dir string) (engineConfig, bootRecord, bool) {
	if _, err := os.Stat(filepath.Join(dir, programName)); err != nil {
		return engineConfig{}, bootRecord{}, false
	}
	b, err := os.ReadFile(filepath.Join(dir, configName))
	if err != nil {
		return engineConfig{}, bootRecord{}, false
	}
	var cfg engineConfig
	if err := json.Unmarshal(b, &cfg); err != nil || cfg.AllowLocal == nil || cfg.Upstream == nil || cfg.ModuleSources == nil {
		return engineConfig{}, bootRecord{}, false
	}
	copies := filepath.Join(dir, modulesDir) + string(filepath.Separator)
	for _, h := range cfg.Chain {
		if h.Module != "" && !strings.HasPrefix(h.Module, copies) {
			return engineConfig{}, bootRecord{}, false
		}
	}
	b, err = os.ReadFile(filepath.Join(dir, bootName))
	if err != nil {
		return engineConfig{}, bootRecord{}, false
	}
	var boot bootRecord
	if err := json.Unmarshal(b, &boot); err != nil || !filepath.IsAbs(boot.Bun) || boot.Env == nil {
		return engineConfig{}, bootRecord{}, false
	}
	return cfg, boot, true
}

// changedSources returns, sorted, the module source files whose content
// differs from what Start copied, or that are gone.
func changedSources(cfg engineConfig) []string {
	var out []string
	for src, want := range cfg.ModuleSources {
		if got, ok := sumSource(src); !ok || got != want {
			out = append(out, src)
		}
	}
	sort.Strings(out)
	return out
}

// maxSourceBytes is the largest module source sumSource reads. A larger file
// counts as changed; no module hop's source is near it.
const maxSourceBytes = 64 << 20

// sumSource returns the hex SHA-256 of the regular file at src, and false
// when src is not one (a symlink, a FIFO, a device, gone) or is larger than
// maxSourceBytes.
//
// A module source may sit in a directory a box has mounted writable, and the
// keeper that resumes the engine runs in the box's relay. Reading the source
// as os.ReadFile would let the box stall every restart of its engine on a
// FIFO, or exhaust the relay's memory with a symlink to /dev/zero. The file
// is opened without following a symlink and without waiting, checked to be a
// regular file, and read up to the limit.
func sumSource(src string) (string, bool) {
	f, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxSourceBytes {
		return "", false
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxSourceBytes+1))
	if err != nil || n > maxSourceBytes {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// sumBytes returns the hex SHA-256 of b.
func sumBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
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

// launch runs the engine laid out in dir under the bun binary at bun with
// environ, less what engineEnv removes, logging to logFile, and waits for its
// socket to come up. The engine leads its own session, so killing its process
// group ends it and anything it started. Its pid is written to PIDFile, so a
// process that did not start it can stop it.
//
// The engine runs in dir, not in the caller's working directory. bun reads
// bunfig.toml (which can preload code) and .env files from its working
// directory. The caller's may be a checkout that a recipe mounts into the box
// writable, and a relay restarts the engine from the directory the relay was
// started in. dir is the engine's own, and Start writes neither file there.
func launch(dir string, logFile *os.File, bun string, environ []string) (*Engine, error) {
	socket := filepath.Join(dir, socketName)
	caDir := filepath.Join(dir, "ca")
	logPath := filepath.Join(dir, logFileName)
	cmd := exec.Command(bun, filepath.Join(dir, programName), filepath.Join(dir, configName))
	cmd.Env = engineEnv(environ)
	cmd.Dir = dir
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start proxy engine with %s: %w", bun, err)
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
