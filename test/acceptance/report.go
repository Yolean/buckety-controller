package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// Results of a check.
const (
	pass = "pass"
	fail = "fail"
	skip = "skip"
)

// installation is the backend column of checks that are about the
// controller, not about one backend.
const installation = "(controller)"

// check is one line of output and one entry of the results file.
type check struct {
	Backend string  `json:"backend"`
	Driver  string  `json:"driver,omitempty"`
	Check   string  `json:"check"`
	Result  string  `json:"result"`
	Detail  string  `json:"detail"`
	Seconds float64 `json:"seconds"`
}

// results is the results file.
type results struct {
	Run        string            `json:"run"`
	Started    time.Time         `json:"started"`
	Seconds    float64           `json:"seconds"`
	Result     string            `json:"result"`
	Controller controllerSummary `json:"controller"`
	Findings   []string          `json:"findings"`
	Checks     []check           `json:"checks"`
}

type controllerSummary struct {
	Namespace     string `json:"namespace"`
	Deployment    string `json:"deployment"`
	Image         string `json:"image"`
	Replicas      int32  `json:"replicas"`
	FailurePolicy string `json:"webhookFailurePolicy"`
	// DownSeconds is how long the controller had no pod.
	DownSeconds float64 `json:"downSeconds,omitempty"`
}

// errSkip marks a check that did not test what it is named for.
type errSkip string

func (e errSkip) Error() string { return string(e) }

// reporter collects checks and prints each as it finishes.
type reporter struct {
	out     io.Writer
	mu      sync.Mutex
	res     results
	started time.Time
}

func newReporter(out io.Writer, run string) *reporter {
	now := time.Now()
	return &reporter{out: out, started: now, res: results{Run: run, Started: now.UTC().Truncate(time.Second)}}
}

// do runs one check and reports whether it passed. fn returns what it
// saw; an errSkip is a skip and any other error, or a panic, a
// failure. A pass without a detail is a failure: every check must say
// what it saw.
func (r *reporter) do(ctx context.Context, backend, driver, name string, fn func(context.Context) (string, error)) bool {
	start := time.Now()
	detail, err := protect(ctx, fn)
	c := check{Backend: backend, Driver: driver, Check: name, Result: pass, Detail: detail, Seconds: round(time.Since(start))}
	var s errSkip
	switch {
	case errors.As(err, &s):
		c.Result, c.Detail = skip, string(s)
	case err != nil && ctx.Err() != nil:
		// It says nothing about the installation. test reports the
		// interrupt itself, as a failure.
		c.Result, c.Detail = skip, "interrupted"
	case err != nil:
		c.Result, c.Detail = fail, err.Error()
	case strings.TrimSpace(detail) == "":
		c.Result, c.Detail = fail, "the check saw nothing"
	}
	r.add(c)
	return c.Result == pass
}

// protect turns a panic into an error, so that a bug in one check
// cannot end the process before the controller is scaled back up.
func protect(ctx context.Context, fn func(context.Context) (string, error)) (detail string, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	return fn(ctx)
}

func (r *reporter) setDownSeconds(s float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.res.Controller.DownSeconds = s
}

func (r *reporter) skip(backend, driver, name, reason string) {
	r.add(check{Backend: backend, Driver: driver, Check: name, Result: skip, Detail: reason})
}

func (r *reporter) add(c check) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.res.Checks = append(r.res.Checks, c)
	who := c.Backend
	if c.Driver != "" {
		who += " (" + c.Driver + ")"
	}
	fmt.Fprintf(r.out, "%s  %-26s %-24s %6.1fs  %s\n", strings.ToUpper(c.Result), who, c.Check, c.Seconds, oneLine(c.Detail))
}

// finding is something the operator should know that is not a pass or
// a failure of the suite. Repeated findings are kept once.
func (r *reporter) finding(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.res.Findings {
		if f == s {
			return
		}
	}
	r.res.Findings = append(r.res.Findings, s)
}

// finish writes the results file, prints the summary and returns the
// exit code: 0 only when something passed and nothing failed.
func (r *reporter) finish(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := map[string]int{}
	for _, c := range r.res.Checks {
		n[c.Result]++
	}
	code := exitCode(n)
	r.res.Result = map[int]string{0: "pass", 1: "fail", 2: "nothing tested"}[code]
	r.res.Seconds = round(time.Since(r.started))
	if r.res.Findings == nil {
		r.res.Findings = []string{}
	}
	if r.res.Checks == nil {
		r.res.Checks = []check{}
	}
	fmt.Fprintf(r.out, "\n")
	for _, f := range r.res.Findings {
		fmt.Fprintf(r.out, "FINDING  %s\n", f)
	}
	for _, c := range r.res.Checks {
		if c.Result == fail {
			fmt.Fprintf(r.out, "FAILED   %s %s\n", c.Backend, c.Check)
		}
	}
	fmt.Fprintf(r.out, "RESULT   %s: %d passed, %d failed, %d skipped in %.0fs\n", r.res.Result, n[pass], n[fail], n[skip], r.res.Seconds)
	if path == "" {
		return code
	}
	b, err := json.MarshalIndent(r.res, "", "  ")
	if err == nil {
		err = os.WriteFile(path, append(b, '\n'), 0o644)
	}
	if err != nil {
		fmt.Fprintf(r.out, "results file: %v\n", err)
		return max(code, 2)
	}
	fmt.Fprintf(r.out, "RESULTS  %s\n", path)
	return code
}

// exitCode is 1 with any failure, and 2 when nothing passed: a run
// that skipped everything has not accepted the installation.
func exitCode(n map[string]int) int {
	switch {
	case n[fail] > 0:
		return 1
	case n[pass] == 0:
		return 2
	}
	return 0
}

func round(d time.Duration) float64 {
	return float64(d.Round(100*time.Millisecond)) / float64(time.Second)
}

func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }), " | ")
}
