// Command acceptance checks that bucketies work in a cluster that has
// buckety-controller and its backends installed. For each backend it
// applies a Buckety and BucketyAccesses in a namespace of its own, and
// runs workloads that use the resource with nothing but the access
// Secret. With --scale-to-zero it also checks that the resources can
// be used while the controller is down. It installs nothing, and
// removes what it made.
//
//	go run ./test/acceptance --context <kube context> [--scale-to-zero]
//
// See docs/acceptance.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
)

// suite is one run against one installation.
type suite struct {
	c    client.Client
	logs kubernetes.Interface // what client.Client does not do: logs and scale

	run         string
	namespace   string
	deployment  string
	scaleToZero bool
	keep        bool
	timeout     time.Duration
	hookCommand string

	installed *discovered
	report    *reporter
	// late are checks that go on while the next ones run.
	late sync.WaitGroup
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	s := &suite{run: randomID()}
	fs := flag.NewFlagSet("acceptance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	kubeContext := fs.String("context", "", "kube context of the cluster to test; required, there is no default")
	fs.StringVar(&s.namespace, "controller-namespace", "buckety", "namespace of the controller")
	fs.StringVar(&s.deployment, "controller-deployment", "buckety-controller", "name of the controller's Deployment")
	only := fs.String("backends", "", "comma-separated names of the backends to test; default all")
	configFile := fs.String("config", "", "settings per backend, see docs/acceptance.md; without it the backends are read from the controller's config")
	fs.BoolVar(&s.scaleToZero, "scale-to-zero", false, "also scale the controller to zero and back, to test that resources can be used without it; meanwhile nobody can create or change a Buckety in the cluster")
	resultsFile := fs.String("results", "acceptance-results.json", "results file; empty for none")
	fs.DurationVar(&s.timeout, "timeout", 3*time.Minute, "limit of each wait, image pulls included")
	fs.BoolVar(&s.keep, "keep", false, "leave the test namespaces standing")
	fs.StringVar(&s.hookCommand, "hook", "", "command run at points of the test as <command> <event> <backend> <namespace>, to seed faults (test/acceptance/selftest)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *kubeContext == "" || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "acceptance: give the cluster with --context; no other arguments are taken")
		return 2
	}
	s.report = newReporter(stdout, s.run)
	if err := s.connect(*kubeContext); err != nil {
		fmt.Fprintf(stderr, "acceptance: %v\n", err)
		return 2
	}
	sc, err := loadSuiteConfig(*configFile)
	if err != nil {
		fmt.Fprintf(stderr, "acceptance: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		// A second signal ends the process at once.
		stop()
	}()

	if s.installed, err = discover(ctx, s.c, s.namespace, s.deployment, sc); err != nil {
		fmt.Fprintf(stderr, "acceptance: %v\n", err)
		return 2
	}
	backends, err := choose(s.installed.backends, *only)
	if err != nil {
		fmt.Fprintf(stderr, "acceptance: %v\n", err)
		return 2
	}
	s.describe(backends)
	s.test(ctx, backends)
	return s.report.finish(*resultsFile)
}

// test runs every check. It returns only when what it made is removed
// and the controller is scaled as it was.
func (s *suite) test(ctx context.Context, backends []backend) {
	if !s.report.do(ctx, installation, "", checkControllerUp, func(context.Context) (string, error) {
		d := s.installed.deployment
		if err := available(d); err != nil {
			return "", err
		}
		return fmt.Sprintf("%d of %d replicas, webhook failurePolicy %s", d.Status.AvailableReplicas, d.Status.Replicas, s.installed.failurePolicy), nil
	}) {
		for _, b := range backends {
			s.report.skip(b.Name, b.Driver, checkProvision, "not run: the controller is not available")
		}
		return
	}

	defer func() {
		if ctx.Err() != nil {
			s.report.add(check{Backend: installation, Check: "interrupted", Result: fail, Detail: "the run was interrupted: what it did not get to is not tested"})
		}
	}()

	var runs []*backendRun
	for i, b := range backends {
		if b.Test.Skip != "" {
			s.report.skip(b.Name, b.Driver, checkProvision, "the backend is left out: "+b.Test.Skip)
			continue
		}
		p, err := newProfile(b)
		if err != nil {
			s.report.skip(b.Name, b.Driver, checkProvision, err.Error())
			continue
		}
		runs = append(runs, &backendRun{backend: b, s: s, profile: p, namespace: s.namespacePrefix() + shortName(i, b.Name)})
	}
	defer func() {
		s.late.Wait()
		if s.keep {
			for _, b := range runs {
				b.skip(checkCleanup, "--keep: namespace "+b.namespace+" is left")
			}
			return
		}
		// After an interrupt too.
		ctx := context.WithoutCancel(ctx)
		s.each(runs, func(b *backendRun) { b.do(ctx, checkCleanup, b.cleanup) })
	}()

	s.each(runs, func(b *backendRun) { b.whileUp(ctx) })
	if !s.scaleToZero {
		s.report.skip(installation, "", checkControllerDown, "use without the controller is not tested: it takes --scale-to-zero")
		return
	}
	s.offTheDataPath(ctx, runs)
}

func (s *suite) connect(kubeContext string) error {
	conf, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext},
	).ClientConfig()
	if err != nil {
		return err
	}
	// Many short waits run at once.
	conf.QPS, conf.Burst = 100, 200
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(bucketyv1.AddToScheme(scheme))
	if s.c, err = client.New(conf, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	s.logs, err = kubernetes.NewForConfig(conf)
	return err
}

// describe prints what is about to be tested.
func (s *suite) describe(backends []backend) {
	d := s.installed.deployment
	image := ""
	if c := d.Spec.Template.Spec.Containers; len(c) > 0 {
		image = c[0].Image
	}
	replicas := int32(1)
	if d.Spec.Replicas != nil {
		replicas = *d.Spec.Replicas
	}
	s.report.res.Controller = controllerSummary{Namespace: s.namespace, Deployment: s.deployment, Image: image,
		Replicas: replicas, FailurePolicy: s.installed.failurePolicy}
	names := make([]string, len(backends))
	for i, b := range backends {
		names[i] = b.Name + " (" + b.Driver + ")"
	}
	s.logf("run %s, controller %s, backends: %s", s.run, image, strings.Join(names, ", "))
	s.logf("namespaces %s*, label %s=%s", s.namespacePrefix(), labelRun, s.run)
	for _, n := range s.installed.notes {
		s.report.finding(n)
	}
}

func (s *suite) logf(format string, a ...any) {
	s.report.mu.Lock()
	defer s.report.mu.Unlock()
	fmt.Fprintf(s.report.out, "      "+format+"\n", a...)
}

// each runs f for all backends at once.
func (s *suite) each(runs []*backendRun, f func(*backendRun)) {
	var wg sync.WaitGroup
	for _, b := range runs {
		wg.Go(func() {
			_, err := protect(context.Background(), func(context.Context) (string, error) { f(b); return "", nil })
			if err != nil {
				s.report.add(check{Backend: b.Name, Driver: b.Driver, Check: "suite", Result: fail, Detail: err.Error()})
			}
		})
	}
	wg.Wait()
}

// eachErr runs f for all backends at once and joins the errors.
func (s *suite) eachErr(runs []*backendRun, f func(*backendRun) error) error {
	errs := make([]error, len(runs))
	var wg sync.WaitGroup
	for i, b := range runs {
		wg.Go(func() {
			_, errs[i] = protect(context.Background(), func(context.Context) (string, error) { return "", f(b) })
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// hook runs the fault seeding command, when there is one.
func (s *suite) hook(ctx context.Context, event string, b *backendRun) {
	if s.hookCommand == "" {
		return
	}
	args := []string{event}
	if b != nil {
		args = append(args, b.Name, b.namespace)
	}
	out, err := exec.CommandContext(ctx, s.hookCommand, args...).CombinedOutput()
	if err != nil {
		s.report.add(check{Backend: installation, Check: "hook " + event, Result: fail, Detail: fmt.Sprintf("%v: %s", err, out)})
	} else if len(out) > 0 {
		s.logf("hook %s: %s", strings.Join(args, " "), oneLine(strings.TrimSpace(string(out))))
	}
}

func (s *suite) namespacePrefix() string { return "bkacc-" + s.run + "-" }

// available says why a Deployment cannot be relied on to act.
func available(d *appsv1.Deployment) error {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	switch {
	case want == 0:
		return fmt.Errorf("Deployment %s/%s is scaled to 0", d.Namespace, d.Name)
	case d.Status.ObservedGeneration < d.Generation || d.Status.UpdatedReplicas < want:
		return fmt.Errorf("Deployment %s/%s is rolling out", d.Namespace, d.Name)
	case d.Status.AvailableReplicas < want:
		return fmt.Errorf("Deployment %s/%s has %d of %d replicas available", d.Namespace, d.Name, d.Status.AvailableReplicas, want)
	}
	return nil
}

func choose(found []backend, only string) ([]backend, error) {
	if only == "" {
		return found, nil
	}
	var out []backend
	for name := range strings.SplitSeq(only, ",") {
		i := slices.IndexFunc(found, func(b backend) bool { return b.Name == strings.TrimSpace(name) })
		if i < 0 {
			return nil, fmt.Errorf("the installation has no backend %q", name)
		}
		out = append(out, found[i])
	}
	return out, nil
}

var notNameChar = regexp.MustCompile(`[^a-z0-9]+`)

// shortName is a namespace suffix for a backend. Short, since names
// derived from the namespace have limits (a GCP service account id is
// at most 30 characters); the index keeps it unique.
func shortName(i int, name string) string {
	n := notNameChar.ReplaceAllString(strings.ToLower(name), "")
	return fmt.Sprintf("%d%s", i, n[:min(len(n), 10)])
}

func randomID() string {
	const letters = "bcdfghjklmnpqrstvwxz"
	b := make([]byte, 4)
	for i := range b {
		b[i] = letters[rand.IntN(len(letters))]
	}
	return string(b)
}
