package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
)

const (
	// loopRounds is how many rounds a running workload must complete
	// in a row before the controller goes down, and again while it is.
	loopRounds = 5
	// leftAlone is how long an accepted CR is watched for a status
	// while the controller is down.
	leftAlone = 5 * time.Second
	// settle is how long the controller gets to act on an access after
	// an update to it, before its Secret is compared.
	settle = 5 * time.Second
)

// offTheDataPath scales the controller to zero and back, with checks
// before, between and after. The original replica count is restored on
// every way out.
func (s *suite) offTheDataPath(ctx context.Context, runs []*backendRun) {
	var usable []*backendRun
	for _, b := range runs {
		if b.usable {
			usable = append(usable, b)
			continue
		}
		b.skip(checkScope, "not run: no workload uses the resource")
	}
	if len(usable) == 0 {
		s.report.skip(installation, "", checkControllerDown, "not run: no backend is in use")
		return
	}

	var replicas int32
	var downAt time.Time
	restored := false
	restore := func() bool {
		if restored || downAt.IsZero() {
			return true
		}
		// The run may be cancelled; this must not be.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
		restored = s.report.do(ctx, installation, "", checkControllerBack, func(ctx context.Context) (string, error) {
			return s.scaleUp(ctx, replicas, downAt)
		})
		return restored
	}
	defer restore()

	down := s.report.do(ctx, installation, "", checkControllerDown, func(ctx context.Context) (string, error) {
		// Everything that can fail without touching the controller
		// comes first.
		if err := s.eachErr(usable, func(b *backendRun) error { return b.prepareDown(ctx) }); err != nil {
			return "", err
		}
		if err := s.quiet(ctx); err != nil {
			return "", fmt.Errorf("refused: %w", err)
		}
		scale, err := s.logs.AppsV1().Deployments(s.namespace).GetScale(ctx, s.deployment, metav1.GetOptions{})
		if err != nil {
			return "", err
		}
		replicas = scale.Spec.Replicas
		if replicas < 1 {
			return "", fmt.Errorf("the Deployment is scaled to %d already", replicas)
		}
		s.logf("scaling %s/%s from %d to 0. If this process is killed, restore it with: kubectl -n %s scale deployment/%s --replicas=%d",
			s.namespace, s.deployment, replicas, s.namespace, s.deployment, replicas)
		// Set before the update: an update that reports an error may
		// have been done.
		downAt = time.Now()
		if err := s.setReplicas(ctx, 0); err != nil {
			return "", err
		}
		if err := s.waitNoPods(ctx); err != nil {
			return "", err
		}
		return fmt.Sprintf("was %d, no pod is left; no other Buckety or BucketyAccess was pending", replicas), nil
	})
	if !down {
		for _, b := range usable {
			b.skip(checkScope, "not run: the controller was not scaled to zero")
		}
		return
	}
	s.hook(ctx, "controller-down", nil)
	s.each(usable, func(b *backendRun) { b.whileDown(ctx) })

	// The claims are about a controller that is down all along: a
	// GitOps tool or an autoscaler may have started it again.
	s.report.do(ctx, installation, "", "stayed down", func(ctx context.Context) (string, error) {
		pods, err := s.controllerPods(ctx)
		if err != nil {
			return "", err
		}
		if len(pods) > 0 {
			return "", fmt.Errorf("%s runs: something else scaled the Deployment up during the test, so the checks above did not test a controller that is down", pods[0].Name)
		}
		return "no controller pod at the end of the checks above", nil
	})
	if !restore() {
		for _, b := range usable {
			b.skip(checkScopeUp, "not run: the controller did not come back")
		}
		return
	}
	s.hook(ctx, "controller-up", nil)
	s.each(usable, func(b *backendRun) { b.afterUp(ctx) })
}

// prepareDown waits for the running workload to work steadily (a
// credential may reach a backend's replicas one by one), and takes the
// digests of the Secrets.
func (b *backendRun) prepareDown(ctx context.Context) error {
	var seen steps
	err := poll(ctx, b.s.timeout, func() (bool, error) {
		var err error
		seen, err = b.running(ctx, loopPod)
		return seen.streak >= loopRounds, err
	})
	if err != nil {
		if seen.lastFailed != "" {
			err = fmt.Errorf("%w; its last failure: %s", err, seen.lastFailed)
		}
		return fmt.Errorf("backend %s: the running workload, before the controller is scaled down: %w", b.Name, err)
	}
	b.digests = map[string]string{}
	for name := range b.accesses() {
		if name == accessRevoked {
			continue
		}
		if b.digests[name], err = b.digest(ctx, name); err != nil {
			return fmt.Errorf("backend %s: %w", b.Name, err)
		}
	}
	return nil
}

// quiet refuses when the controller has work: scaling it down would
// then keep others waiting for it.
func (s *suite) quiet(ctx context.Context) error {
	var bucketies bucketyv1.BucketyList
	var accesses bucketyv1.BucketyAccessList
	if err := errors.Join(s.c.List(ctx, &bucketies), s.c.List(ctx, &accesses)); err != nil {
		return err
	}
	var pending []string
	look := func(o client.Object) {
		if strings.HasPrefix(o.GetNamespace(), s.namespacePrefix()) {
			return
		}
		if ok, why := settled(o); !ok {
			pending = append(pending, fmt.Sprintf("%s %s/%s: %s", kindOf(o), o.GetNamespace(), o.GetName(), why))
		}
	}
	for i := range bucketies.Items {
		look(&bucketies.Items[i])
	}
	for i := range accesses.Items {
		look(&accesses.Items[i])
	}
	if len(pending) == 0 {
		return nil
	}
	n := len(pending)
	if n > 5 {
		pending = append(pending[:5], "...")
	}
	return fmt.Errorf("the controller has work with %d others:\n%s", n, strings.Join(pending, "\n"))
}

func (s *suite) setReplicas(ctx context.Context, n int32) error {
	_, err := s.logs.AppsV1().Deployments(s.namespace).UpdateScale(ctx, s.deployment, &autoscalingv1.Scale{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: s.deployment},
		Spec:       autoscalingv1.ScaleSpec{Replicas: n},
	}, metav1.UpdateOptions{})
	return err
}

func (s *suite) controllerPods(ctx context.Context) ([]corev1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(s.installed.deployment.Spec.Selector)
	if err != nil {
		return nil, err
	}
	var l corev1.PodList
	err = s.c.List(ctx, &l, client.InNamespace(s.namespace), client.MatchingLabelsSelector{Selector: selector})
	return l.Items, err
}

func (s *suite) waitNoPods(ctx context.Context) error {
	err := poll(ctx, s.timeout, func() (bool, error) {
		pods, err := s.controllerPods(ctx)
		return err == nil && len(pods) == 0, err
	})
	if err != nil {
		return fmt.Errorf("wait for the controller's pods to end: %w", err)
	}
	return nil
}

// scaleUp restores the replica count, trying for as long as ctx lets
// it, and waits for the controller to be available.
func (s *suite) scaleUp(ctx context.Context, replicas int32, downAt time.Time) (string, error) {
	manual := fmt.Sprintf("restore it with: kubectl -n %s scale deployment/%s --replicas=%d", s.namespace, s.deployment, replicas)
	for {
		err := s.setReplicas(ctx, replicas)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("THE CONTROLLER IS STILL SCALED TO ZERO, %s: %w", manual, err)
		case <-time.After(2 * time.Second):
		}
	}
	err := poll(ctx, s.timeout, func() (bool, error) {
		d, err := s.logs.AppsV1().Deployments(s.namespace).Get(ctx, s.deployment, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return available(d) == nil, nil
	})
	seconds := round(time.Since(downAt))
	s.report.setDownSeconds(seconds)
	if err != nil {
		return "", fmt.Errorf("the Deployment is scaled to %d again, but is not available: %w", replicas, err)
	}
	return fmt.Sprintf("%d replicas, available; it was down for %.0fs", replicas, seconds), nil
}

// whileDown runs the checks that must hold without a controller.
func (b *backendRun) whileDown(ctx context.Context) {
	baseline, baselineErr := b.running(ctx, loopPod)
	b.baseline = baseline

	var wg sync.WaitGroup
	wg.Go(func() {
		b.do(ctx, checkNewPodDown, func(ctx context.Context) (string, error) {
			return b.runOnce(ctx, "use-while-down", accessMain+secretSuffix, "use")
		})
	})
	wg.Go(func() { b.do(ctx, checkCRDown, b.applyWhileDown) })
	wg.Go(func() { b.do(ctx, checkDeleteDown, b.deleteWhileDown) })
	wg.Wait()

	// Last, so that the workload is judged over all of the above.
	b.do(ctx, checkRunningDown, func(ctx context.Context) (string, error) {
		if baselineErr != nil {
			return "", baselineErr
		}
		return b.runningWhileDown(ctx)
	})
}

func (b *backendRun) runningWhileDown(ctx context.Context) (string, error) {
	var now steps
	err := poll(ctx, 60*time.Second, func() (bool, error) {
		var err error
		if now, err = b.running(ctx, loopPod); err != nil {
			return false, err
		}
		return now.ok-b.baseline.ok >= loopRounds || now.failed > b.baseline.failed, nil
	})
	return judgeSteps(b.baseline, now, err)
}

// judgeSteps compares a running workload's rounds with those it had
// when the controller went down.
func judgeSteps(before, now steps, err error) (string, error) {
	ok, failed := now.ok-before.ok, now.failed-before.failed
	switch {
	case failed > 0:
		return "", fmt.Errorf("%d rounds failed and %d worked since the controller went down: %s", failed, ok, now.lastFailed)
	case errors.Is(err, errTimeout):
		return "", fmt.Errorf("only %d rounds since the controller went down, want %d in 60s", ok, loopRounds)
	case err != nil:
		return "", err
	case ok < loopRounds:
		return "", fmt.Errorf("only %d rounds since the controller went down, want %d", ok, loopRounds)
	}
	return fmt.Sprintf("%d rounds since the controller went down, none failed", ok), nil
}

// webhookUnanswered tells an admission webhook that nobody answers
// from a refusal by one that did.
func webhookUnanswered(err error) bool {
	return err != nil && strings.Contains(err.Error(), "failed calling webhook")
}

// applyWhileDown applies a new Buckety. What should happen depends on
// the installation: with a webhook of failurePolicy Fail the API server
// refuses the CR, without one it is stored and waits.
func (b *backendRun) applyWhileDown(ctx context.Context) (string, error) {
	policy := b.s.installed.failurePolicy
	err := b.s.c.Create(ctx, b.buckety(bucketyLaterName))
	switch {
	case webhookUnanswered(err) && (policy == "Fail" || policy == "unknown"):
		b.laterRefused = true
		var bky bucketyv1.Buckety
		if err := b.s.c.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: bucketyLaterName}, &bky); !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("the apply was refused, but the Buckety is not absent (%v)", err)
		}
		b.s.report.finding("While the controller is down the API server refuses every new or changed Buckety and BucketyAccess: the validating webhook has failurePolicy Fail. The writer must retry once the controller is back.")
		unchanged := "accepted"
		if err := b.applyUnchanged(ctx); webhookUnanswered(err) {
			unchanged = "refused too"
			b.s.report.finding("While the controller is down a server-side dry run of an UNCHANGED BucketyAccess is refused as well: a GitOps tool that applies or compares server-side fails for every set of manifests with a Buckety or BucketyAccess in it.")
		} else if err != nil {
			return "", fmt.Errorf("server-side dry run of an unchanged access: %w", err)
		}
		return "refused by the API server, as the webhook's failurePolicy Fail says; nothing was stored. Server-side dry run of an unchanged access: " + unchanged, nil
	case err != nil:
		return "", fmt.Errorf("the webhook's failurePolicy is %s, so the apply should be accepted: %w", policy, err)
	case policy == "Fail":
		return "", errors.New("the apply was accepted though the webhook's failurePolicy is Fail: something still answers the webhook")
	}
	if err := b.s.c.Create(ctx, b.access(accessLater, bucketyLaterName, b.profile.role)); err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(leftAlone):
	}
	var bky bucketyv1.Buckety
	if err := b.s.c.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: bucketyLaterName}, &bky); err != nil {
		return "", err
	}
	if len(bky.Status.Conditions) > 0 || len(bky.Finalizers) > 0 {
		return "", errors.New("something acted on the Buckety while the controller was down")
	}
	err = b.s.c.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: accessLater + secretSuffix}, &corev1.Secret{})
	if !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("the access's Secret is not absent while the controller is down (%v)", err)
	}
	return fmt.Sprintf("accepted and stored, without validation; no status and no Secret after %s", leftAlone), nil
}

// applyUnchanged applies the main access as it is, server-side and
// without storing anything.
func (b *backendRun) applyUnchanged(ctx context.Context) error {
	a := b.access(accessMain, bucketyName, b.profile.role)
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(a)
	if err != nil {
		return err
	}
	delete(m, "status")
	return b.s.c.Apply(ctx, client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: m}),
		&client.ApplyOptions{FieldManager: "buckety-acceptance", Force: new(true), DryRun: []string{metav1.DryRunAll}})
}

// deleteWhileDown deletes an access. The webhook is not asked about
// deletions; the access must stay, held by its finalizer, with its
// Secret, until the controller can revoke it.
func (b *backendRun) deleteWhileDown(ctx context.Context) (string, error) {
	if err := b.s.c.Delete(ctx, b.access(accessLeaving, bucketyName, "")); err != nil {
		return "", err
	}
	b.leavingDeleted = true
	var a bucketyv1.BucketyAccess
	if err := b.s.c.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: accessLeaving}, &a); err != nil {
		return "", fmt.Errorf("the deleted access is not held for the controller: %w", err)
	}
	if a.DeletionTimestamp.IsZero() || !slices.Contains(a.Finalizers, bucketyv1.FinalizerCleanup) {
		return "", errors.New("the deleted access has no deletion pending on the controller's finalizer")
	}
	now, err := b.digest(ctx, accessLeaving)
	if err != nil {
		return "", err
	}
	if now != b.digests[accessLeaving] {
		return "", errors.New("the deleted access's Secret changed while the controller was down")
	}
	return "accepted; the access waits for the controller, its Secret unchanged", nil
}

// afterUp runs the checks of what the controller catches up with.
func (b *backendRun) afterUp(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() { b.do(ctx, checkCRUp, b.laterReady) })
	wg.Go(func() {
		if !b.leavingDeleted {
			b.skip(checkDeleteUp, "not run: the access was not deleted")
			return
		}
		b.do(ctx, checkDeleteUp, func(ctx context.Context) (string, error) {
			if err := b.waitGone(ctx, &bucketyv1.BucketyAccess{}, accessLeaving); err != nil {
				return "", err
			}
			if err := b.waitGone(ctx, &corev1.Secret{}, accessLeaving+secretSuffix); err != nil {
				return "", err
			}
			return "the access deleted meanwhile is gone, with its Secret", nil
		})
	})
	wg.Go(func() { b.do(ctx, checkSecretsUp, b.secretsUnchanged) })
	wg.Wait()
}

func (b *backendRun) laterReady(ctx context.Context) (string, error) {
	how := "the CR applied meanwhile"
	if b.laterRefused {
		how = "the CR refused meanwhile was applied again, and"
	}
	for _, obj := range []client.Object{b.buckety(bucketyLaterName), b.access(accessLater, bucketyLaterName, b.profile.role)} {
		err := b.retryWebhook(ctx, func() error { return b.s.c.Create(ctx, obj) })
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return "", err
		}
	}
	bky := &bucketyv1.Buckety{}
	if err := b.waitReady(ctx, bucketyLaterName, bky); err != nil {
		return "", err
	}
	if err := b.waitReady(ctx, accessLater, &bucketyv1.BucketyAccess{}); err != nil {
		return "", err
	}
	if _, err := b.digest(ctx, accessLater); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s is Ready: %s, with a Secret", how, bky.Status.BackendResourceName), nil
}

// retryWebhook retries f while the webhook does not answer: the API
// server can lag the controller's readiness by a moment.
func (b *backendRun) retryWebhook(ctx context.Context, f func() error) error {
	var last error
	err := poll(ctx, 30*time.Second, func() (bool, error) {
		last = f()
		if webhookUnanswered(last) {
			return false, nil
		}
		return true, last
	})
	if errors.Is(err, errTimeout) {
		return last
	}
	return err
}

// secretsUnchanged compares the Secrets with those from before. An
// access that was Ready is looked at within one periodic re-check
// after a start, by default minutes; an update to it makes the
// controller look now.
func (b *backendRun) secretsUnchanged(ctx context.Context) (string, error) {
	names := slices.DeleteFunc(slices.Sorted(maps.Keys(b.digests)), func(n string) bool { return n == accessLeaving })
	for range 2 {
		// The controller may defer its first look at an object after a
		// start, never its second.
		for _, name := range names {
			patch := fmt.Appendf(nil, `{"metadata":{"annotations":{"buckety.yolean.se/acceptance-look":"%d"}}}`, time.Now().UnixNano())
			a := b.access(name, bucketyName, "")
			if err := b.retryWebhook(ctx, func() error {
				return b.s.c.Patch(ctx, a, client.RawPatch("application/merge-patch+json", patch))
			}); err != nil {
				return "", err
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(settle / 2):
		}
	}
	for _, name := range names {
		if err := b.waitReady(ctx, name, &bucketyv1.BucketyAccess{}); err != nil {
			return "", err
		}
		now, err := b.digest(ctx, name)
		if err != nil {
			return "", err
		}
		if now != b.digests[name] {
			return "", fmt.Errorf("Secret %s is not the one from before the controller went down", name+secretSuffix)
		}
	}
	return fmt.Sprintf("%s: same objects, same content", strings.Join(names, ", ")), nil
}
