package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
)

const (
	// labelRun, with the run's id, is on every namespace the suite
	// makes.
	labelRun = "buckety.yolean.se/acceptance-run"

	secretSuffix = "-creds"
)

// The test's objects. Access and Secret names say what they are for.
const (
	bucketyName      = "acc"
	bucketyLaterName = "later" // applied while the controller is down

	accessMain    = "main"    // what the workloads use
	accessReader  = "reader"  // role Reader, where roles are enforced
	accessRevoked = "revoked" // deleted, where that revokes a credential
	accessLeaving = "leaving" // deleted while the controller is down
	accessLater   = "later"   // applied while the controller is down

	// loopPod runs from before the controller goes down until after.
	loopPod = "loop"
	// revokedCopy holds the revoked access's credential after the
	// controller has removed the access's own Secret.
	revokedCopy = accessRevoked + "-copy"
)

// Names of the checks of one backend.
const (
	checkProvision      = "provision"
	checkSecret         = "secret"
	checkUse            = "use"
	checkReader         = "reader-cannot-write"
	checkRevoke         = "revoke"
	checkRunningDown    = "down: running workload"
	checkNewPodDown     = "down: new pod"
	checkCRDown         = "down: apply a CR"
	checkDeleteDown     = "down: delete a CR"
	checkScope          = "down and up" // stands for all of them when none ran
	checkScopeUp        = "up"
	checkCRUp           = "up: the CR is Ready"
	checkDeleteUp       = "up: the CR is gone"
	checkSecretsUp      = "up: Secrets unchanged"
	checkCleanup        = "cleanup"
	checkControllerUp   = "available"
	checkControllerDown = "scale to zero"
	checkControllerBack = "scale back up"
)

// backendRun is the test of one backend, in a namespace of its own.
type backendRun struct {
	backend
	s         *suite
	profile   *profile
	namespace string

	// usable: the Secret is there and a workload used the resource.
	usable bool
	// digests of the Secrets before the controller went down, by access.
	digests map[string]string
	// baseline of the running workload when the controller was down.
	baseline steps
	// laterRefused: the apply of the later CR was refused.
	laterRefused bool
	// leaving was deleted while the controller was down.
	leavingDeleted bool
}

func (b *backendRun) do(ctx context.Context, name string, fn func(context.Context) (string, error)) bool {
	return b.s.report.do(ctx, b.Name, b.Driver, name, fn)
}

func (b *backendRun) skip(name, reason string) { b.s.report.skip(b.Name, b.Driver, name, reason) }

func (b *backendRun) groupPrefix(access string) string { return b.namespace + "." + access }

// accesses of the first Buckety, by name.
func (b *backendRun) accesses() map[string]bucketyv1.Role {
	m := map[string]bucketyv1.Role{accessMain: b.profile.role}
	if b.profile.rolesApply && b.profile.rolesIgnored == "" {
		m[accessReader] = bucketyv1.RoleReader
	}
	if b.profile.shared == "" {
		m[accessRevoked] = b.profile.role
	}
	if b.s.scaleToZero {
		m[accessLeaving] = b.profile.role
	}
	return m
}

func (b *backendRun) buckety(name string) *bucketyv1.Buckety {
	return &bucketyv1.Buckety{
		TypeMeta:   metav1.TypeMeta{APIVersion: bucketyv1.GroupName + "/" + bucketyv1.Version, Kind: "Buckety"},
		ObjectMeta: metav1.ObjectMeta{Namespace: b.namespace, Name: name},
		Spec: bucketyv1.BucketySpec{
			Backend: b.Name, Name: b.profile.name, Parameters: b.Test.Parameters,
			RetentionPolicy: bucketyv1.RetentionDelete, Adoption: b.profile.adoption,
		},
	}
}

func (b *backendRun) access(name, buckety string, role bucketyv1.Role) *bucketyv1.BucketyAccess {
	params := maps.Clone(b.Test.AccessParameters)
	if b.Driver == "kadm" {
		if params == nil {
			params = map[string]string{}
		}
		params["consumerGroupPrefix"] = b.groupPrefix(name)
	}
	return &bucketyv1.BucketyAccess{
		TypeMeta:   metav1.TypeMeta{APIVersion: bucketyv1.GroupName + "/" + bucketyv1.Version, Kind: "BucketyAccess"},
		ObjectMeta: metav1.ObjectMeta{Namespace: b.namespace, Name: name},
		Spec: bucketyv1.BucketyAccessSpec{
			BucketyRef: bucketyv1.BucketyRef{Name: buckety}, CredentialsSecretName: name + secretSuffix,
			Role: role, Parameters: params,
		},
	}
}

// whileUp runs the checks that need the controller, or leave it out of
// the question. The part of the revoke check that waits for the
// backend to refuse the credential goes on after whileUp returns, in
// b.s.late.
func (b *backendRun) whileUp(ctx context.Context) {
	names := []string{checkSecret, checkUse, checkReader, checkRevoke}
	if !b.do(ctx, checkProvision, b.provision) {
		for _, n := range names {
			b.skip(n, "not run: provision failed")
		}
		return
	}
	b.s.hook(ctx, "provisioned", b)
	if !b.do(ctx, checkSecret, b.checkSecrets) {
		for _, n := range names[1:] {
			b.skip(n, "not run: the Secret is not complete")
		}
		return
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		if b.profile.useSkip != "" {
			b.skip(checkUse, b.profile.useSkip)
			return
		}
		if b.s.scaleToZero {
			// Started here so that it runs for a while before the
			// controller goes down; an error shows in checkRunningDown.
			_ = b.s.c.Create(ctx, b.pod(loopPod, accessMain+secretSuffix, "loop"))
		}
		b.usable = b.do(ctx, checkUse, func(ctx context.Context) (string, error) {
			return b.runOnce(ctx, "use", accessMain+secretSuffix, "use")
		})
		switch {
		case !b.profile.rolesApply:
		case b.profile.rolesIgnored != "":
			b.skip(checkReader, b.profile.rolesIgnored)
		case !b.usable:
			b.skip(checkReader, "not run: "+checkUse+" failed, so there is nothing to read")
		default:
			b.do(ctx, checkReader, func(ctx context.Context) (string, error) {
				return b.runOnce(ctx, "reader", accessReader+secretSuffix, "reader")
			})
		}
	})
	if b.profile.shared != "" {
		b.skip(checkRevoke, "nothing to revoke: "+b.profile.shared)
	} else {
		deleted := make(chan struct{})
		b.s.late.Go(func() {
			done := sync.OnceFunc(func() { close(deleted) })
			defer done()
			b.do(ctx, checkRevoke, func(ctx context.Context) (string, error) { return b.revoke(ctx, done) })
		})
		<-deleted
	}
	wg.Wait()
}

func (b *backendRun) provision(ctx context.Context) (string, error) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: b.namespace, Labels: map[string]string{labelRun: b.s.run}}}
	if p := b.AllowedNamePrefixes; p != nil && len(*p) == 0 {
		// The backend allows only names that the Namespace lists.
		prefix, _, _ := strings.Cut(strings.ReplaceAll(b.profile.name, "${namespace}", b.namespace), "${")
		ns.Annotations = map[string]string{bucketyv1.AnnotationAllowedNamePrefixes: prefix}
	}
	if err := b.s.c.Create(ctx, ns); err != nil {
		return "", err
	}
	if err := b.s.c.Create(ctx, b.buckety(bucketyName)); err != nil {
		return "", fmt.Errorf("apply the Buckety: %w", err)
	}
	for name, role := range b.accesses() {
		if err := b.s.c.Create(ctx, b.access(name, bucketyName, role)); err != nil {
			return "", fmt.Errorf("apply the BucketyAccess %s: %w", name, err)
		}
	}
	bky := &bucketyv1.Buckety{}
	if err := b.waitReady(ctx, bucketyName, bky); err != nil {
		return "", err
	}
	principal := ""
	for name := range b.accesses() {
		a := &bucketyv1.BucketyAccess{}
		if err := b.waitReady(ctx, name, a); err != nil {
			return "", err
		}
		if name == accessMain {
			principal = a.Status.Principal
		}
		// A driver that gives each access a credential of its own says
		// so on the access. The two views must agree, or the suite
		// would skip a revocation it should test.
		if a.Status.PrincipalRevocable != b.profile.revocable {
			return "", fmt.Errorf("access %s has status.principalRevocable=%t, which the suite did not expect of driver %s as configured", name, a.Status.PrincipalRevocable, b.Driver)
		}
	}
	if bky.Status.BackendResourceName == "" {
		return "", errors.New("the Buckety is Ready without status.backendResourceName")
	}
	return fmt.Sprintf("%s is Ready, principal %s", bky.Status.BackendResourceName, principal), nil
}

// waitReady waits for obj, a Buckety or BucketyAccess, to be Ready for
// its current generation.
func (b *backendRun) waitReady(ctx context.Context, name string, obj client.Object) error {
	last := "it has no Ready condition"
	err := poll(ctx, b.s.timeout, func() (bool, error) {
		if err := b.s.c.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: name}, obj); err != nil {
			return false, err
		}
		ready, why := settled(obj)
		last = why
		return ready, nil
	})
	if errors.Is(err, errTimeout) {
		return fmt.Errorf("%s %s is not Ready after %s: %s", kindOf(obj), name, b.s.timeout, last)
	}
	return err
}

// settled reports whether a Buckety or BucketyAccess is Ready for its
// current generation, with nothing for the controller to do, and why
// not.
func settled(obj client.Object) (bool, string) {
	var conditions []metav1.Condition
	var observed int64
	switch o := obj.(type) {
	case *bucketyv1.Buckety:
		conditions, observed = o.Status.Conditions, o.Status.ObservedGeneration
	case *bucketyv1.BucketyAccess:
		conditions, observed = o.Status.Conditions, o.Status.ObservedGeneration
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return false, "it is being deleted"
	}
	c := meta.FindStatusCondition(conditions, "Ready")
	if c == nil {
		return false, "it has no Ready condition: no controller has acted on it"
	}
	if c.Status != metav1.ConditionTrue {
		return false, c.Reason + ": " + c.Message
	}
	if observed != obj.GetGeneration() {
		return false, fmt.Sprintf("generation %d is not reconciled yet", obj.GetGeneration())
	}
	return true, ""
}

func kindOf(obj client.Object) string {
	if _, ok := obj.(*bucketyv1.Buckety); ok {
		return "Buckety"
	}
	return "BucketyAccess"
}

// checkSecrets checks each access Secret for the keys a workload of
// the driver reads.
func (b *backendRun) checkSecrets(ctx context.Context) (string, error) {
	var required []string
	for _, k := range b.profile.env {
		if !k.optional {
			required = append(required, k.key)
		}
	}
	for name := range b.accesses() {
		var s corev1.Secret
		if err := b.s.c.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: name + secretSuffix}, &s); err != nil {
			return "", err
		}
		for _, k := range required {
			if len(s.Data[k]) == 0 {
				return "", fmt.Errorf("Secret %s has no %s (it has %s)", s.Name, k, strings.Join(slices.Sorted(maps.Keys(s.Data)), ", "))
			}
		}
	}
	return fmt.Sprintf("%d with %s", len(b.accesses()), strings.Join(required, ", ")), nil
}

// revoke keeps a copy of an access's credential, deletes the access,
// and sees the backend refuse the copy. A pod tries the credential
// from before the deletion until it is refused, so a refusal follows
// an acceptance by the same client. crGone is called when the
// controller has done its part.
func (b *backendRun) revoke(ctx context.Context, crGone func()) (string, error) {
	var s corev1.Secret
	key := client.ObjectKey{Namespace: b.namespace, Name: accessRevoked + secretSuffix}
	if err := b.s.c.Get(ctx, key, &s); err != nil {
		return "", err
	}
	cp := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: b.namespace, Name: revokedCopy}, Type: s.Type, Data: s.Data}
	if err := b.s.c.Create(ctx, cp); err != nil {
		return "", err
	}
	const pod = "until-revoked"
	if err := b.s.c.Create(ctx, b.pod(pod, revokedCopy, pod)); err != nil {
		return "", err
	}
	err := poll(ctx, b.s.timeout, func() (bool, error) {
		var p corev1.Pod
		if err := b.s.c.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: pod}, &p); err != nil {
			return false, err
		}
		if p.Status.Phase == corev1.PodPending {
			return false, nil
		}
		log, err := b.logs(ctx, pod)
		if err != nil {
			return false, err
		}
		return strings.Contains(log, markerAccepted) || p.Status.Phase != corev1.PodRunning, nil
	})
	if err != nil {
		return "", fmt.Errorf("the credential before its revocation: %w", err)
	}
	start := time.Now()
	if err := b.s.c.Delete(ctx, b.access(accessRevoked, bucketyName, "")); err != nil {
		return "", err
	}
	if err := b.waitGone(ctx, &bucketyv1.BucketyAccess{}, accessRevoked); err != nil {
		return "", err
	}
	gone := time.Since(start)
	if err := b.waitGone(ctx, &corev1.Secret{}, key.Name); err != nil {
		return "", err
	}
	b.s.hook(ctx, "revoked", b)
	crGone()
	msg, err := b.waitDone(ctx, pod)
	if err != nil {
		return "", fmt.Errorf("the access and its Secret are gone, its credential: %w", err)
	}
	return fmt.Sprintf("access deleted in %.1fs, its credential was %s", gone.Seconds(), msg), nil
}

func (b *backendRun) waitGone(ctx context.Context, obj client.Object, name string) error {
	err := poll(ctx, b.s.timeout, func() (bool, error) {
		err := b.s.c.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: name}, obj)
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	if errors.Is(err, errTimeout) {
		what := fmt.Sprintf("%T %s", obj, name)
		return fmt.Errorf("%s is still there %s after its deletion", strings.TrimPrefix(what[strings.LastIndex(what, ".")+1:], "*"), b.s.timeout)
	}
	return err
}

// digest identifies a Secret's object and content without revealing
// the content.
func (b *backendRun) digest(ctx context.Context, access string) (string, error) {
	var s corev1.Secret
	if err := b.s.c.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: access + secretSuffix}, &s); err != nil {
		return "", err
	}
	if len(s.Data) == 0 {
		return "", fmt.Errorf("Secret %s is empty", s.Name)
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\n", s.UID)
	for _, k := range slices.Sorted(maps.Keys(s.Data)) {
		fmt.Fprintf(h, "%q=%q\n", k, s.Data[k])
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// cleanup deletes what the test made, the CRs first: their finalizers
// are what removes the topic, bucket or database, and they need the
// controller.
func (b *backendRun) cleanup(ctx context.Context) (string, error) {
	ns := &corev1.Namespace{}
	if err := b.s.c.Get(ctx, client.ObjectKey{Name: b.namespace}, ns); err != nil {
		if apierrors.IsNotFound(err) {
			return "nothing was made", nil
		}
		return "", err
	}
	in := client.InNamespace(b.namespace)
	for _, obj := range []client.Object{&corev1.Pod{}, &bucketyv1.BucketyAccess{}, &bucketyv1.Buckety{}} {
		if err := b.s.c.DeleteAllOf(ctx, obj, in); err != nil {
			return "", err
		}
	}
	left := ""
	err := poll(ctx, b.s.timeout, func() (bool, error) {
		var l []string
		var accesses bucketyv1.BucketyAccessList
		var bucketies bucketyv1.BucketyList
		if err := errors.Join(b.s.c.List(ctx, &accesses, in), b.s.c.List(ctx, &bucketies, in)); err != nil {
			return false, err
		}
		for _, a := range accesses.Items {
			l = append(l, "BucketyAccess "+a.Name)
		}
		for _, bky := range bucketies.Items {
			why := ""
			if c := meta.FindStatusCondition(bky.Status.Conditions, "Ready"); c != nil {
				why = " (" + c.Reason + ": " + c.Message + ")"
			}
			l = append(l, "Buckety "+bky.Name+why)
		}
		left = strings.Join(l, ", ")
		return len(l) == 0, nil
	})
	if errors.Is(err, errTimeout) {
		return "", fmt.Errorf("namespace %s is left, with %s: the controller has not released them in %s", b.namespace, left, b.s.timeout)
	}
	if err != nil {
		return "", err
	}
	if err := b.s.c.Delete(ctx, ns); err != nil {
		return "", err
	}
	err = poll(ctx, b.s.timeout, func() (bool, error) {
		err := b.s.c.Get(ctx, client.ObjectKey{Name: b.namespace}, ns)
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	if err != nil {
		return "", fmt.Errorf("delete namespace %s: %w", b.namespace, err)
	}
	return "the CRs and namespace " + b.namespace + " are gone", nil
}
