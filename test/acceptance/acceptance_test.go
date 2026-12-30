package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
)

// A workload that shows nothing must not pass, whatever its exit code.
func TestJudgeOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		phase corev1.PodPhase
		log   string
		want  string // the detail, or empty for a failure
	}{
		"marker":                {corev1.PodSucceeded, "noise\nacceptance-ok: put and get\n", "put and get"},
		"empty log":             {corev1.PodSucceeded, "", ""},
		"log without a marker":  {corev1.PodSucceeded, "all went well\n", ""},
		"marker without detail": {corev1.PodSucceeded, "acceptance-ok: \n", ""},
		"marker, then crashed":  {corev1.PodFailed, "acceptance-ok: put\n", ""},
		"failed marker":         {corev1.PodSucceeded, "acceptance-failed: list\nacceptance-ok: put\n", ""},
		"only accepted":         {corev1.PodSucceeded, "acceptance-accepted: the credential works\n", ""},
	} {
		got, err := judgeOnce(tc.phase, tc.log)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
}

func TestJudgeSteps(t *testing.T) {
	before := steps{ok: 10, failed: 3} // failures from before do not count
	for name, tc := range map[string]struct {
		now  steps
		err  error
		pass bool
	}{
		"enough":                {steps{ok: 15, failed: 3}, nil, true},
		"no new round":          {steps{ok: 10, failed: 3}, errTimeout, false},
		"too few":               {steps{ok: 12, failed: 3}, errTimeout, false},
		"one failed":            {steps{ok: 20, failed: 4, lastFailed: "x"}, nil, false},
		"log could not be read": {steps{}, errors.New("no"), false},
	} {
		detail, err := judgeSteps(before, tc.now, tc.err)
		if (err == nil) != tc.pass || (detail != "") != tc.pass {
			t.Errorf("%s: got %q, %v", name, detail, err)
		}
	}
	if got := countSteps("step-ok: 1\nWARN step-ok\nstep-failed: 2: gone\nstep-ok: 3\n"); got != (steps{ok: 2, failed: 1, lastFailed: "2: gone", streak: 1}) {
		t.Errorf("countSteps: %+v", got)
	}
}

func TestReporter(t *testing.T) {
	ctx := context.Background()
	r := newReporter(io.Discard, "test")
	run := func(detail string, err error) string {
		r.do(ctx, "b", "d", "c", func(context.Context) (string, error) { return detail, err })
		return r.res.Checks[len(r.res.Checks)-1].Result
	}
	if got := run("saw it", nil); got != pass {
		t.Errorf("a detail: %s", got)
	}
	if got := run("", nil); got != fail {
		t.Errorf("no detail: %s", got)
	}
	if got := run("saw it", errors.New("no")); got != fail {
		t.Errorf("an error: %s", got)
	}
	if got := run("", errSkip("why")); got != skip {
		t.Errorf("a skip: %s", got)
	}
	r.do(ctx, "b", "d", "c", func(context.Context) (string, error) { panic("bug") })
	if got := r.res.Checks[len(r.res.Checks)-1].Result; got != fail {
		t.Errorf("a panic: %s", got)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	r.do(cancelled, "b", "d", "c", func(ctx context.Context) (string, error) { return "", ctx.Err() })
	if got := r.res.Checks[len(r.res.Checks)-1].Result; got != skip {
		t.Errorf("an interrupted check: %s", got)
	}
	file := filepath.Join(t.TempDir(), "results.json")
	if code := r.finish(file); code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
	var res results
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &res); err != nil || res.Result != fail || len(res.Checks) != 6 {
		t.Errorf("results file: %v, %+v", err, res)
	}
	for _, tc := range []struct{ passed, failed, skipped, want int }{{1, 0, 5, 0}, {5, 1, 0, 1}, {0, 0, 5, 2}, {0, 0, 0, 2}} {
		if got := exitCode(map[string]int{pass: tc.passed, fail: tc.failed, skip: tc.skipped}); got != tc.want {
			t.Errorf("%+v: exit code %d", tc, got)
		}
	}
}

const config = `
backends:
- name: kafka
  driver: kadm
  allowedNamePrefixes: ["${namespace}."]
  config: {seedBrokers: ["k:9092"], securityProtocol: SASL_SSL, admin: {password: "${P}"}}
- name: db
  driver: mysql
  config: {host: h, adminPassword: hunter2, namePrefix: x_}
`

func TestParseControllerConfig(t *testing.T) {
	bs, err := parseControllerConfig([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	if len(bs) != 2 || bs[0].Config.SecurityProtocol != "SASL_SSL" || bs[1].Config.NamePrefix != "x_" || len(*bs[0].AllowedNamePrefixes) != 1 {
		t.Errorf("got %+v", bs)
	}
	for _, bad := range []string{"", "backends: []", "backends: hunter2", "backends: [{name: {hunter2: x}}]"} {
		if _, err := parseControllerConfig([]byte(bad)); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestConfigVolume(t *testing.T) {
	d := func(args ...string) *appsv1.Deployment {
		d := &appsv1.Deployment{}
		d.Spec.Template.Spec = corev1.PodSpec{
			Containers: []corev1.Container{{Args: args, VolumeMounts: []corev1.VolumeMount{
				{Name: "tls", MountPath: "/tls"}, {Name: "one", MountPath: "/etc/buckety"}, {Name: "two", MountPath: "/conf/"}}}},
			Volumes: []corev1.Volume{{Name: "tls"}, {Name: "one"}, {Name: "two"}},
		}
		return d
	}
	for want, args := range map[string][]string{"one": {"--periodic-recheck=5m"}, "two": {"-c", "/conf"}} {
		if v, err := configVolume(d(args...)); err != nil || v.Name != want {
			t.Errorf("%v: %v, %v", args, v, err)
		}
	}
	if v, err := configVolume(d("--c=/conf")); err != nil || v.Name != "two" {
		t.Errorf("--c=: %v, %v", v, err)
	}
	if _, err := configVolume(d("-c", "/elsewhere")); err == nil {
		t.Error("an unmounted config directory was found")
	}
}

func TestOverlay(t *testing.T) {
	found, err := parseControllerConfig([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	got, err := overlay(found, []backend{{Name: "db", Test: testSettings{Skip: "why"}}, {Name: "new", Driver: "s3"}})
	if err != nil || len(got) != 3 || got[1].Test.Skip != "why" || got[1].Driver != "mysql" || got[2].Name != "new" {
		t.Errorf("got %+v, %v", got, err)
	}
	for name, l := range map[string]backend{
		"no name":        {Driver: "s3"},
		"a typo":         {Name: "dbb"},
		"a wrong driver": {Name: "db", Driver: "s3"},
	} {
		if _, err := overlay(found, []backend{l}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestProfile(t *testing.T) {
	prefixes := func(p ...string) *[]string { return &p }
	for name, tc := range map[string]struct {
		b    backend
		want string
	}{
		"kadm":                 {backend{Driver: "kadm"}, "${namespace}.${name}"},
		"s3":                   {backend{Driver: "s3"}, "${namespace}-${name}"},
		"mysql":                {backend{Driver: "mysql"}, "b_${namespace}_${name}"},
		"mysql prefix":         {backend{Driver: "mysql", Config: backendConfig{NamePrefix: "x_"}}, "x_${namespace}_${name}"},
		"allowed prefix":       {backend{Driver: "kadm", AllowedNamePrefixes: prefixes("shared.", "${backend.zone}.${namespace}.")}, "${backend.zone}.${namespace}.${name}"},
		"fixed prefix":         {backend{Driver: "s3", AllowedNamePrefixes: prefixes("site-")}, "site-${namespace}-${name}"},
		"annotated names only": {backend{Driver: "s3", AllowedNamePrefixes: prefixes()}, "${namespace}-${name}"},
		"operator's name":      {backend{Driver: "s3", AllowedNamePrefixes: prefixes("a-"), Test: testSettings{Name: "a-b"}}, "a-b"},
	} {
		p, err := newProfile(tc.b)
		if err != nil || p.name != tc.want {
			t.Errorf("%s: %v, %v", name, p, err)
		}
	}
	if _, err := newProfile(backend{Driver: "new-driver"}); err == nil {
		t.Error("a driver without a workload has a profile")
	}

	// Where a credential is the access's own its revocation is tested.
	for name, tc := range map[string]struct {
		b         backend
		revocable bool
	}{
		"kadm":            {backend{Driver: "kadm"}, false},
		"kadm with users": {backend{Driver: "kadm", Config: backendConfig{SecurityProtocol: "SASL_SSL"}}, true},
		"mysql":           {backend{Driver: "mysql"}, true},
		"mailbridge":      {backend{Driver: "mailbridge"}, true},
		"sendgrid":        {backend{Driver: "sendgrid"}, false},
		"gcs":             {backend{Driver: "gcs"}, false},
		"gcs with an SA":  {backend{Driver: "gcs", Parameters: map[string]string{"serviceAccount": "${name}"}}, true},
	} {
		if p, err := newProfile(tc.b); err != nil || p.revocable != tc.revocable {
			t.Errorf("%s: %+v, %v", name, p, err)
		}
	}
}

func TestImagesArePinned(t *testing.T) {
	pinned := regexp.MustCompile(`^[^@]+:[^@:]+@sha256:[0-9a-f]{64}$`)
	for _, i := range []string{kafkaImage, awsImage, mysqlImage, curlImage} {
		if !pinned.MatchString(i) {
			t.Errorf("%s is not a tag with a digest", i)
		}
	}
}

func TestConfidentialClient(t *testing.T) {
	for name, tc := range map[string]struct {
		snippet, id string
		sa          bool
	}{
		"prefers a service account": {`{"clients":[{"clientId":"spa","publicClient":true},{"clientId":"web"},{"clientId":"${name}-x","serviceAccountsEnabled":true}]}`, "${name}-x", true},
		"templated values":          {`{"clients":[{"clientId":"web","redirectUris":"${parameters['r']}"}]}`, "web", false},
		"only public":               {`{"clients":[{"clientId":"spa","publicClient":true}]}`, "", false},
		"not JSON":                  {``, "", false},
	} {
		if id, sa := confidentialClient(tc.snippet); id != tc.id || sa != tc.sa {
			t.Errorf("%s: %q, %t", name, id, sa)
		}
	}
}

func TestSettled(t *testing.T) {
	ready := []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
	b := func(gen, observed int64, c []metav1.Condition) *bucketyv1.Buckety {
		return &bucketyv1.Buckety{ObjectMeta: metav1.ObjectMeta{Generation: gen},
			Status: bucketyv1.BucketyStatus{ObservedGeneration: observed, Conditions: c}}
	}
	deleting := b(1, 1, ready)
	deleting.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
	for name, tc := range map[string]struct {
		o    *bucketyv1.Buckety
		want bool
	}{
		"ready":            {b(2, 2, ready), true},
		"stale generation": {b(2, 1, ready), false},
		"no status":        {b(1, 0, nil), false},
		"not ready":        {b(1, 1, []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse}}), false},
		"deleting":         {deleting, false},
	} {
		if got, why := settled(tc.o); got != tc.want || (why == "") != tc.want {
			t.Errorf("%s: %t, %q", name, got, why)
		}
	}
}

func TestShortName(t *testing.T) {
	a, b := shortName(0, "cluster-objects-a"), shortName(1, "cluster-objects-b")
	if a == b || a != "0clusterobj" {
		t.Errorf("%s, %s", a, b)
	}
}

func TestConfigDirs(t *testing.T) {
	d := func(args ...string) *appsv1.Deployment {
		d := &appsv1.Deployment{}
		d.Spec.Template.Spec = corev1.PodSpec{Containers: []corev1.Container{{Args: args}}}
		return d
	}
	for want, args := range map[string][]string{
		"/etc/buckety /etc/buckety.d": nil,
		"/conf/ /conf.d":              {"-c", "/conf/"},
		"/conf /drop":                 {"--c=/conf", "--config-d", "/drop"},
		"/etc/buckety /drop":          {"--config-d=/drop"},
	} {
		if dir, dropIn := configDirs(d(args...)); dir+" "+dropIn != want {
			t.Errorf("%v: %s %s", args, dir, dropIn)
		}
	}
}

// As the controller reads drop-ins: lexical order, a name defined
// again replaces the earlier entry in its place, dot-files and other
// suffixes skipped.
func TestWithDropIns(t *testing.T) {
	base, err := parseControllerConfig([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	got, err := withDropIns(base, map[string][]byte{
		"20-db.yaml":   []byte("backends:\n- name: db\n  driver: mysql\n  config: {namePrefix: y_}\n"),
		"10-add.yaml":  []byte("backends:\n- name: added\n  driver: s3\n- name: db\n  driver: mysql\n  config: {namePrefix: z_}\n"),
		"..data":       []byte("not: [yaml"),
		".hidden.yaml": []byte("backends:\n- name: hidden\n  driver: s3\n"),
		"README.md":    []byte("backends: hunter2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range got {
		names = append(names, b.Name)
	}
	if strings.Join(names, ",") != "kafka,db,added" || got[1].Config.NamePrefix != "y_" {
		t.Errorf("got %+v", got)
	}
	if _, err := withDropIns(base, map[string][]byte{"50-bad.yaml": []byte("backends: hunter2")}); err == nil || !strings.Contains(err.Error(), "50-bad.yaml") || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("bad drop-in: %v", err)
	}
}
