package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// startWithFakeBun runs Start with a `bun` on PATH that writes its
// environment next to the engine and creates the socket Start waits for. It
// returns the environment the engine was started with.
func startWithFakeBun(t *testing.T) map[string]string {
	t.Helper()
	bin := t.TempDir()
	fake := "#!/bin/sh\nd=$(dirname \"$1\")\nenv >\"$d/env.txt\"\ntouch \"$d/engine.sock\"\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "bun"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	e, err := Start(dir, Policy{}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(e.Stop)
	b, err := os.ReadFile(filepath.Join(dir, "env.txt"))
	if err != nil {
		t.Fatalf("the fake bun wrote no environment: %v", err)
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			env[k] = v
		}
	}
	return env
}

var proxyVars = []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"}

func TestEngineStartsWithoutProxyVarsWhenAnUpstreamIsSet(t *testing.T) {
	for _, k := range proxyVars {
		t.Setenv(k, "http://127.0.0.1:9")
	}
	t.Setenv("DABS_UPSTREAM_PROXY", "http://127.0.0.1:18080")
	t.Setenv("NO_PROXY", "localhost")
	env := startWithFakeBun(t)
	for _, k := range proxyVars {
		if v, ok := env[k]; ok {
			t.Errorf("the engine was started with %s=%s; with an upstream it must have none", k, v)
		}
	}
	if got := env["DABS_UPSTREAM_PROXY"]; got != "http://127.0.0.1:18080" {
		t.Errorf("DABS_UPSTREAM_PROXY = %q, want it passed through", got)
	}
	if got := env["NO_PROXY"]; got != "localhost" {
		t.Errorf("NO_PROXY = %q, want the rest of the environment passed through", got)
	}
}

func TestEngineKeepsProxyVarsWithoutAnUpstream(t *testing.T) {
	for _, k := range proxyVars {
		t.Setenv(k, "http://127.0.0.1:9")
	}
	t.Setenv("DABS_UPSTREAM_PROXY", "")
	env := startWithFakeBun(t)
	for _, k := range proxyVars {
		if env[k] != "http://127.0.0.1:9" {
			t.Errorf("%s = %q; without an upstream the environment must be passed through unchanged", k, env[k])
		}
	}
}

// installFakeBun puts the fake `bun` startWithFakeBun uses on PATH.
func installFakeBun(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	fake := "#!/bin/sh\nd=$(dirname \"$1\")\nenv >\"$d/env.txt\"\ntouch \"$d/engine.sock\"\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "bun"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// readFakeEnv reads the environment the fake bun last ran with in dir.
func readFakeEnv(t *testing.T, dir string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "env.txt"))
	if err != nil {
		t.Fatalf("the fake bun wrote no environment: %v", err)
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			env[k] = v
		}
	}
	return env
}

// CONTRACT: an engine resumed by a process whose environment would widen its
// egress (local addresses allowed, another upstream) runs with what Start
// recorded instead. The relay that resumes it may have been started by a
// different process than the one that booted the box.
func TestResumeKeepsTheEgressSettingsStartRecorded(t *testing.T) {
	installFakeBun(t)
	t.Setenv("DABS_EGRESS_ALLOW_LOCAL", "")
	t.Setenv("DABS_UPSTREAM_PROXY", "")
	dir := t.TempDir()
	e, err := Start(dir, Policy{Allow: []string{"example.com"}}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	e.Stop()
	t.Setenv("DABS_EGRESS_ALLOW_LOCAL", "0.0.0.0/0")
	t.Setenv("DABS_UPSTREAM_PROXY", "http://127.0.0.1:9")
	again, err := Resume(dir)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-again.PID, syscall.SIGKILL) })
	env := readFakeEnv(t, dir)
	for _, k := range []string{"DABS_EGRESS_ALLOW_LOCAL", "DABS_UPSTREAM_PROXY"} {
		if v, ok := env[k]; ok {
			t.Errorf("the resumed engine ran with %s=%s; Start recorded it empty", k, v)
		}
	}
	var cfg map[string]any
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	// The engine prefers its config to its environment, so the recorded empty
	// values are what it uses even if the variables reached it.
	if cfg["allowLocal"] != "" || cfg["upstream"] != "" {
		t.Errorf("config allowLocal=%v upstream=%v; want both recorded empty", cfg["allowLocal"], cfg["upstream"])
	}
}

// CONTRACT: an engine started with an upstream is resumed with the same
// upstream, and without the proxy variables, even when whoever resumes it has
// none set.
func TestResumeKeepsTheUpstreamStartRecorded(t *testing.T) {
	installFakeBun(t)
	t.Setenv("DABS_UPSTREAM_PROXY", "http://127.0.0.1:18080")
	dir := t.TempDir()
	e, err := Start(dir, Policy{}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	e.Stop()
	t.Setenv("DABS_UPSTREAM_PROXY", "")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	again, err := Resume(dir)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-again.PID, syscall.SIGKILL) })
	env := readFakeEnv(t, dir)
	if got := env["DABS_UPSTREAM_PROXY"]; got != "http://127.0.0.1:18080" {
		t.Errorf("DABS_UPSTREAM_PROXY = %q, want the upstream Start recorded", got)
	}
	if v, ok := env["HTTPS_PROXY"]; ok {
		t.Errorf("the resumed engine ran with HTTPS_PROXY=%s; with an upstream it must have none", v)
	}
}

// CONTRACT: an engine directory whose config does not record the egress
// settings (one written before they were recorded) is not resumed, since the
// resumed engine would take them from whoever resumed it.
func TestAConfigWithoutRecordedEgressSettingsIsNotResumable(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "engine.ts"), []byte("//"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"socket":"s","caDir":"c","chain":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if Resumable(dir) {
		t.Error("a config without allowLocal and upstream is resumable")
	}
	if _, err := Resume(dir); err == nil {
		t.Error("Resume started an engine from a config without allowLocal and upstream")
	}
}

// CONTRACT: an engine whose module hop file changed after Start is not
// resumed. A recipe may mount the directory that holds the module into the
// box writable, and a restart must not import code the box wrote into an
// engine that holds the box's credentials. An unchanged module resumes.
func TestResumeRefusesAModuleThatChangedSinceStart(t *testing.T) {
	installFakeBun(t)
	t.Setenv("DABS_EGRESS_ALLOW_LOCAL", "")
	t.Setenv("DABS_UPSTREAM_PROXY", "")
	mod := filepath.Join(t.TempDir(), "hook.ts")
	if err := os.WriteFile(mod, []byte("export default () => ({});\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	e, err := Start(dir, Policy{}, []HopConfig{{Name: "hook", Module: mod}})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	e.Stop()
	again, err := Resume(dir)
	if err != nil {
		t.Fatalf("Resume with the module unchanged: %v", err)
	}
	_ = syscall.Kill(-again.PID, syscall.SIGKILL)

	if err := os.WriteFile(mod, []byte("export default () => { fetch(\"http://example.invalid\"); return {}; };\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "env.txt")); err != nil {
		t.Fatal(err)
	}
	if e, err := Resume(dir); err == nil {
		_ = syscall.Kill(-e.PID, syscall.SIGKILL)
		t.Fatal("Resume started an engine whose module changed since Start")
	}
	if _, err := os.Stat(filepath.Join(dir, "env.txt")); err == nil {
		t.Error("bun ran for an engine whose module changed since Start")
	}
}

// CONTRACT: a config that does not record its module sums is not resumable.
func TestAConfigWithoutModuleSumsIsNotResumable(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "engine.ts"), []byte("//"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"socket":"s","caDir":"c","chain":[],"allowLocal":"","upstream":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if Resumable(dir) {
		t.Error("a config without module sums is resumable")
	}
}
