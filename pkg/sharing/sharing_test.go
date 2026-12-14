package sharing

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
