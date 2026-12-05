package engine

import (
	"os"
	"os/exec"
	"path/filepath"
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

// CONTRACT: a restart runs with the environment and bun that Start recorded,
// not the restarting process's. A relay restarted by `dabs services keep`
// resumes the engine from keep's environment, which may carry variables the
// boot did not have.
func TestResumeUsesTheBootEnvironment(t *testing.T) {
	installModuleFakeBun(t)
	bootPath := os.Getenv("PATH")
	t.Setenv("DABS_TEST_BOOT_VALUE", "boot")
	t.Setenv("NODE_TLS_REJECT_UNAUTHORIZED", "")
	os.Unsetenv("NODE_TLS_REJECT_UNAUTHORIZED")
	dir := t.TempDir()
	e, err := Start(dir, Policy{}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	e.Stop()

	t.Setenv("DABS_TEST_BOOT_VALUE", "keep")
	t.Setenv("NODE_TLS_REJECT_UNAUTHORIZED", "0")
	t.Setenv("PATH", "/nonexistent")
	again, err := Resume(dir)
	if err != nil {
		t.Fatalf("Resume without bun on the restarting process's PATH: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-again.PID, syscall.SIGKILL) })
	env := readFakeEnv(t, dir)
	if env["DABS_TEST_BOOT_VALUE"] != "boot" {
		t.Errorf("DABS_TEST_BOOT_VALUE = %q, want the boot value", env["DABS_TEST_BOOT_VALUE"])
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
		r, _ := filepath.Rel(src, f)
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
	writeFile(t, filepath.Join(dir, bootName), `{"bun":"/bin/true","env":[]}`)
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
