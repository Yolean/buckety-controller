// Package mail is the mail driver family (docs/mail.md): a Buckety on
// a mail backend is a sender identity, and a BucketyAccess gives a
// workload what it needs to send as that identity, through a subset
// of SendGrid's v3 Mail Send API. The drivers are mailbridge and
// sendgrid; both write the same Secret keys, so a workload cannot
// tell which one its cluster has.
//
// The family owns what the drivers share: the sender (the backend's
// domain, and the Buckety's resolved name as the local part), the
// Secret keys, the access rules (send-only, no parameters) and the
// empty parameter set.
package mail

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
	"github.com/Yolean/buckety-controller/pkg/snippet"
)

// The Secret keys of an access, the same for every driver of the
// family.
const (
	// KeyMailbox is the resource-type key: the sender address the
	// access may use as from.
	KeyMailbox = "mailbox"
	// KeyEndpoint is the API's base URL; the client appends
	// /v3/mail/send.
	KeyEndpoint = "endpoint"
	// KeyAPIKey is the bearer credential.
	KeyAPIKey = "apiKey"
	// KeyCA is the PEM CA of the endpoint's certificate, only when
	// it is private.
	KeyCA = "ca.crt"
)

// Sender is the part of a mail backend's config that makes a
// Buckety's sender: the domain is the cluster owner's, the local
// part is the Buckety's resolved name (spec.name, default
// metadata.name).
type Sender struct {
	// Domain is the domain every sender of the backend is at: one
	// the upstream is authenticated for (SPF, DKIM).
	Domain string `json:"domain"`
	// LocalPart, when set, constrains the local parts the backend's
	// Bucketies may resolve to, with the string constraints of the
	// keycloak driver's declared parameters.
	LocalPart *LocalPart `json:"localPart,omitempty"`
}

// LocalPart constrains resolved names, as a declared string
// parameter does (docs/keycloak.md, Declared parameters).
type LocalPart struct {
	Enum      []string `json:"enum,omitempty"`
	Pattern   string   `json:"pattern,omitempty"`
	MinLength *int     `json:"minLength,omitempty"`
	MaxLength *int     `json:"maxLength,omitempty"`

	decl snippet.Declarations
}

// localPartKey names the declaration that holds LocalPart's
// constraints inside a snippet.Declarations.
const localPartKey = "localPart"

// domainRE is a lowercase DNS name with at least two labels.
var domainRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+$`)

// localPartRE is the local part the family gives out: lowercase
// dot-atom text from the characters a Kubernetes name and a mail
// address both take, plus '_' and '+', without leading, trailing or
// doubled dots.
var localPartRE = regexp.MustCompile(`^[a-z0-9_+-]+(\.[a-z0-9_+-]+)*$`)

// maxLocalPart is RFC 5321's limit on a local part.
const maxLocalPart = 64

// Validate checks the sender config and compiles LocalPart.
func (s *Sender) Validate() error {
	if s.Domain == "" {
		return fmt.Errorf("missing required field %q", "domain")
	}
	if len(s.Domain) > 253 || !domainRE.MatchString(s.Domain) {
		return fmt.Errorf("domain %q is not a lowercase DNS name such as example.com", s.Domain)
	}
	if s.LocalPart != nil {
		p := &snippet.Parameter{
			Type:      snippet.TypeString,
			Enum:      s.LocalPart.Enum,
			Pattern:   s.LocalPart.Pattern,
			MinLength: s.LocalPart.MinLength,
			MaxLength: s.LocalPart.MaxLength,
		}
		d := snippet.Declarations{localPartKey: p}
		if err := d.Compile(); err != nil {
			return fmt.Errorf("localPart: %w", unwrap(err))
		}
		s.LocalPart.decl = d
	}
	return nil
}

// unwrap drops the "parameters.<key>: " that snippet puts in front of
// its errors: the local part is not a parameter.
func unwrap(err error) error {
	if inner := errors.Unwrap(err); inner != nil {
		return inner
	}
	return err
}

// ValidateResourceName checks a resolved name as a local part: the
// family's syntax, RFC 5321's length, and the backend's LocalPart
// constraints.
func (s *Sender) ValidateResourceName(name string) error {
	if len(name) > maxLocalPart {
		return fmt.Errorf("the local part %q is %d characters, more than a mail address takes (%d)", name, len(name), maxLocalPart)
	}
	if !localPartRE.MatchString(name) {
		return fmt.Errorf("the local part %q must be lowercase letters, digits, '-', '_', '+' and single dots, not first or last", name)
	}
	if s.LocalPart != nil && s.LocalPart.decl != nil {
		if _, err := s.LocalPart.decl.Value(localPartKey, name); err != nil {
			return fmt.Errorf("the local part %q is not allowed by the backend's localPart: %w", name, unwrap(err))
		}
	}
	return nil
}

// Mailbox is the sender address for a resolved name.
func (s *Sender) Mailbox(name string) string { return name + "@" + s.Domain }

// ValidateParameters accepts no parameters: the sender is the
// resolved name at the backend's domain, and everything else is the
// backend's.
func ValidateParameters(params map[string]string) error {
	if len(params) == 0 {
		return nil
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return fmt.Errorf("unknown parameter %s: the mail drivers take no parameters (the sender's local part is spec.name, its domain the backend's)", strings.Join(keys, ", "))
}

// ValidateAccess accepts roles Writer and ReadWrite, which both mean
// send, and no parameters. Mail is send-only, so Reader would get a
// credential with nothing to read.
func ValidateAccess(req registry.AccessRequest) error {
	switch bucketyv1.Role(req.Role) {
	case "", bucketyv1.RoleWriter, bucketyv1.RoleReadWrite:
	default:
		return fmt.Errorf("role %q is not supported by the mail drivers: mail is send-only, so an access is Writer or ReadWrite (both send)", req.Role)
	}
	if len(req.Parameters) > 0 {
		keys := make([]string, 0, len(req.Parameters))
		for k := range req.Parameters {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return fmt.Errorf("unknown access parameter %s: the mail drivers take no access parameters", strings.Join(keys, ", "))
	}
	return nil
}

// ErrNoSelector is GrantAccess's error for an access with
// bucketySelector, which the mail drivers do not support: a
// credential sends as one sender.
var ErrNoSelector = errors.New("an access with bucketySelector is not supported by the mail drivers: a credential sends as the one sender of its Buckety")

// SecretRef names a key of a Secret. In config it is either a string,
// the name of a Secret in the controller's namespace, or an object
// with name and optional namespace and key. An empty Namespace is the
// controller's namespace; an empty Key is the field's default.
type SecretRef struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Key       string `json:"key,omitempty"`
}

// UnmarshalJSON takes a string or an object, strictly.
func (r *SecretRef) UnmarshalJSON(b []byte) error {
	var name string
	if err := json.Unmarshal(b, &name); err == nil {
		*r = SecretRef{Name: name}
		return nil
	}
	type plain SecretRef
	var p plain
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("a Secret reference is a Secret name or {namespace, name, key}: %w", err)
	}
	*r = SecretRef(p)
	return nil
}

// secretNameRE is a DNS subdomain name, which Secret names are.
var secretNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// Complete fills in the default key and checks the reference; field
// names it in errors.
func (r *SecretRef) Complete(field, defaultKey string) error {
	if r.Key == "" {
		r.Key = defaultKey
	}
	if r.Name == "" || len(r.Name) > 253 || !secretNameRE.MatchString(r.Name) {
		return fmt.Errorf("%s: %q is not a Secret name", field, r.Name)
	}
	if r.Namespace != "" && !secretNameRE.MatchString(r.Namespace) {
		return fmt.Errorf("%s: %q is not a namespace name", field, r.Namespace)
	}
	return nil
}

// String is namespace/name[key], or name[key] in the controller's
// namespace, for messages.
func (r SecretRef) String() string {
	if r.Namespace == "" {
		return fmt.Sprintf("%s[%s]", r.Name, r.Key)
	}
	return fmt.Sprintf("%s/%s[%s]", r.Namespace, r.Name, r.Key)
}
