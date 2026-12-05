package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// modulesDir is the directory, inside the engine's own directory, that holds
// the copy of every module hop and the files it imports. The engine imports
// module hops only from here, on its first start and on every restart.
//
// A recipe may name a module that lives in a directory it also mounts into
// the box writable (the bundled confined-claude recipe mounts the checkout
// that holds its credential broker). The engine's directory is mounted into no
// box (only its ca/pub subdirectory is, read-only), so code a box writes into
// a module's source after boot does not reach the engine that holds the
// credentials. A changed source takes effect at the next boot, which reads it
// as boots always have.
const modulesDir = "modules"

// snapshotModules copies each module hop's file, with every file it imports
// by a relative path (followed transitively), into dir/modules, and returns
// chain with each module hop's Module set to its copy, together with the
// SHA-256 of every source file it copied, by source path.
//
// A copied file keeps its source's absolute path under dir/modules, so the
// relative imports between copies resolve to copies. An import that the copy
// cannot honour is refused at boot instead of being left to resolve outside
// the copy: a package (resolved from node_modules beside the source), an
// absolute path or file: URL, and an import whose path is computed at run
// time. node: and bun: builtins, and Node's builtin names, are allowed.
func snapshotModules(dir string, chain []HopConfig) ([]HopConfig, map[string]string, error) {
	out := make([]HopConfig, len(chain))
	copy(out, chain)
	sums := map[string]string{}
	root := filepath.Join(dir, modulesDir)
	wrote := false
	for i, h := range chain {
		if h.Module == "" {
			continue
		}
		if !wrote {
			if err := guardModulesDir(root); err != nil {
				return nil, nil, err
			}
			wrote = true
		}
		entry, err := filepath.EvalSymlinks(h.Module)
		if err != nil {
			return nil, nil, fmt.Errorf("proxy engine: module %s: %w", h.Module, err)
		}
		entry, err = filepath.Abs(entry)
		if err != nil {
			return nil, nil, fmt.Errorf("proxy engine: module %s: %w", h.Module, err)
		}
		queue := []string{entry}
		for len(queue) > 0 {
			src := queue[0]
			queue = queue[1:]
			if _, done := sums[src]; done {
				continue
			}
			b, err := os.ReadFile(src)
			if err != nil {
				return nil, nil, fmt.Errorf("proxy engine: module %s: %w", h.Module, err)
			}
			sums[src] = sumBytes(b)
			dst := filepath.Join(root, src)
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return nil, nil, err
			}
			if err := os.WriteFile(dst, b, 0o600); err != nil {
				return nil, nil, err
			}
			deps, err := relativeImports(src, b)
			if err != nil {
				return nil, nil, fmt.Errorf("proxy engine: module %s: %w", h.Module, err)
			}
			for _, d := range deps {
				if err := linkCopy(root, d); err != nil {
					return nil, nil, err
				}
				queue = append(queue, d.Real)
			}
		}
		out[i].Module = filepath.Join(root, entry)
	}
	return out, sums, nil
}

// guardModulesDir creates dir/modules with an empty package.json and
// tsconfig.json at its top. bun looks for the nearest of each above an
// imported file; without these it would search the engine directory's
// parents (a shared temp directory) for files another user could plant.
func guardModulesDir(root string) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	for _, name := range []string{"package.json", "tsconfig.json"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("{}\n"), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// The import forms relativeImports reads, applied to source with its comments
// removed. Each captures the specifier as its last group.
var (
	importFrom   = regexp.MustCompile(`\b(import|export)(\s+type)?\b([^;'"` + "`" + `]*?)\bfrom\s*["']([^"'\n]+)["']`)
	importBare   = regexp.MustCompile(`\bimport\s*["']([^"'\n]+)["']`)
	importCall   = regexp.MustCompile(`\b(?:import|require)\s*\(\s*["']([^"'\n]+)["']\s*[,)]`)
	importOpaque = regexp.MustCompile(`\b(?:import|require)\s*\(\s*[^"'\s)]`)
)

// importedFile is a file a module imports by a relative path. Real is the
// file's path with every symlink resolved, which is where its copy is
// written; Path is the path the import names, which differs from Real when a
// symlink lies on the way.
type importedFile struct {
	Real string
	Path string
}

// linkCopy makes the copy of f reachable in root at f.Path as well as at
// f.Real, where snapshotModules writes it. The source reached the file
// through a symlink, so the importing copy names it by f.Path; a symlink at
// root+f.Path to root+f.Real stands in for it. bun resolves the symlink, so
// the file's own relative imports resolve beside root+f.Real, as they did
// beside f.Real in the source. Both ends are inside root.
func linkCopy(root string, f importedFile) error {
	if f.Path == f.Real {
		return nil
	}
	at := filepath.Join(root, f.Path)
	if _, err := os.Lstat(at); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(at), 0o700); err != nil {
		return err
	}
	return os.Symlink(filepath.Join(root, f.Real), at)
}

// climbsAboveRoot reports whether the relative specifier s, read from a file
// in dir, climbs with `..` above the filesystem root. In the source such an
// import stops at /, but in the copy, nested under the engine directory, the
// same `..` would climb out of the copy into the directories above it.
func climbsAboveRoot(dir, s string) bool {
	const anchor = "/copy-root"
	return !strings.HasPrefix(filepath.Join(anchor, dir, s)+"/", anchor+"/")
}

// relativeImports returns the files that the module at path, with source b,
// imports by a relative path, resolved as bun resolves them. It returns an
// error for an import the copy cannot honour (see snapshotModules), for a
// relative import that climbs above the filesystem root, and for a relative
// import that names no file.
func relativeImports(path string, b []byte) ([]importedFile, error) {
	code := stripComments(string(b))
	var specs []string
	for _, m := range importFrom.FindAllStringSubmatch(code, -1) {
		// import type / export type is erased and never loaded, unless
		// "type" is the binding itself (import type from "./x").
		if m[2] != "" && strings.TrimSpace(m[3]) != "" {
			continue
		}
		specs = append(specs, m[4])
	}
	for _, m := range importBare.FindAllStringSubmatch(code, -1) {
		specs = append(specs, m[1])
	}
	for _, m := range importCall.FindAllStringSubmatch(code, -1) {
		specs = append(specs, m[1])
	}
	if m := importOpaque.FindString(code); m != "" {
		return nil, fmt.Errorf("%s imports a path computed at run time (%q); the engine copies a module's imports at boot and cannot copy that one", path, strings.TrimSpace(m))
	}
	var files []importedFile
	seen := map[string]bool{}
	for _, s := range specs {
		if seen[s] {
			continue
		}
		seen[s] = true
		switch {
		case isBuiltin(s):
			continue
		case strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || s == "." || s == "..":
			if climbsAboveRoot(filepath.Dir(path), s) {
				return nil, fmt.Errorf("%s imports %q, which climbs above the filesystem root; the copy of it would resolve outside the engine's copy", path, s)
			}
			f, err := resolveFile(filepath.Join(filepath.Dir(path), s))
			if err != nil {
				return nil, fmt.Errorf("%s imports %q: %w", path, s, err)
			}
			files = append(files, f)
		case strings.HasPrefix(s, "/") || strings.HasPrefix(s, "file:"):
			return nil, fmt.Errorf("%s imports %q by an absolute path; the engine copies a module's imports at boot, so import it by a relative path", path, s)
		default:
			return nil, fmt.Errorf("%s imports the package %q; the engine copies a module's own files at boot and cannot copy packages, so vendor it beside the module and import it by a relative path", path, s)
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// resolveFile finds the file bun loads for the path p of a relative import:
// p itself, p with a script extension, a .ts file for a .js name, or an index
// file in the directory p. It returns that file's path and its real path.
func resolveFile(p string) (importedFile, error) {
	exts := []string{".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs", ".json"}
	cands := []string{p}
	for _, e := range exts {
		cands = append(cands, p+e)
	}
	for js, ts := range map[string]string{".js": ".ts", ".jsx": ".tsx", ".mjs": ".mts", ".cjs": ".cts"} {
		if base, ok := strings.CutSuffix(p, js); ok {
			cands = append(cands, base+ts)
		}
	}
	for _, e := range exts {
		cands = append(cands, filepath.Join(p, "index"+e))
	}
	for _, c := range cands {
		if st, err := os.Stat(c); err == nil && st.Mode().IsRegular() {
			at, err := filepath.Abs(c)
			if err != nil {
				return importedFile{}, err
			}
			real, err := filepath.EvalSymlinks(at)
			if err != nil {
				return importedFile{}, err
			}
			real, err = filepath.Abs(real)
			if err != nil {
				return importedFile{}, err
			}
			return importedFile{Real: real, Path: at}, nil
		}
	}
	return importedFile{}, fmt.Errorf("no file at %s", p)
}

// nodeBuiltins are the module names Node and bun load without node_modules.
var nodeBuiltins = map[string]bool{
	"assert": true, "async_hooks": true, "buffer": true, "child_process": true, "cluster": true,
	"console": true, "constants": true, "crypto": true, "dgram": true, "diagnostics_channel": true,
	"dns": true, "domain": true, "events": true, "fs": true, "http": true, "http2": true,
	"https": true, "inspector": true, "module": true, "net": true, "os": true, "path": true,
	"perf_hooks": true, "process": true, "punycode": true, "querystring": true, "readline": true,
	"repl": true, "stream": true, "string_decoder": true, "sys": true, "timers": true, "tls": true,
	"trace_events": true, "tty": true, "url": true, "util": true, "v8": true, "vm": true,
	"wasi": true, "worker_threads": true, "zlib": true, "bun": true,
	"assert/strict": true, "dns/promises": true, "fs/promises": true, "inspector/promises": true,
	"path/posix": true, "path/win32": true, "readline/promises": true, "stream/consumers": true,
	"stream/promises": true, "stream/web": true, "timers/promises": true, "util/types": true,
}

// isBuiltin reports whether the specifier s names a runtime builtin. Only
// the exact names Node defines count: "path/x" is not one, and bun would look
// for a package "path" in node_modules for it.
func isBuiltin(s string) bool {
	if strings.HasPrefix(s, "node:") || strings.HasPrefix(s, "bun:") {
		return true
	}
	return nodeBuiltins[s]
}

// stripComments returns src with its // and /* */ comments replaced by
// spaces (newlines kept), leaving string and template literals intact. It
// does not recognise regular expression literals; a quote inside one can make
// it misread what follows, which at worst refuses a module or leaves an
// import uncopied, so the engine fails to start rather than load a source.
func stripComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	blank := func(s string) {
		for _, r := range s {
			if r == '\n' {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		}
	}
	// depth counts the ${ ... } of template literals the scan is inside; when
	// a } closes one, the scan returns to the template's text.
	var depth []int
	braces := 0
	i := 0
	for i < len(src) {
		c := src[i]
		switch {
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			j := strings.IndexByte(src[i:], '\n')
			if j < 0 {
				j = len(src) - i
			}
			blank(src[i : i+j])
			i += j
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			j := strings.Index(src[i+2:], "*/")
			end := len(src)
			if j >= 0 {
				end = i + 2 + j + 2
			}
			blank(src[i:end])
			i = end
		case c == '"' || c == '\'':
			j := i + 1
			for j < len(src) && src[j] != c && src[j] != '\n' {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			if j < len(src) {
				j++
			}
			b.WriteString(src[i:j])
			i = j
		case c == '`':
			i = templateText(src, i+1, &b)
			if i < len(src) && src[i-1] == '{' {
				depth = append(depth, braces)
			}
		case c == '{':
			braces++
			b.WriteByte(c)
			i++
		case c == '}':
			if n := len(depth); n > 0 && depth[n-1] == braces {
				depth = depth[:n-1]
				b.WriteByte(c)
				i = templateText(src, i+1, &b)
				if i < len(src) && src[i-1] == '{' {
					depth = append(depth, braces)
				}
				continue
			}
			braces--
			b.WriteByte(c)
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// templateText copies template literal text from src[i:] to b, up to and
// including the closing backquote or an opening ${, and returns the index
// after it.
func templateText(src string, i int, b *strings.Builder) int {
	start := i - 1
	if src[start] != '`' {
		start = i
	}
	for i < len(src) {
		switch {
		case src[i] == '\\':
			i += 2
			continue
		case src[i] == '`':
			b.WriteString(src[start : i+1])
			return i + 1
		case src[i] == '$' && i+1 < len(src) && src[i+1] == '{':
			b.WriteString(src[start : i+2])
			return i + 2
		}
		i++
	}
	if i > len(src) {
		i = len(src)
	}
	b.WriteString(src[start:i])
	return i
}
