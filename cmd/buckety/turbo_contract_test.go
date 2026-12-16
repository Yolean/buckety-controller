package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// turbo runs the tasks in turbo.json through the scripts in package.json
// (`turbo run checks compile contain`). These tests pin the files that
// have to agree with each other, and what scripts/contain.sh does, without
// turbo, the Go toolchain's download, contain, crane or a registry.

type turboTask struct {
	Cache     *bool    `json:"cache"`
	DependsOn []string `json:"dependsOn"`
	Env       []string `json:"env"`
	Outputs   []string `json:"outputs"`
}

type turboConfig struct {
	GlobalPassThroughEnv []string             `json:"globalPassThroughEnv"`
	Tasks                map[string]turboTask `json:"tasks"`
}

func repoFile(elem ...string) string {
	return filepath.Join(append([]string{"..", ".."}, elem...)...)
}

// stripJSONC removes // line comments, which turbo.json allows, and
// leaves string contents alone.
func stripJSONC(src string) string {
	var out strings.Builder
	inString := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch {
		case inString:
			out.WriteByte(c)
			if c == '\\' && i+1 < len(src) {
				i++
				out.WriteByte(src[i])
			} else if c == '"' {
				inString = false
			}
		case c == '"':
			inString = true
			out.WriteByte(c)
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			for i < len(src) && src[i] != '\n' {
				i++
			}
			out.WriteByte('\n')
		default:
			out.WriteByte(c)
		}
	}
	return out.String()
}

func loadTurbo(t *testing.T) turboConfig {
	t.Helper()
	raw, err := os.ReadFile(repoFile("turbo.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c turboConfig
	if err := json.Unmarshal([]byte(stripJSONC(string(raw))), &c); err != nil {
		t.Fatalf("turbo.json: %v", err)
	}
	return c
}

type packageJSON struct {
	PackageManager *string `json:"packageManager"`
	DevEngines     struct {
		PackageManager struct {
			Name    string `json:"name"`
			Version string `json:"version"`
			OnFail  string `json:"onFail"`
		} `json:"packageManager"`
	} `json:"devEngines"`
	Scripts map[string]string `json:"scripts"`
}

func loadPackage(t *testing.T) packageJSON {
	t.Helper()
	raw, err := os.ReadFile(repoFile("package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var p packageJSON
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("package.json: %v", err)
	}
	return p
}

// the pnpm versions package.json accepts, as devEngines.packageManager
const pnpmRange = ">=12.16.1 <13"

// checkPnpmLock fails unless raw is the pnpm-lock.yaml pnpm 12 writes for
// a project without dependencies: a document with pnpm itself under the
// root importer's packageManagerDependencies, specified as versionRange,
// and the project's document, which pnpm install adds and without which
// the next pnpm install rewrites the file.
func checkPnpmLock(t *testing.T, raw []byte, versionRange string) {
	t.Helper()
	type lockDoc struct {
		LockfileVersion string `json:"lockfileVersion"`
		Importers       map[string]struct {
			PackageManagerDependencies map[string]struct {
				Specifier string `json:"specifier"`
			} `json:"packageManagerDependencies"`
		} `json:"importers"`
	}
	var docs []lockDoc
	for _, d := range strings.Split(string(raw), "\n---\n") {
		d = strings.TrimPrefix(d, "---\n")
		if strings.TrimSpace(d) == "" {
			continue
		}
		var doc lockDoc
		if err := yaml.Unmarshal([]byte(d), &doc); err != nil {
			t.Fatalf("pnpm-lock.yaml: %v", err)
		}
		docs = append(docs, doc)
	}
	if len(docs) != 2 {
		t.Fatalf("pnpm-lock.yaml has %d documents, want pnpm's and the project's", len(docs))
	}
	if got := docs[0].Importers["."].PackageManagerDependencies["pnpm"].Specifier; got != versionRange {
		t.Errorf("pnpm-lock.yaml records pnpm %q, want %q", got, versionRange)
	}
	if _, ok := docs[1].Importers["."]; !ok || docs[1].LockfileVersion == "" {
		t.Errorf("pnpm-lock.yaml lacks the project's document, which pnpm install writes")
	}
}

func TestTurboContract_TasksHaveScripts(t *testing.T) {
	cfg := loadTurbo(t)
	pkg := loadPackage(t)
	scripts := pkg.Scripts
	// turbo runs the scripts with the package manager devEngines names; pnpm
	// with onFail error fails outside the range instead of switching to a
	// version of its own, which a packageManager field would make it do
	pm := pkg.DevEngines.PackageManager
	if pm.Name != "pnpm" || pm.Version != pnpmRange || pm.OnFail != "error" {
		t.Errorf("package.json devEngines.packageManager %+v, want pnpm %s with onFail error", pm, pnpmRange)
	}
	if pkg.PackageManager != nil {
		t.Errorf("package.json packageManager %q next to devEngines", *pkg.PackageManager)
	}
	// pnpm writes the lockfile on a run without one; committed, the run
	// leaves the tree as it was
	lock, err := os.ReadFile(repoFile("pnpm-lock.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	checkPnpmLock(t, lock, pnpmRange)
	if len(cfg.Tasks) == 0 {
		t.Fatal("turbo.json has no tasks")
	}
	for name, task := range cfg.Tasks {
		if scripts[name] == "" {
			t.Errorf("turbo task %q has no script of that name in package.json", name)
		}
		// a hit would pass without running: the Go toolchain is not hashed
		if task.Cache == nil || *task.Cache {
			t.Errorf("turbo task %q is cached", name)
		}
		if task.Outputs == nil {
			t.Errorf("turbo task %q declares no outputs", name)
		}
		for _, dep := range task.DependsOn {
			if _, ok := cfg.Tasks[dep]; !ok {
				t.Errorf("turbo task %q depends on %q, which is not a task", name, dep)
			}
		}
	}
	for name := range scripts {
		if _, ok := cfg.Tasks[name]; !ok {
			t.Errorf("package.json script %q is not a turbo task", name)
		}
	}
	if got, want := scripts["checks"], "go vet ./... && go test ./... && go run ./scripts/gen-cr-schemas && scripts/schemas-committed.sh"; got != want {
		t.Errorf("checks script %q, want %q, as CI's e2e job runs them", got, want)
	}
	if got := scripts["compile"]; got != "go build ./..." {
		t.Errorf("compile script %q, want go build ./...", got)
	}
	if got := scripts["contain"]; got != "scripts/contain.sh" {
		t.Errorf("contain script %q, want scripts/contain.sh", got)
	}
}

// turbo's strict env mode hands a task only what turbo.json names: the Go
// settings, or go builds with other caches, modules or toolchain, and the
// registry credentials crane pushes with.
func TestTurboContract_GlobalPassThroughEnv(t *testing.T) {
	cfg := loadTurbo(t)
	for _, name := range []string{
		"GOPATH", "GOCACHE", "GOMODCACHE", "GOFLAGS", "GOTOOLCHAIN", "GOPROXY", "GOSUMDB",
		"GOPRIVATE", "GONOSUMDB", "TMPDIR", "DOCKER_CONFIG",
	} {
		found := false
		for _, p := range cfg.GlobalPassThroughEnv {
			found = found || p == name
		}
		if !found {
			t.Errorf("globalPassThroughEnv %v lacks %s", cfg.GlobalPassThroughEnv, name)
		}
	}
}

// contain's outputs are what scripts/contain.sh and scripts/build-image.sh
// write, and IMAGE, which contain.sh pushes to, is an input of the task.
func TestTurboContract_ContainOutputs(t *testing.T) {
	cfg := loadTurbo(t)
	contain, ok := cfg.Tasks["contain"]
	if !ok {
		t.Fatal("no contain task")
	}
	for _, f := range []struct{ script, writes, output string }{
		{"contain.sh", "target/oci", "target/oci/**"},
		{"build-image.sh", "target/linux/amd64/buckety", "target/linux/**"},
	} {
		raw, err := os.ReadFile(repoFile("scripts", f.script))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), f.writes) {
			t.Errorf("scripts/%s does not write %s", f.script, f.writes)
		}
		found := false
		for _, o := range contain.Outputs {
			found = found || o == f.output
		}
		if !found {
			t.Errorf("contain outputs %v lack %s, where scripts/%s writes", contain.Outputs, f.output, f.script)
		}
	}
	if len(contain.Env) != 1 || contain.Env[0] != "IMAGE" {
		t.Errorf("contain env %v, want [IMAGE]", contain.Env)
	}
}

// stubs for scripts/contain.sh: each records its call in $STUB_LOG.
// go answers `go mod edit -json` with $STUB_TOOLCHAIN as the toolchain
// line, yq the release pin's newTag and digest with $STUB_TAG and
// $STUB_PINNED when asked for them in deploy/kustomize/release, and
// build-image.sh prints $STUB_BUILT as the digest.
var containStubs = map[string]string{
	"go": `if [ "$1 $2 $3" = "mod edit -json" ]; then
  if [ -n "$STUB_TOOLCHAIN" ]; then printf '{"Go":"1.27.0","Toolchain":"%s"}\n' "$STUB_TOOLCHAIN"; else echo '{"Go":"1.27.0"}'; fi
else echo "go $*" >> "$STUB_LOG"; exit 1; fi`,
	"jq": `read -r in
case "$in" in (*'"Toolchain":"'*) t=${in#*'"Toolchain":"'}; echo "${t%%'"'*}" ;; esac`,
	"yq": `case "$2|$1" in
  ('deploy/kustomize/release/kustomization.yaml|.images[] | select(.name == "ghcr.io/yolean/buckety-controller") | .newTag') echo "$STUB_TAG" ;;
  ('deploy/kustomize/release/kustomization.yaml|.images[] | select(.name == "ghcr.io/yolean/buckety-controller") | .digest') echo "$STUB_PINNED" ;;
  (*) echo "yq $*" >> "$STUB_LOG"; exit 1 ;;
esac`,
	"contain": `echo "contain $*" >> "$STUB_LOG"`,
	"crane":   `echo "crane $*" >> "$STUB_LOG"`,
}

// runContain runs a copy of scripts/contain.sh in a directory of its own,
// with scripts/build-image.sh stubbed and only the stubs, bash and dirname
// on PATH. It returns the recorded calls, the output and the exit error.
func runContain(t *testing.T, env map[string]string, without string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	for _, d := range []string{bin, filepath.Join(dir, "repo", "scripts")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"bash", "dirname"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s not on PATH", tool)
		}
		if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range containStubs {
		if name == without {
			continue
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	src, err := os.ReadFile(repoFile("scripts", "contain.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "repo", "scripts", "contain.sh"), src, 0o755); err != nil {
		t.Fatal(err)
	}
	build := `#!/bin/sh
echo "build-image.sh $* GOTOOLCHAIN=$GOTOOLCHAIN" >> "$STUB_LOG"
echo "$STUB_BUILT"
`
	if err := os.WriteFile(filepath.Join(dir, "repo", "scripts", "build-image.sh"), []byte(build), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "calls.log")
	cmd := exec.Command(filepath.Join(bin, "bash"), filepath.Join(dir, "repo", "scripts", "contain.sh"))
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + bin, "STUB_LOG=" + log}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, runErr := cmd.CombinedOutput()
	calls, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(calls), string(out), runErr
}

func TestContainScript(t *testing.T) {
	const (
		tag    = "20261214T090703Z"
		pinned = "sha256:0b44a890c025c4b5604b9aa137e13bb7097616b70ddea4af1cc4f6fc693716aa"
		other  = "sha256:d914b09fc76a5625d38ceb99f48e8ad4f452f009c60776773bff10d91e3b0065"
		image  = "registry.example/yolean/buckety-controller:abc123"
		build  = "build-image.sh " + tag + " target/oci GOTOOLCHAIN=go1.27.4\n"
	)
	base := map[string]string{"STUB_TAG": tag, "STUB_PINNED": pinned, "STUB_BUILT": pinned, "STUB_TOOLCHAIN": "go1.27.4"}
	with := func(kv ...string) map[string]string {
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			env[kv[i]] = kv[i+1]
		}
		return env
	}
	for _, c := range []struct {
		name    string
		env     map[string]string
		without string
		ok      bool
		calls   string
	}{
		{"the pin, pushed to IMAGE", with("IMAGE", image), "", true,
			build + "crane push target/oci " + image + "\n"},
		{"the pin, IMAGE unset", with(), "", true, build},
		{"the toolchain line over the caller's GOTOOLCHAIN", with("GOTOOLCHAIN", "local"), "", true, build},
		{"another digest is not pushed", with("IMAGE", image, "STUB_BUILT", other), "", false, build},
		{"IMAGE without crane stops before the build", with("IMAGE", image), "crane", false, ""},
		{"no contain stops before the build", with(), "contain", false, ""},
		{"no toolchain line stops before the build", with("STUB_TOOLCHAIN", ""), "", false, ""},
		{"no newTag in the pin", with("STUB_TAG", "null"), "", false, ""},
		{"no digest in the pin", with("STUB_PINNED", "null"), "", false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls, out, err := runContain(t, c.env, c.without)
			if c.ok != (err == nil) {
				t.Errorf("exit: %v, want success %v\n%s", err, c.ok, out)
			}
			if calls != c.calls {
				t.Errorf("calls:\n%s\nwant:\n%s\noutput:\n%s", calls, c.calls, out)
			}
		})
	}
}

// schemaRepo is a git repository in a directory of its own with a copy of
// scripts/schemas-committed.sh, schema/a.json committed and *.ignored
// under schema/ in .gitignore. git runs without the user's or the
// system's config.
type schemaRepo struct {
	t   *testing.T
	dir string
	git string
	env []string
}

func newSchemaRepo(t *testing.T) *schemaRepo {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	dir := t.TempDir()
	r := &schemaRepo{t: t, dir: dir, git: git, env: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir,
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid",
	}}
	src, err := os.ReadFile(repoFile("scripts", "schemas-committed.sh"))
	if err != nil {
		t.Fatal(err)
	}
	r.write("scripts/schemas-committed.sh", string(src))
	if err := os.Chmod(filepath.Join(dir, "scripts", "schemas-committed.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.write("schema/a.json", "{}\n")
	r.write(".gitignore", "schema/*.ignored\n")
	r.run("init", "-q")
	r.run("add", ".")
	r.run("commit", "-q", "-m", "schemas")
	return r
}

func (r *schemaRepo) write(name, content string) {
	r.t.Helper()
	p := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *schemaRepo) run(args ...string) {
	r.t.Helper()
	cmd := exec.Command(r.git, args...)
	cmd.Dir = r.dir
	cmd.Env = r.env
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// failLsFiles puts a git first on PATH that fails `git ls-files` and
// runs the real git for everything else.
func (r *schemaRepo) failLsFiles() {
	r.t.Helper()
	bin := filepath.Join(r.dir, ".stub")
	stub := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" != ls-files ] || { echo 'fatal: stub ls-files' >&2; exit 128; }; done\nexec " + r.git + " \"$@\"\n"
	if err := os.MkdirAll(bin, 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(stub), 0o755); err != nil {
		r.t.Fatal(err)
	}
	r.env[0] = "PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")
}

func TestSchemasCommitted(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(r *schemaRepo)
		ok    bool
		says  string
	}{
		{"as committed", func(r *schemaRepo) {}, true, ""},
		{"a tracked schema changed", func(r *schemaRepo) { r.write("schema/a.json", "{\"a\":1}\n") }, false, "schema/a.json"},
		{"an untracked schema", func(r *schemaRepo) { r.write("schema/b.json", "{}\n") }, false, "schema/b.json"},
		{"an untracked schema, status.showUntrackedFiles=no", func(r *schemaRepo) {
			r.run("config", "status.showUntrackedFiles", "no")
			r.write("schema/b.json", "{}\n")
		}, false, "schema/b.json"},
		{"a change staged", func(r *schemaRepo) {
			r.write("schema/a.json", "{\"a\":1}\n")
			r.run("add", "schema/a.json")
		}, true, ""},
		{"a new schema staged", func(r *schemaRepo) {
			r.write("schema/b.json", "{}\n")
			r.run("add", "schema/b.json")
		}, true, ""},
		{"an ignored file", func(r *schemaRepo) { r.write("schema/b.ignored", "x\n") }, true, ""},
		{"an untracked file elsewhere", func(r *schemaRepo) { r.write("other/b.json", "{}\n") }, true, ""},
		{"git ls-files fails", func(r *schemaRepo) { r.failLsFiles() }, false, "stub ls-files"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSchemaRepo(t)
			c.setup(r)
			cmd := exec.Command(filepath.Join(r.dir, "scripts", "schemas-committed.sh"))
			cmd.Dir = r.dir
			cmd.Env = r.env
			out, err := cmd.CombinedOutput()
			if c.ok != (err == nil) {
				t.Errorf("exit: %v, want success %v\n%s", err, c.ok, out)
			}
			if !strings.Contains(string(out), c.says) {
				t.Errorf("output does not name %q:\n%s", c.says, out)
			}
		})
	}
}
