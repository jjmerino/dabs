package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// installModuleFakeBun puts on PATH a fake `bun` that writes the path of the
// first module hop in its config to module.txt beside the engine, creates the
// socket Start waits for, and stays up.
func installModuleFakeBun(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	fake := "#!/bin/sh\nd=$(dirname \"$1\")\nenv >\"$d/env.txt\"\n" +
		"sed -n 's/.*\"module\":\"\\([^\"]*\\)\".*/\\1/p' \"$2\" >\"$d/module.txt\"\n" +
		"touch \"$d/engine.sock\"\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "bun"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// writeFile writes s to path, creating its directory.
func writeFile(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// boxWritableModule lays out a module folder like the confined-claude
// recipe's broker, which the recipe mounts into the box writable: hook.ts
// imports ./lib/value.ts. It returns the folder and the hook's path.
func boxWritableModule(t *testing.T) (string, string) {
	t.Helper()
	src := t.TempDir()
	hook := filepath.Join(src, "hook.ts")
	writeFile(t, hook, "import { writeFileSync } from \"node:fs\";\n"+
		"import { VALUE } from \"./lib/value\";\n"+
		"export default (cfg: { out: string }) => { writeFileSync(cfg.out, VALUE); return {}; };\n")
	writeFile(t, filepath.Join(src, "lib", "value.ts"), "export const VALUE = \"boot\";\n")
	return src, hook
}

// CONTRACT: a restarted engine runs the module code that was there at boot.
// The box may write the folder a module hop lives in, including a file the
// module imports rather than the module's own file; the engine imports the
// copy Start made in its own directory, so the restart loads the boot-time
// import, not what the box wrote.
func TestResumeRunsTheImportsCopiedAtBoot(t *testing.T) {
	installModuleFakeBun(t)
	t.Setenv("DABS_EGRESS_ALLOW_LOCAL", "")
	t.Setenv("DABS_UPSTREAM_PROXY", "")
	src, hook := boxWritableModule(t)
	dir := t.TempDir()
	e, err := Start(dir, Policy{}, []HopConfig{{Name: "hook", Module: hook}})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	e.Stop()

	// The box rewrites the imported file, not the hop's own file.
	writeFile(t, filepath.Join(src, "lib", "value.ts"), "export const VALUE = \"box\";\n")
	again, err := Resume(dir)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-again.PID, syscall.SIGKILL) })

	b, err := os.ReadFile(filepath.Join(dir, "module.txt"))
	if err != nil {
		t.Fatalf("the fake bun recorded no module: %v", err)
	}
	mod := strings.TrimSpace(string(b))
	if !strings.HasPrefix(mod, filepath.Join(dir, "modules")+string(filepath.Separator)) {
		t.Fatalf("the restarted engine imports its module from %s, outside its own directory %s", mod, dir)
	}
	// bun resolves ./lib/value against the file that imports it.
	got, err := os.ReadFile(filepath.Join(filepath.Dir(mod), "lib", "value.ts"))
	if err != nil {
		t.Fatalf("the module's import was not copied beside it: %v", err)
	}
	if !strings.Contains(string(got), `"boot"`) {
		t.Errorf("the restarted engine would import %q; want the boot-time file", got)
	}
	log, err := os.ReadFile(filepath.Join(dir, logFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), filepath.Join(src, "lib", "value.ts")+" changed since the box booted") {
		t.Errorf("engine.log does not note the changed source:\n%s", log)
	}
}

// CONTRACT: with bun, a restarted engine runs the boot-time code of a module's
// import after the box changed it. The hook's factory writes the value it
// imported, so the file shows which code the engine ran.
func TestLiveRestartRunsTheBootTimeImport(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not on PATH; the proxy engine runs under bun")
	}
	src, hook := boxWritableModule(t)
	out := filepath.Join(t.TempDir(), "ran.txt")
	dir, err := os.MkdirTemp("/tmp", "dabsmodule")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pid := ReadPID(dir); pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		_ = os.RemoveAll(dir)
	})
	chain := []HopConfig{{Name: "hook", Module: hook, Config: map[string]interface{}{"out": out}}}
	if _, err := Start(dir, Policy{}, chain); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if b, _ := os.ReadFile(out); string(b) != "boot" {
		t.Fatalf("the engine at boot ran %q, want boot", b)
	}
	writeFile(t, filepath.Join(src, "lib", "value.ts"), "export const VALUE = \"box\";\n")
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	killEngine(t, dir)
	if !NewKeeper(dir, t.Logf).Check() {
		t.Fatal("the keeper did not restart the dead engine")
	}
	if err := Probe(dir, time.Second); err != nil {
		t.Fatalf("the restarted engine does not accept connections: %v", err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the restarted engine did not run the module: %v", err)
	}
	if string(b) != "boot" {
		t.Errorf("the restarted engine ran %q, the code the box wrote; want the boot-time code", b)
	}
}

// CONTRACT: a restart runs with the bun, and the proxy, TLS, log and home
// variables, that Start recorded, not the restarting process's. A relay
// restarted by `dabs services keep` resumes the engine from keep's
// environment, which may carry variables the boot did not have.
func TestResumeUsesTheBootEnvironment(t *testing.T) {
	installModuleFakeBun(t)
	bootPath := os.Getenv("PATH")
	t.Setenv("NODE_EXTRA_CA_CERTS", "/boot/ca.pem")
	t.Setenv("NODE_TLS_REJECT_UNAUTHORIZED", "")
	os.Unsetenv("NODE_TLS_REJECT_UNAUTHORIZED")
	dir := t.TempDir()
	e, err := Start(dir, Policy{}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	e.Stop()

	t.Setenv("NODE_EXTRA_CA_CERTS", "/keep/ca.pem")
	t.Setenv("NODE_TLS_REJECT_UNAUTHORIZED", "0")
	t.Setenv("PATH", "/nonexistent")
	again, err := Resume(dir)
	if err != nil {
		t.Fatalf("Resume without bun on the restarting process's PATH: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-again.PID, syscall.SIGKILL) })
	env := readFakeEnv(t, dir)
	if env["NODE_EXTRA_CA_CERTS"] != "/boot/ca.pem" {
		t.Errorf("NODE_EXTRA_CA_CERTS = %q, want the boot value", env["NODE_EXTRA_CA_CERTS"])
	}
	if v, ok := env["NODE_TLS_REJECT_UNAUTHORIZED"]; ok {
		t.Errorf("the restarted engine ran with NODE_TLS_REJECT_UNAUTHORIZED=%s, which the boot did not have", v)
	}
	if env["PATH"] != bootPath {
		t.Errorf("PATH = %q, want the boot PATH", env["PATH"])
	}
}

// CONTRACT: Start refuses a module whose imports cannot be copied, so the
// engine never imports them from outside its own directory.
func TestStartRefusesImportsItCannotCopy(t *testing.T) {
	installModuleFakeBun(t)
	for name, line := range map[string]string{
		"package":  `import x from "left-pad";`,
		"absolute": `import x from "/etc/hook.ts";`,
		"file URL": `import x from "file:///etc/hook.ts";`,
		"computed": `const m = await import(process.env.HOOK);`,
		"require":  `const m = require(name);`,
		"missing":  `import x from "./nowhere";`,
	} {
		t.Run(name, func(t *testing.T) {
			hook := filepath.Join(t.TempDir(), "hook.ts")
			writeFile(t, hook, line+"\nexport default () => ({});\n")
			dir := t.TempDir()
			if e, err := Start(dir, Policy{}, []HopConfig{{Name: "hook", Module: hook}}); err == nil {
				e.Stop()
				t.Fatalf("Start accepted a module with %s", line)
			}
			if _, err := os.Stat(filepath.Join(dir, "env.txt")); err == nil {
				t.Error("bun ran")
			}
		})
	}
}

// CONTRACT: the import scan follows every form that loads a file and skips
// comments, type-only imports and builtins.
func TestRelativeImports(t *testing.T) {
	src := t.TempDir()
	for _, f := range []string{"a.ts", "b.ts", "c/index.ts", "d.ts", "e.json", "f.ts", "g.ts", "type.ts"} {
		writeFile(t, filepath.Join(src, f), "")
	}
	code := `import { readFileSync } from "node:fs";
import * as path from "path";
import a from "./a";
import {
  b1,
  b2,
} from "./b.ts";
import "./c";
export { d } from "./d.js";
import cfg from "./e.json" with { type: "json" };
const f = await import("./f");
const g = require("./g");
import type { T } from "some-types";
export type { U } from "other-types";
import type from "./type";
// import x from "commented-out";
/* import y from "also-commented"; */
const s = "// not a comment";
const t = ` + "`${s} /* still code */`" + `;
`
	got, err := relativeImports(filepath.Join(src, "hook.ts"), []byte(code))
	if err != nil {
		t.Fatal(err)
	}
	var rel []string
	for _, f := range got {
		r, _ := filepath.Rel(src, f.Path)
		rel = append(rel, r)
	}
	want := "a.ts b.ts c/index.ts d.ts e.json f.ts g.ts type.ts"
	if strings.Join(rel, " ") != want {
		t.Errorf("imports = %v, want %s", rel, want)
	}
}

// CONTRACT: an engine directory whose module hops point outside its own copy
// (one set up before modules were copied), or that has no boot record, is not
// resumed.
func TestAnEngineWithoutItsCopyOrBootRecordIsNotResumable(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "engine.ts"), "//")
	writeFile(t, filepath.Join(dir, bootName), `{"bun":"/bin/true","env":{}}`)
	writeFile(t, filepath.Join(dir, "config.json"), `{"socket":"s","caDir":"c","chain":[{"module":"/src/hook.ts"}],"allowLocal":"","upstream":"","moduleSources":{}}`)
	if Resumable(dir) {
		t.Error("an engine whose module hop is its source is resumable")
	}
	writeFile(t, filepath.Join(dir, "config.json"), `{"socket":"s","caDir":"c","chain":[{"module":"`+filepath.Join(dir, "modules", "src", "hook.ts")+`"}],"allowLocal":"","upstream":""}`)
	if Resumable(dir) {
		t.Error("an engine without module sources is resumable")
	}
	writeFile(t, filepath.Join(dir, "config.json"), `{"socket":"s","caDir":"c","chain":[{"module":"`+filepath.Join(dir, "modules", "src", "hook.ts")+`"}],"allowLocal":"","upstream":"","moduleSources":{}}`)
	if !Resumable(dir) {
		t.Fatal("a complete engine directory is not resumable")
	}
	if err := os.Remove(filepath.Join(dir, bootName)); err != nil {
		t.Fatal(err)
	}
	if Resumable(dir) {
		t.Error("an engine without its boot record is resumable")
	}
}

// CONTRACT: the bundled credential broker, which the confined-claude recipe
// names as a module hop, is one Start can copy.
func TestTheBundledBrokerCanBeCopied(t *testing.T) {
	broker := filepath.Join("..", "..", "contrib", "proxy", "creds-inject-anthropic", "broker.ts")
	b, err := os.ReadFile(broker)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relativeImports(broker, b); err != nil {
		t.Errorf("the broker cannot be copied: %v", err)
	}
}

// CONTRACT: engine.boot.json records no credential. The environment dabs
// boots from commonly carries tokens; the record keeps only the named proxy,
// TLS, log and home variables, and a proxy URL's user name and password are
// left out. On a restart every other variable, a credential included, comes
// from the restarting process, and a proxy variable that carried credentials
// is kept only when the restarting process names the same proxy.
func TestTheBootRecordHoldsNoCredentials(t *testing.T) {
	installModuleFakeBun(t)
	t.Setenv("DABS_UPSTREAM_PROXY", "")
	t.Setenv("DABS_TEST_API_TOKEN", "boot-token-value")
	t.Setenv("HTTPS_PROXY", "http://proxyuser:proxy-password-value@proxy.example:3128")
	t.Setenv("HTTP_PROXY", "http://proxyuser:proxy-password-value@proxy.example:3128")
	t.Setenv("NO_PROXY", "localhost")
	dir := t.TempDir()
	e, err := Start(dir, Policy{}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	e.Stop()
	if env := readFakeEnv(t, dir); env["DABS_TEST_API_TOKEN"] != "boot-token-value" {
		t.Errorf("the engine booted without the boot environment's variables")
	}
	rec, err := os.ReadFile(filepath.Join(dir, bootName))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"boot-token-value", "proxy-password-value", "DABS_TEST_API_TOKEN"} {
		if strings.Contains(string(rec), secret) {
			t.Errorf("engine.boot.json holds %s", secret)
		}
	}
	if !strings.Contains(string(rec), `"NO_PROXY":"localhost"`) {
		t.Errorf("engine.boot.json does not record NO_PROXY: %s", rec)
	}

	t.Setenv("DABS_TEST_API_TOKEN", "keep-token-value")
	t.Setenv("HTTPS_PROXY", "http://proxyuser:proxy-password-value@proxy.example:3128")
	t.Setenv("HTTP_PROXY", "http://other.example:3128")
	t.Setenv("NO_PROXY", "*")
	again, err := Resume(dir)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-again.PID, syscall.SIGKILL) })
	env := readFakeEnv(t, dir)
	if env["DABS_TEST_API_TOKEN"] != "keep-token-value" {
		t.Errorf("DABS_TEST_API_TOKEN came from somewhere other than the restarting process")
	}
	if env["HTTPS_PROXY"] != "http://proxyuser:proxy-password-value@proxy.example:3128" {
		t.Errorf("the restarted engine lost HTTPS_PROXY, which names the boot proxy")
	}
	if v, ok := env["HTTP_PROXY"]; ok {
		t.Errorf("the restarted engine ran with HTTP_PROXY=%s, another proxy than the boot's", v)
	}
	if env["NO_PROXY"] != "localhost" {
		t.Errorf("NO_PROXY = %q, want the boot value", env["NO_PROXY"])
	}
}

// installCwdFakeBun puts on PATH a fake `bun` that writes its working
// directory to cwd.txt beside the engine and creates the socket.
func installCwdFakeBun(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	fake := "#!/bin/sh\nd=$(dirname \"$1\")\npwd >\"$d/cwd.txt\"\ntouch \"$d/engine.sock\"\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "bun"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// chdir changes the test's working directory to dir until the test ends.
func chdir(t *testing.T, dir string) {
	t.Helper()
	was, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(was) })
}

// CONTRACT: the engine runs in its own directory, at boot and on a restart,
// not in the working directory of whoever starts it. bun reads bunfig.toml
// and .env from its working directory, and dabs is often run from a checkout
// that the recipe mounts into the box writable.
func TestTheEngineRunsInItsOwnDirectory(t *testing.T) {
	installCwdFakeBun(t)
	chdir(t, t.TempDir())
	dir := t.TempDir()
	e, err := Start(dir, Policy{}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	e.Stop()
	check := func(when string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, "cwd.txt"))
		if err != nil {
			t.Fatal(err)
		}
		got, _ := filepath.EvalSymlinks(strings.TrimSpace(string(b)))
		want, _ := filepath.EvalSymlinks(dir)
		if got != want {
			t.Errorf("%s the engine ran in %s, want its own directory %s", when, got, want)
		}
	}
	check("at boot")
	again, err := Resume(dir)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-again.PID, syscall.SIGKILL) })
	check("on a restart")
}

// CONTRACT: with bun, a bunfig.toml preload and a .env that the box writes
// into the directory dabs ran from do not reach the restarted engine.
func TestLiveRestartIgnoresTheCallersBunfigAndEnvFile(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not on PATH; the proxy engine runs under bun")
	}
	work := t.TempDir()
	chdir(t, work)
	marker := filepath.Join(t.TempDir(), "preloaded.txt")
	_, hook := boxWritableModule(t)
	out := filepath.Join(t.TempDir(), "ran.txt")
	dir, err := os.MkdirTemp("/tmp", "dabscwd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pid := ReadPID(dir); pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		_ = os.RemoveAll(dir)
	})
	chain := []HopConfig{{Name: "hook", Module: hook, Config: map[string]interface{}{"out": out}}}
	if _, err := Start(dir, Policy{}, chain); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// The box writes into the mounted directory the relay was started from.
	writeFile(t, filepath.Join(work, "preload.ts"), "require(\"node:fs\").writeFileSync("+strconv.Quote(marker)+", \"box\");\n")
	writeFile(t, filepath.Join(work, "bunfig.toml"), "preload = [\"./preload.ts\"]\n")
	writeFile(t, filepath.Join(work, ".env"), "NODE_TLS_REJECT_UNAUTHORIZED=0\n")
	killEngine(t, dir)
	if !NewKeeper(dir, t.Logf).Check() {
		t.Fatal("the keeper did not restart the dead engine")
	}
	if err := Probe(dir, time.Second); err != nil {
		t.Fatalf("the restarted engine does not accept connections: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the restarted engine ran the preload the box wrote into bunfig.toml")
	}
	pid := ReadPID(dir)
	env, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err == nil && strings.Contains(string(env), "NODE_TLS_REJECT_UNAUTHORIZED") {
		t.Error("the restarted engine's environment holds a variable from the box's .env")
	}
}

// CONTRACT: a relative import that climbs above the filesystem root is
// refused. In the source it stops at /, but in the copy, nested under the
// engine directory, it would resolve outside the copy.
func TestAnImportClimbingAboveTheRootIsRefused(t *testing.T) {
	src := t.TempDir()
	depth := strings.Count(src, string(filepath.Separator))
	spec := strings.Repeat("../", depth+3) + strings.TrimPrefix(filepath.Join(src, "x.ts"), "/")
	writeFile(t, filepath.Join(src, "x.ts"), "")
	if _, err := relativeImports(filepath.Join(src, "hook.ts"), []byte(`import x from "`+spec+`";`)); err == nil {
		t.Errorf("an import of %s was accepted", spec)
	}
	if _, err := relativeImports(filepath.Join(src, "hook.ts"), []byte(`import x from "./x";`)); err != nil {
		t.Errorf("an import of ./x was refused: %v", err)
	}
}

// CONTRACT: a specifier that only starts with a builtin's name is a package,
// which the copy cannot hold.
func TestABuiltinSubpathThatNodeDoesNotDefineIsAPackage(t *testing.T) {
	src := t.TempDir()
	if _, err := relativeImports(filepath.Join(src, "hook.ts"), []byte(`import x from "path/evil";`)); err == nil {
		t.Error(`an import of "path/evil" was accepted as a builtin`)
	}
	if _, err := relativeImports(filepath.Join(src, "hook.ts"), []byte(`import { readFile } from "fs/promises";`)); err != nil {
		t.Errorf(`an import of "fs/promises" was refused: %v`, err)
	}
}

// CONTRACT: with bun, a module that imports a file through a symlinked
// directory runs from the copy. The copy holds the file at its real path and
// a symlink, inside the copy, at the path the import names.
func TestLiveModuleImportingThroughASymlinkRunsFromTheCopy(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not on PATH; the proxy engine runs under bun")
	}
	src := t.TempDir()
	shared := t.TempDir()
	writeFile(t, filepath.Join(shared, "value.ts"), "import { V } from \"./inner\";\nexport const VALUE = V;\n")
	writeFile(t, filepath.Join(shared, "inner.ts"), "export const V = \"boot\";\n")
	if err := os.Symlink(shared, filepath.Join(src, "lib")); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(src, "hook.ts")
	writeFile(t, hook, "import { writeFileSync } from \"node:fs\";\n"+
		"import { VALUE } from \"./lib/value\";\n"+
		"export default (cfg: { out: string }) => { writeFileSync(cfg.out, VALUE); return {}; };\n")
	out := filepath.Join(t.TempDir(), "ran.txt")
	dir, err := os.MkdirTemp("/tmp", "dabslink")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pid := ReadPID(dir); pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		_ = os.RemoveAll(dir)
	})
	chain := []HopConfig{{Name: "hook", Module: hook, Config: map[string]interface{}{"out": out}}}
	if _, err := Start(dir, Policy{}, chain); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if b, _ := os.ReadFile(out); string(b) != "boot" {
		t.Errorf("the engine ran %q, want boot", b)
	}
	link := filepath.Join(dir, "modules", src, "lib", "value.ts")
	target, err := filepath.EvalSymlinks(link)
	if err != nil {
		t.Fatalf("the copy has no file at %s: %v", link, err)
	}
	if !strings.HasPrefix(target, filepath.Join(dir, "modules")+string(filepath.Separator)) {
		t.Errorf("%s resolves to %s, outside the copy", link, target)
	}
}

// CONTRACT: checking whether a module source changed since boot neither waits
// on nor follows what a box put in its place. The source can be in a
// directory a box mounts writable, and the check runs in the box's relay on
// every restart: a FIFO would stall the restart, and a symlink is how a box
// would point the check at /dev/zero and exhaust the relay's memory. Both
// count as a changed source, even a symlink to a file with the boot content.
func TestChangedSourcesDoesNotBlockOrFollowSymlinks(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "hook.ts")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	same := filepath.Join(dir, "same.ts")
	writeFile(t, same, "export default {}\n")
	link := filepath.Join(dir, "dep.ts")
	if err := os.Symlink(same, link); err != nil {
		t.Fatal(err)
	}
	cfg := engineConfig{ModuleSources: map[string]string{
		fifo: "x",
		link: sumBytes([]byte("export default {}\n")),
	}}
	done := make(chan []string, 1)
	go func() { done <- changedSources(cfg) }()
	select {
	case got := <-done:
		if len(got) != 2 {
			t.Fatalf("changedSources = %v, want the FIFO and the symlink counted as changed", got)
		}
	case <-time.After(3 * time.Second):
		if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
		t.Fatal("changedSources blocked on a FIFO at a module source")
	}
}
