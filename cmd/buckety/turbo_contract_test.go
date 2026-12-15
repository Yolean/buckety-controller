package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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

func loadPackageScripts(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(repoFile("package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("package.json: %v", err)
	}
	return p.Scripts
}

func TestTurboContract_TasksHaveScripts(t *testing.T) {
	cfg := loadTurbo(t)
	scripts := loadPackageScripts(t)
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
	for _, step := range []string{"go vet ./...", "go test ./...", "go run ./scripts/gen-cr-schemas", "git diff --exit-code -- schema/"} {
		if !strings.Contains(scripts["checks"], step) {
			t.Errorf("checks script %q does not run %s, as CI does", scripts["checks"], step)
		}
	}
	if got := scripts["contain"]; got != "scripts/contain.sh" {
		t.Errorf("contain script %q, want scripts/contain.sh", got)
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
// $STUB_PINNED, and build-image.sh prints $STUB_BUILT as the digest.
var containStubs = map[string]string{
	"go": `if [ "$1 $2 $3" = "mod edit -json" ]; then
  if [ -n "$STUB_TOOLCHAIN" ]; then printf '{"Go":"1.27.0","Toolchain":"%s"}\n' "$STUB_TOOLCHAIN"; else echo '{"Go":"1.27.0"}'; fi
else echo "go $*" >> "$STUB_LOG"; exit 1; fi`,
	"jq": `read -r in
case "$in" in (*'"Toolchain":"'*) t=${in#*'"Toolchain":"'}; echo "${t%%'"'*}" ;; esac`,
	"yq": `case "$1" in
  (*'.newTag'*) echo "$STUB_TAG" ;;
  (*'.digest'*) echo "$STUB_PINNED" ;;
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
