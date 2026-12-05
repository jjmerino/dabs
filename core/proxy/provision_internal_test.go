package proxy

// buildChain must hand the engine an ABSOLUTE module path: the engine imports
// from its own temp dir, so a relative path (as a project ./dabs.yaml selected by
// name yields) would fail the engine's import even though it passed the cwd-
// relative existence check. Regression for that mismatch.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jjmerino/dabs/core/recipe"
)

func TestBuildChainAbsolutizesRelativeModule(t *testing.T) {
	dir := t.TempDir()
	prev, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(prev)
	if err := os.WriteFile("hook.ts", []byte("export default () => ({})"), 0o644); err != nil {
		t.Fatal(err)
	}
	identity := func(s string) (string, error) { return s, nil }

	chain, err := buildChain("r", []recipe.ProxyHop{{Module: "hook.ts"}}, identity)
	if err != nil {
		t.Fatalf("buildChain: %v", err)
	}
	if len(chain) != 1 {
		t.Fatalf("chain len = %d, want 1", len(chain))
	}
	if !filepath.IsAbs(chain[0].Module) {
		t.Errorf("module path not absolutized: %q", chain[0].Module)
	}
	if _, err := os.Stat(chain[0].Module); err != nil {
		t.Errorf("absolutized module path does not resolve: %v", err)
	}
	if filepath.Base(chain[0].Module) != "hook.ts" {
		t.Errorf("module basename = %q, want hook.ts", filepath.Base(chain[0].Module))
	}
}

// CONTRACT: a mount source reaches the engine directories when it is the
// temp directory that holds them, a directory above it, or one inside an
// engine directory; a directory beside them in the temp directory, or
// elsewhere, does not.
func TestReachesEngineDirs(t *testing.T) {
	tmp := os.TempDir()
	for host, want := range map[string]bool{
		"/":                                     true,
		"/tmp":                                  true,
		tmp:                                     true,
		filepath.Dir(tmp):                       true,
		filepath.Join(tmp, "dabs-proxy-123"):    true,
		filepath.Join(tmp, "dabs-proxy-1", "m"): true,
		filepath.Join(tmp, "other"):             false,
		filepath.Join(tmp, "other", "dabs-proxy-1"): false,
		"/home/someone/project":                     false,
	} {
		if got := ReachesEngineDirs(host); got != want {
			t.Errorf("ReachesEngineDirs(%s) = %v, want %v", host, got, want)
		}
	}
}

// CONTRACT: a known engine directory outside the temp directory is reached by
// a mount that holds it or lies inside it, and not by one beside it.
func TestReachesNamedEngineDirs(t *testing.T) {
	eng := "/srv/other-tmp/dabs-proxy-9"
	for host, want := range map[string]bool{
		"/srv/other-tmp":           true,
		"/srv":                     true,
		eng:                        true,
		eng + "/ca":                true,
		"/srv/other-tmp/unrelated": false,
	} {
		if got := ReachesEngineDirs(host, eng); got != want {
			t.Errorf("ReachesEngineDirs(%s, %s) = %v, want %v", host, eng, got, want)
		}
	}
}
