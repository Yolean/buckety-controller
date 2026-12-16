// Package sharing decides which BucketyAccess objects a Buckety
// admits across namespaces (Buckety.spec.sharedWith), and which
// Bucketies an access refers to. The admission webhook and both
// reconcilers use it, so that they agree.
package sharing

import (
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
)

// Role is the access's role as granted: the CRD defaults an empty
// one to ReadWrite.
func Role(a *bucketyv1.BucketyAccess) bucketyv1.Role {
	if a.Spec.Role == "" {
		return bucketyv1.RoleReadWrite
	}
	return a.Spec.Role
}

// RefNamespace is the namespace of the Buckety a's bucketyRef names.
func RefNamespace(a *bucketyv1.BucketyAccess) string {
	if a.Spec.BucketyRef.Namespace != "" {
		return a.Spec.BucketyRef.Namespace
	}
	return a.Namespace
}

// Selects reports whether a is an access with bucketySelector.
func Selects(a *bucketyv1.BucketyAccess) bool {
	return a.Spec.BucketySelector != nil
}

// Refers reports whether a's bucketyRef names bky. An access with
// bucketySelector refers to no Buckety by name; Granted tells which
// it holds.
func Refers(a *bucketyv1.BucketyAccess, bky *bucketyv1.Buckety) bool {
	return !Selects(a) && a.Spec.BucketyRef.Name == bky.Name && RefNamespace(a) == bky.Namespace
}

// ImplicitOf reports whether a is bky's implicit access (from
// spec.defaultAccess): labelled so, in bky's namespace, naming bky
// and controlled by it. The label alone proves nothing, since anyone
// who can write a BucketyAccess can set it.
func ImplicitOf(a *bucketyv1.BucketyAccess, bky *bucketyv1.Buckety) bool {
	return a.Labels[bucketyv1.LabelImplicit] == "true" &&
		a.Namespace == bky.Namespace && Refers(a, bky) &&
		metav1.IsControlledBy(a, bky)
}

// ClaimsImplicit reports whether a carries the shape of an implicit
// access, as admission can see it without its Buckety's UID: the
// label, a bucketyRef in its own namespace, and a controller
// reference to a Buckety of that name.
func ClaimsImplicit(a *bucketyv1.BucketyAccess) bool {
	if a.Labels[bucketyv1.LabelImplicit] != "true" || Selects(a) || RefNamespace(a) != a.Namespace {
		return false
	}
	c := metav1.GetControllerOf(a)
	return c != nil && c.Kind == "Buckety" && c.Name == a.Spec.BucketyRef.Name &&
		strings.HasPrefix(c.APIVersion, bucketyv1.GroupName+"/")
}

// Excluded reports whether status.excluded of a lists bky.
func Excluded(a *bucketyv1.BucketyAccess, namespace, name string) bool {
	for _, e := range a.Status.Excluded {
		if e.Namespace == namespace && e.Name == name {
			return true
		}
	}
	return false
}

// Granted reports whether status.grants of a lists bky.
func Granted(a *bucketyv1.BucketyAccess, namespace, name string) bool {
	for _, g := range a.Status.Grants {
		if g.Namespace == namespace && g.Name == name {
			return true
		}
	}
	return false
}

// ValidateSharedWith checks the sharedWith entries of a Buckety:
// each has a non-empty, valid namespaceSelector and at least one
// known role. An empty selector would match every namespace, which
// a sharer must say explicitly (e.g. an Exists expression on
// kubernetes.io/metadata.name).
func ValidateSharedWith(entries []bucketyv1.SharedWith) error {
	for i, e := range entries {
		if err := validateSelector(&e.NamespaceSelector); err != nil {
			return fmt.Errorf("spec.sharedWith[%d].namespaceSelector: %w", i, err)
		}
		if len(e.Roles) == 0 {
			return fmt.Errorf("spec.sharedWith[%d].roles: at least one role is required", i)
		}
		for _, r := range e.Roles {
			switch r {
			case bucketyv1.RoleReader, bucketyv1.RoleWriter, bucketyv1.RoleReadWrite:
			default:
				return fmt.Errorf("spec.sharedWith[%d].roles: unknown role %q", i, r)
			}
		}
	}
	return nil
}

// Selector returns the label selector of an access with
// bucketySelector. It must not be empty: an empty selector would
// match every Buckety the access's namespace is shared.
func Selector(a *bucketyv1.BucketyAccess) (labels.Selector, error) {
	if a.Spec.BucketySelector == nil {
		return nil, errors.New("spec.bucketySelector is not set")
	}
	if err := validateSelector(a.Spec.BucketySelector); err != nil {
		return nil, fmt.Errorf("spec.bucketySelector: %w", err)
	}
	return metav1.LabelSelectorAsSelector(a.Spec.BucketySelector)
}

func validateSelector(s *metav1.LabelSelector) error {
	if len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0 {
		return errors.New("must not be empty")
	}
	_, err := metav1.LabelSelectorAsSelector(s)
	return err
}

// Admits reports whether bky admits an access in namespace
// accessNamespace, whose Namespace carries nsLabels, holding role.
// A Buckety admits every access in its own namespace. Otherwise an
// entry of spec.sharedWith must select the namespace and list the
// role; ReadWrite is admitted only where it is listed. A selector
// that does not parse admits nothing (admission rejects such
// entries; this only guards objects written past it).
//
// kubernetes.io/metadata.name is matched as accessNamespace whatever
// nsLabels say: the API server keeps that label equal to the name.
func Admits(bky *bucketyv1.Buckety, accessNamespace string, nsLabels map[string]string, role bucketyv1.Role) bool {
	if bky.Namespace == accessNamespace {
		return true
	}
	if role == "" {
		role = bucketyv1.RoleReadWrite
	}
	set := labels.Set{}
	for k, v := range nsLabels {
		set[k] = v
	}
	set[corev1.LabelMetadataName] = accessNamespace
	for i := range bky.Spec.SharedWith {
		e := &bky.Spec.SharedWith[i]
		if validateSelector(&e.NamespaceSelector) != nil {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(&e.NamespaceSelector)
		if err != nil || !sel.Matches(set) {
			continue
		}
		for _, r := range e.Roles {
			if r == role {
				return true
			}
		}
	}
	return false
}
