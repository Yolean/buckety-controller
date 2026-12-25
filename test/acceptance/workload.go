package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Marker lines of the workload scripts (workloads/prelude.sh).
const (
	markerOK       = "acceptance-ok: "
	markerFailed   = "acceptance-failed: "
	markerAccepted = "acceptance-accepted: "
	markerStepOK   = "step-ok: "
	markerStepFail = "step-failed: "
)

// pod is a workload that gets everything about the resource from the
// access Secret, with secretKeyRef, as a consumer's would. It complies
// with the restricted Pod Security Standard, so that it also runs in
// clusters that enforce it.
func (b *backendRun) pod(name, secret, mode string) *corev1.Pod {
	env := []corev1.EnvVar{
		{Name: "MODE", Value: mode},
		{Name: "POD", Value: name},
		{Name: "DRIVER", Value: b.Driver},
		{Name: "MAIL_TO", Value: b.Test.MailTo},
		// The access's consumerGroupPrefix, which a consumer's author
		// writes in both places.
		{Name: "GROUP_PREFIX", Value: b.groupPrefix(strings.TrimSuffix(secret, secretSuffix))},
	}
	for _, k := range b.profile.env {
		env = append(env, corev1.EnvVar{Name: k.env, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: k.key, Optional: ptr.To(k.optional),
		}}})
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: b.namespace, Name: name, Labels: map[string]string{labelRun: b.s.run}},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  ptr.To(false),
			EnableServiceLinks:            ptr.To(false),
			TerminationGracePeriodSeconds: ptr.To(int64(1)),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(65532)), RunAsGroup: ptr.To(int64(65532)),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name: "workload", Image: b.profile.image, Env: env,
				Command: []string{"sh", "-c", prelude + "\n" + b.profile.script},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("768Mi")},
				},
				VolumeMounts: []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}},
			}},
			Volumes: []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
		},
	}
}

// runOnce runs a workload to its end and returns what its marker line
// says.
func (b *backendRun) runOnce(ctx context.Context, name, secret, mode string) (string, error) {
	if err := b.s.c.Create(ctx, b.pod(name, secret, mode)); err != nil {
		return "", err
	}
	return b.waitDone(ctx, name)
}

// waitDone waits for a pod to end and judges it by phase and log
// together.
func (b *backendRun) waitDone(ctx context.Context, name string) (string, error) {
	var last corev1.Pod
	err := poll(ctx, b.s.timeout, func() (bool, error) {
		if err := b.s.c.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: name}, &last); err != nil {
			return false, err
		}
		if w := waiting(&last); w != nil && (w.Reason == "CreateContainerConfigError" || w.Reason == "InvalidImageName") {
			return false, fmt.Errorf("pod %s cannot start: %s: %s", name, w.Reason, w.Message)
		}
		return last.Status.Phase == corev1.PodSucceeded || last.Status.Phase == corev1.PodFailed, nil
	})
	if errors.Is(err, errTimeout) {
		log, _ := b.logs(ctx, name)
		return "", fmt.Errorf("pod %s did not end in %s: %s%s", name, b.s.timeout, podState(&last), tail(log))
	}
	if err != nil {
		return "", err
	}
	log, err := b.logs(ctx, name)
	if err != nil {
		return "", fmt.Errorf("pod %s ended as %s, but its log could not be read: %w", name, last.Status.Phase, err)
	}
	return judgeOnce(last.Status.Phase, log)
}

// judgeOnce decides a finished workload. Success takes both the phase
// and the marker: a pod whose log is empty or cut short has shown
// nothing.
func judgeOnce(phase corev1.PodPhase, log string) (string, error) {
	for line := range strings.SplitSeq(log, "\n") {
		if msg, ok := strings.CutPrefix(line, markerFailed); ok {
			return "", errors.New(msg + tail(strings.ReplaceAll(log, line, "")))
		}
	}
	if phase != corev1.PodSucceeded {
		return "", fmt.Errorf("the workload ended as %s%s", phase, tail(log))
	}
	for line := range strings.SplitSeq(log, "\n") {
		if msg, ok := strings.CutPrefix(line, markerOK); ok && strings.TrimSpace(msg) != "" {
			return msg, nil
		}
	}
	return "", fmt.Errorf("the workload exited 0, but its log has no %q line%s", strings.TrimSpace(markerOK), tail(log))
}

// steps are the rounds a running workload has reported.
type steps struct {
	ok, failed int
	lastFailed string
	// streak is how many rounds worked since the last that failed.
	streak int
}

func countSteps(log string) steps {
	var s steps
	for line := range strings.SplitSeq(log, "\n") {
		if strings.HasPrefix(line, markerStepOK) {
			s.ok++
			s.streak++
		} else if msg, ok := strings.CutPrefix(line, markerStepFail); ok {
			s.failed++
			s.streak = 0
			s.lastFailed = msg
		}
	}
	return s
}

// running reads the rounds of a running workload; an ended one is an
// error, as it is meant to run until it is stopped.
func (b *backendRun) running(ctx context.Context, name string) (steps, error) {
	var p corev1.Pod
	if err := b.s.c.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: name}, &p); err != nil {
		return steps{}, err
	}
	if p.Status.Phase == corev1.PodPending {
		return steps{}, nil
	}
	log, err := b.logs(ctx, name)
	if err != nil {
		return steps{}, err
	}
	if p.Status.Phase != corev1.PodRunning {
		return steps{}, fmt.Errorf("the running workload ended as %s%s", p.Status.Phase, tail(log))
	}
	return countSteps(log), nil
}

func (b *backendRun) logs(ctx context.Context, pod string) (string, error) {
	r, err := b.s.logs.CoreV1().Pods(b.namespace).GetLogs(pod, &corev1.PodLogOptions{}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer r.Close()
	out, err := io.ReadAll(r)
	return string(out), err
}

func waiting(p *corev1.Pod) *corev1.ContainerStateWaiting {
	for _, c := range p.Status.ContainerStatuses {
		if c.State.Waiting != nil {
			return c.State.Waiting
		}
	}
	return nil
}

func podState(p *corev1.Pod) string {
	s := string(p.Status.Phase)
	if w := waiting(p); w != nil {
		s += ", " + w.Reason + ": " + w.Message
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			s += ", not scheduled: " + c.Message
		}
	}
	return s
}

// tail is the end of a log for an error message. The scripts print no
// credential.
func tail(log string) string {
	lines := strings.FieldsFunc(log, func(r rune) bool { return r == '\n' })
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > 4 {
		lines = lines[len(lines)-4:]
	}
	s := strings.Join(lines, "\n")
	if len(s) > 1000 {
		s = "..." + s[len(s)-1000:]
	}
	return "\n" + s
}

var errTimeout = errors.New("timed out")

// poll calls f every half second until it reports true or an error, or
// the timeout passes.
func poll(ctx context.Context, timeout time.Duration, f func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	for {
		done, err := f()
		if err != nil || done {
			return err
		}
		if time.Now().After(deadline) {
			return errTimeout
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
