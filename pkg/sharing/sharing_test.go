package sharing

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
)

func shared(ns string, entries ...bucketyv1.SharedWith) *bucketyv1.Buckety {
	return &bucketyv1.Buckety{
		ObjectMeta: metav1.ObjectMeta{Name: "events", Namespace: ns},
		Spec:       bucketyv1.BucketySpec{Backend: "stream", SharedWith: entries},
	}
}

func byLabels(l map[string]string, roles ...bucketyv1.Role) bucketyv1.SharedWith {
	return bucketyv1.SharedWith{NamespaceSelector: metav1.LabelSelector{MatchLabels: l}, Roles: roles}
}

func TestAdmits(t *testing.T) {
	sites := byLabels(map[string]string{"tenant": "true"}, bucketyv1.RoleReader)
	idp := byLabels(map[string]string{"kubernetes.io/metadata.name": "idp"}, bucketyv1.RoleWriter)
	bky := shared("platform", sites, idp)
	for _, c := range []struct {
		name   string
		ns     string
		labels map[string]string
		role   bucketyv1.Role
		want   bool
	}{
		{"own namespace needs no entry", "platform", nil, bucketyv1.RoleReadWrite, true},
		{"selected by label, listed role", "site-a", map[string]string{"tenant": "true"}, bucketyv1.RoleReader, true},
		{"selected by label, other role", "site-a", map[string]string{"tenant": "true"}, bucketyv1.RoleWriter, false},
		{"not selected", "site-b", map[string]string{"tenant": "false"}, bucketyv1.RoleReader, false},
		{"empty role is ReadWrite, not listed", "site-a", map[string]string{"tenant": "true"}, "", false},
		// The API server sets kubernetes.io/metadata.name; a Namespace
		// read without it, or with another value, is still its name.
		{"by name, label missing", "idp", nil, bucketyv1.RoleWriter, true},
		{"by name, label spoofed", "other", map[string]string{"kubernetes.io/metadata.name": "idp"}, bucketyv1.RoleWriter, false},
	} {
		if got := Admits(bky, c.ns, c.labels, c.role); got != c.want {
			t.Errorf("%s: Admits = %v, want %v", c.name, got, c.want)
		}
	}

	// ReadWrite is admitted only where listed, not from Reader and
	// Writer together.
	both := shared("platform", byLabels(map[string]string{"tenant": "true"}, bucketyv1.RoleReader, bucketyv1.RoleWriter))
	if Admits(both, "site-a", map[string]string{"tenant": "true"}, bucketyv1.RoleReadWrite) {
		t.Error("ReadWrite admitted by Reader and Writer")
	}

	// An empty selector (written past admission) admits nothing.
	empty := shared("platform", bucketyv1.SharedWith{Roles: []bucketyv1.Role{bucketyv1.RoleReader}})
	if Admits(empty, "site-a", map[string]string{"tenant": "true"}, bucketyv1.RoleReader) {
		t.Error("an empty namespaceSelector admitted an access")
	}
}

func TestValidateSharedWith(t *testing.T) {
	ok := []bucketyv1.SharedWith{
		byLabels(map[string]string{"tenant": "true"}, bucketyv1.RoleReader),
		{NamespaceSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpExists}}}, Roles: []bucketyv1.Role{bucketyv1.RoleReader}},
	}
	if err := ValidateSharedWith(ok); err != nil {
		t.Errorf("valid entries: %v", err)
	}
	for name, c := range map[string]struct {
		entry bucketyv1.SharedWith
		want  string
	}{
		"empty selector": {bucketyv1.SharedWith{Roles: []bucketyv1.Role{bucketyv1.RoleReader}}, "must not be empty"},
		"no roles":       {byLabels(map[string]string{"a": "b"}), "at least one role"},
		"unknown role":   {byLabels(map[string]string{"a": "b"}, "Admin"), `unknown role "Admin"`},
		"bad operator": {bucketyv1.SharedWith{
			NamespaceSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Near"}}},
			Roles:             []bucketyv1.Role{bucketyv1.RoleReader},
		}, "namespaceSelector"},
	} {
		err := ValidateSharedWith([]bucketyv1.SharedWith{ok[0], c.entry})
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "sharedWith[1]") {
			t.Errorf("%s: %v, want an error on sharedWith[1] with %q", name, err, c.want)
		}
	}
}

func TestRefersAndSelector(t *testing.T) {
	bky := shared("platform")
	same := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "platform"},
		Spec:       bucketyv1.BucketyAccessSpec{BucketyRef: bucketyv1.BucketyRef{Name: "events"}},
	}
	cross := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "site-a"},
		Spec:       bucketyv1.BucketyAccessSpec{BucketyRef: bucketyv1.BucketyRef{Name: "events", Namespace: "platform"}},
	}
	// Same name, but in its own namespace.
	local := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "site-a"},
		Spec:       bucketyv1.BucketyAccessSpec{BucketyRef: bucketyv1.BucketyRef{Name: "events"}},
	}
	sel := &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "platform"},
		Spec:       bucketyv1.BucketyAccessSpec{BucketySelector: &metav1.LabelSelector{MatchLabels: map[string]string{"x": "y"}}},
		Status:     bucketyv1.BucketyAccessStatus{Grants: []bucketyv1.Grant{{Namespace: "platform", Name: "events", Resource: "r"}}},
	}
	if !Refers(same, bky) || !Refers(cross, bky) || Refers(local, bky) || Refers(sel, bky) {
		t.Errorf("Refers: same %v cross %v local %v selector %v", Refers(same, bky), Refers(cross, bky), Refers(local, bky), Refers(sel, bky))
	}
	if !Granted(sel, "platform", "events") || Granted(sel, "site-a", "events") {
		t.Error("Granted")
	}
	if s, err := Selector(sel); err != nil || s.String() != "x=y" {
		t.Errorf("Selector: %v %v", s, err)
	}
	sel.Spec.BucketySelector = &metav1.LabelSelector{}
	if _, err := Selector(sel); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Errorf("empty selector: %v", err)
	}
	if _, err := Selector(same); err == nil {
		t.Error("Selector of a bucketyRef access")
	}
}

func controllerRef(apiVersion, kind, name, uid string, controller bool) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: apiVersion, Kind: kind, Name: name, UID: types.UID(uid), Controller: ptr.To(controller)}
}

// implicitAccess has the shape of the access the Buckety controller
// writes for defaultAccess of platform/events.
func implicitAccess() *bucketyv1.BucketyAccess {
	return &bucketyv1.BucketyAccess{
		ObjectMeta: metav1.ObjectMeta{
			Name: "events", Namespace: "platform",
			Labels:          map[string]string{bucketyv1.LabelImplicit: "true"},
			OwnerReferences: []metav1.OwnerReference{controllerRef(bucketyv1.GroupVersion.String(), "Buckety", "events", "uid-b", true)},
		},
		Spec: bucketyv1.BucketyAccessSpec{BucketyRef: bucketyv1.BucketyRef{Name: "events"}},
	}
}

func TestClaimsImplicit(t *testing.T) {
	cases := map[string]struct {
		edit func(*bucketyv1.BucketyAccess)
		want bool
	}{
		"as the controller writes it": {func(*bucketyv1.BucketyAccess) {}, true},
		"explicit own namespace":      {func(a *bucketyv1.BucketyAccess) { a.Spec.BucketyRef.Namespace = "platform" }, true},
		"no label":                    {func(a *bucketyv1.BucketyAccess) { a.Labels = nil }, false},
		"label not true":              {func(a *bucketyv1.BucketyAccess) { a.Labels[bucketyv1.LabelImplicit] = "yes" }, false},
		"no owner":                    {func(a *bucketyv1.BucketyAccess) { a.OwnerReferences = nil }, false},
		"owner not controller": {func(a *bucketyv1.BucketyAccess) {
			a.OwnerReferences[0].Controller = ptr.To(false)
		}, false},
		"owner controller unset": {func(a *bucketyv1.BucketyAccess) { a.OwnerReferences[0].Controller = nil }, false},
		"wrong kind": {func(a *bucketyv1.BucketyAccess) {
			a.OwnerReferences[0].Kind = "BucketyAccess"
		}, false},
		"wrong api group": {func(a *bucketyv1.BucketyAccess) {
			a.OwnerReferences[0].APIVersion = "example.com/v1alpha1"
		}, false},
		"group as a prefix of another": {func(a *bucketyv1.BucketyAccess) {
			a.OwnerReferences[0].APIVersion = bucketyv1.GroupName + ".example.com/v1alpha1"
		}, false},
		"owner names another Buckety": {func(a *bucketyv1.BucketyAccess) { a.OwnerReferences[0].Name = "other" }, false},
		"ref into another namespace":  {func(a *bucketyv1.BucketyAccess) { a.Spec.BucketyRef.Namespace = "site-a" }, false},
		"in another namespace": {func(a *bucketyv1.BucketyAccess) {
			a.Namespace = "site-a"
			a.Spec.BucketyRef.Namespace = "platform"
		}, false},
		"selector access": {func(a *bucketyv1.BucketyAccess) {
			a.Spec.BucketyRef = bucketyv1.BucketyRef{}
			a.Spec.BucketySelector = &metav1.LabelSelector{MatchLabels: map[string]string{"x": "y"}}
			a.Spec.Backend = "stream"
		}, false},
		"selector access with a ref name": {func(a *bucketyv1.BucketyAccess) {
			a.Spec.BucketySelector = &metav1.LabelSelector{MatchLabels: map[string]string{"x": "y"}}
		}, false},
	}
	for name, c := range cases {
		a := implicitAccess()
		c.edit(a)
		if got := ClaimsImplicit(a); got != c.want {
			t.Errorf("%s: ClaimsImplicit %v, want %v", name, got, c.want)
		}
	}
}

func TestImplicitOf(t *testing.T) {
	bky := shared("platform")
	bky.UID = "uid-b"
	cases := map[string]struct {
		edit func(*bucketyv1.BucketyAccess)
		want bool
	}{
		"owned by the Buckety": {func(*bucketyv1.BucketyAccess) {}, true},
		"no label":             {func(a *bucketyv1.BucketyAccess) { a.Labels = nil }, false},
		"label only":           {func(a *bucketyv1.BucketyAccess) { a.OwnerReferences = nil }, false},
		"owner not controller": {func(a *bucketyv1.BucketyAccess) {
			a.OwnerReferences[0].Controller = ptr.To(false)
		}, false},
		// A Buckety deleted and created again under the same name.
		"owned by an earlier Buckety": {func(a *bucketyv1.BucketyAccess) { a.OwnerReferences[0].UID = "uid-old" }, false},
		"in another namespace": {func(a *bucketyv1.BucketyAccess) {
			a.Namespace = "site-a"
			a.Spec.BucketyRef.Namespace = "platform"
		}, false},
		"names another Buckety": {func(a *bucketyv1.BucketyAccess) { a.Spec.BucketyRef.Name = "other" }, false},
		"selector access": {func(a *bucketyv1.BucketyAccess) {
			a.Spec.BucketyRef = bucketyv1.BucketyRef{}
			a.Spec.BucketySelector = &metav1.LabelSelector{MatchLabels: map[string]string{"x": "y"}}
		}, false},
	}
	for name, c := range cases {
		a := implicitAccess()
		c.edit(a)
		if got := ImplicitOf(a, bky); got != c.want {
			t.Errorf("%s: ImplicitOf %v, want %v", name, got, c.want)
		}
	}
}

func TestExcluded(t *testing.T) {
	a := &bucketyv1.BucketyAccess{Status: bucketyv1.BucketyAccessStatus{
		Grants:   []bucketyv1.Grant{{Namespace: "site-a", Name: "granted", Resource: "r"}},
		Excluded: []bucketyv1.Exclusion{{Namespace: "site-b", Name: "events", Reason: "NotShared"}},
	}}
	for _, c := range []struct {
		namespace, name string
		want            bool
	}{
		{"site-b", "events", true},
		{"site-a", "events", false},
		{"site-b", "other", false},
		{"site-a", "granted", false},
	} {
		if got := Excluded(a, c.namespace, c.name); got != c.want {
			t.Errorf("Excluded(%s/%s) %v, want %v", c.namespace, c.name, got, c.want)
		}
	}
	if Excluded(&bucketyv1.BucketyAccess{}, "site-b", "events") {
		t.Error("Excluded with an empty status")
	}
}
