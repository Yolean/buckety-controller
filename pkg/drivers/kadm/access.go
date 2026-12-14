package kadm

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/Yolean/buckety-controller/pkg/drivers/password"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// Per-access credentials. With securityProtocol set, each
// BucketyAccess gets a SCRAM-SHA-512 user named
// <namespace>.<accessName>, whose principal User:<namespace>.<name>
// holds ALLOW ACLs by role and nothing else:
//
//	Reader     topic READ, DESCRIBE, DESCRIBE_CONFIGS; groups prefixed consumerGroupPrefix READ
//	Writer     topic WRITE, DESCRIBE, DESCRIBE_CONFIGS; groups prefixed consumerGroupPrefix READ, if set
//	ReadWrite  topic READ, WRITE, DESCRIBE, DESCRIBE_CONFIGS; groups prefixed consumerGroupPrefix READ
//
// The topic ACLs are literal on the Buckety's topic, or with
// bucketySelector on each granted topic. A Writer's
// group grant is optional: producers that coordinate through group
// membership (leader election, work assignment) need it, and without
// topic READ it cannot consume or commit offsets for the topic. A namespace
// name is a DNS label, without dots, so the first dot of a username
// separates the namespace and no two namespaces can name the same
// user.
const (
	// scramIterations is above Kafka's minimum of 4096 for
	// SCRAM-SHA-512. The password is random, so the count protects
	// little; it is what the stored verifier costs to test.
	scramIterations = 8192
	mechanism       = "SCRAM-SHA-512"
	// v01Principal is what GrantAccess reports without per-access
	// credentials: every access shares the controller's connection
	// details, so there is nothing to revoke.
	v01Principal = "kadm-root"
	// paramConsumerGroupPrefix is the one BucketyAccess parameter.
	paramConsumerGroupPrefix = "consumerGroupPrefix"
)

// Roles, as BucketyAccess.spec.role spells them.
const (
	roleReader    = "Reader"
	roleWriter    = "Writer"
	roleReadWrite = "ReadWrite"
)

var (
	// userRE is <namespace>.<accessName>: a DNS label, a dot, and a
	// DNS subdomain. RevokeAccess refuses anything else, so a
	// principal read back from status can never name the
	// controller's own account or another tool's.
	userRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?\.[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	// groupPrefixRE is Kafka's legal topic charset, which every group
	// id the clients use stays within.
	groupPrefixRE = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
)

// scoped reports whether accesses get their own credentials.
func (d *Driver) scoped() bool { return d.cfg != nil && d.cfg.SecurityProtocol != "" }

// NamePrefixesRequired (registry.NamePrefixesRequired): per-access
// ACLs are scoped to a topic name, and spec.name is a template, so
// without allowedNamePrefixes one namespace could name, and with
// adoption claim, another's topic and grant itself access to it.
func (d *Driver) NamePrefixesRequired() string {
	if !d.scoped() {
		return ""
	}
	return "kadm with securityProtocol isolates namespaces only when each is confined to its own topic names"
}

// SupportsSelector (registry.SupportsSelector): one principal holds
// literal ACLs on any number of topics, so an access with
// bucketySelector is one user with the role's ACLs on each topic it
// is granted. Without securityProtocol such an access gets the
// shared connection details like any other.
func (d *Driver) SupportsSelector() bool { return true }

// RestoresFromSecret: GrantAccess recreates a revoked user with the
// password of the access's Secret.
func (d *Driver) RestoresFromSecret() bool { return true }

// GrantAccess returns the Secret payload for a BucketyAccess.
//
// Without securityProtocol: bootstrap and topic, the same for every
// access and role, Scoped=false.
//
// With securityProtocol: the access's SCRAM credential and ACLs are
// created or corrected, and the Secret carries bootstrap, topic,
// username, password, mechanism, securityProtocol and, with SASL_SSL
// and a caSecret, ca.crt. The password is the one in the existing
// Secret when there is one, so reconciles and controller restarts
// never change a running client's credential; a password written
// into the Secret is applied to the broker, and deleting the Secret
// rotates it.
//
// For an access with bucketySelector (req.BySelector) the ACLs cover
// every topic in req.BucketyNames, possibly none, and the Secret has
// no topic key.
func (d *Driver) GrantAccess(ctx context.Context, req registry.GrantRequest) (registry.GrantResult, error) {
	topics := []string{req.BucketyName}
	if req.BySelector {
		topics = req.BucketyNames
	}
	if !d.scoped() {
		data := map[string][]byte{"bootstrap": []byte(d.Bootstrap())}
		if !req.BySelector {
			data["topic"] = []byte(req.BucketyName)
		}
		return registry.GrantResult{
			SecretData: data,
			Principal:  v01Principal,
			Scoped:     false,
		}, nil
	}
	if err := d.ValidateAccess(registry.AccessRequest{
		Namespace: req.AccessNamespace, Name: req.AccessName, Role: req.Role, Parameters: req.Parameters,
	}); err != nil {
		return registry.GrantResult{}, fmt.Errorf("kadm: %w", err)
	}
	for _, t := range topics {
		if err := d.ValidateResourceName(t); err != nil {
			return registry.GrantResult{}, fmt.Errorf("kadm: %w", err)
		}
	}
	user, err := userName(req.AccessNamespace, req.AccessName)
	if err != nil {
		return registry.GrantResult{}, err
	}
	if d.isAdmin(user) {
		return registry.GrantResult{}, fmt.Errorf("kadm: access %s/%s would be the controller's own user %q", req.AccessNamespace, req.AccessName, user)
	}
	principal := "User:" + user
	want := wantTopicsACLs(topics, req.Role, req.Parameters[paramConsumerGroupPrefix])

	var ca []byte
	if d.cfg.SecurityProtocol == protocolSASLSSL && d.cfg.CASecret != nil {
		b, err := d.ca(ctx)
		if err != nil {
			return registry.GrantResult{}, err
		}
		ca = b.pem
	}

	pw, minted := string(req.ExistingSecretData["password"]), false
	if pw == "" {
		if pw, err = password.Generate(); err != nil {
			return registry.GrantResult{}, fmt.Errorf("kadm: %w", err)
		}
		minted = true
	} else if err := password.Validate(pw); err != nil {
		return registry.GrantResult{}, fmt.Errorf("kadm: the access Secret's password: %w", err)
	}
	if err := d.ensureCredential(ctx, user, pw, minted); err != nil {
		return registry.GrantResult{}, err
	}
	align := d.alignACLs
	if d.aclAligner != nil {
		align = d.aclAligner
	}
	if err := align(ctx, principal, want); err != nil {
		if minted {
			// The password exists only in this process: no Secret
			// will carry it, and an access deleted before its first
			// successful grant has no principal in status to revoke.
			// The next pass mints again. Its own context: the grant's
			// may be what failed.
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if derr := d.deleteCredential(cctx, user); derr != nil {
				logr.FromContextOrDiscard(ctx).Error(derr, "kadm: delete the credential minted for a failed grant", "user", user)
			}
		}
		return registry.GrantResult{}, err
	}

	data := map[string][]byte{
		"bootstrap":        []byte(d.Bootstrap()),
		"username":         []byte(user),
		"password":         []byte(pw),
		"mechanism":        []byte(mechanism),
		"securityProtocol": []byte(d.cfg.SecurityProtocol),
	}
	if !req.BySelector {
		data["topic"] = []byte(req.BucketyName)
	}
	if ca != nil {
		data["ca.crt"] = ca
	}
	return registry.GrantResult{
		SecretData: data,
		Principal:  principal,
		Scoped:     true,
		Revocable:  true,
		Minted:     minted,
	}, nil
}

// RevokeAccess deletes the principal's ACLs and its SCRAM
// credential. Idempotent. The v0.1 shared principal and an empty
// one (never granted) have nothing to revoke. Connections already
// authenticated lose their grants at once and are closed at their
// next re-authentication (the broker's connections.max.reauth.ms).
func (d *Driver) RevokeAccess(ctx context.Context, principal string) error {
	if principal == "" || principal == v01Principal {
		return nil
	}
	user, ok := strings.CutPrefix(principal, "User:")
	if !ok || !userRE.MatchString(user) || d.isAdmin(user) {
		return fmt.Errorf("kadm: refusing to revoke principal %q: the driver mints only User:<namespace>.<accessName>", principal)
	}
	if err := d.revokeACLs(ctx, principal); err != nil {
		return err
	}
	if err := d.deleteCredential(ctx, user); err != nil {
		return err
	}
	logr.FromContextOrDiscard(ctx).Info("kadm: credential and ACLs revoked", "principal", principal)
	return nil
}

// deleteCredential deletes user's SCRAM-SHA-512 credential, if any.
func (d *Driver) deleteCredential(ctx context.Context, user string) error {
	resp, err := d.aclient.AlterUserSCRAMs(ctx, []kadm.DeleteSCRAM{{User: user, Mechanism: kadm.ScramSha512}}, nil)
	if err != nil {
		return fmt.Errorf("kadm: delete SCRAM credential of %q: %w", user, err)
	}
	if r, ok := resp[user]; ok && r.Err != nil && !errors.Is(r.Err, kerr.ResourceNotFound) {
		return fmt.Errorf("kadm: delete SCRAM credential of %q: %w", user, withMessage(r.Err, r.ErrMessage))
	}
	d.credentials.forget(user)
	return nil
}

// ValidateAccessParameters accepts consumerGroupPrefix, the
// consumer group ids the access may use, as a prefix. The rules
// that depend on the access's namespace and role are in
// ValidateAccess.
func (d *Driver) ValidateAccessParameters(params map[string]string) error {
	for k, v := range params {
		switch k {
		case paramConsumerGroupPrefix:
			if v == "" || len(v) > 249 || !groupPrefixRE.MatchString(v) {
				return fmt.Errorf("parameters.%s %q must be 1-249 characters of [a-zA-Z0-9._-]", k, v)
			}
		default:
			keys := make([]string, 0, len(params))
			for k := range params {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return fmt.Errorf("unknown BucketyAccess parameter %q (kadm v0.2 accepts: %s); got: %s", k, paramConsumerGroupPrefix, strings.Join(keys, ", "))
		}
	}
	return nil
}

// ValidateAccess checks a BucketyAccess (registry.ValidateAccess):
// its parameters, and a consumerGroupPrefix bound to the access's
// namespace. The prefix must start with "<namespace>.": a group's
// members need only READ on it to join, so a free prefix would let
// one namespace join another's groups and take partitions from it.
// A namespace name has no dots, so "a." does not reach the groups of
// a namespace "a-b". With per-access credentials (securityProtocol
// set) Reader and ReadWrite need a prefix, since a consumer group
// outside every grant is refused; for Writer it is optional.
func (d *Driver) ValidateAccess(req registry.AccessRequest) error {
	if err := d.ValidateAccessParameters(req.Parameters); err != nil {
		return err
	}
	prefix, has := req.Parameters[paramConsumerGroupPrefix]
	role := req.Role
	if role == "" {
		role = roleReadWrite
	}
	switch role {
	case roleReader, roleReadWrite, roleWriter:
	default:
		return fmt.Errorf("unknown role %q", req.Role)
	}
	example := req.Namespace + "." + req.Name
	switch {
	case has && !strings.HasPrefix(prefix, req.Namespace+"."):
		return fmt.Errorf("parameters.%s %q must start with the access's namespace and a dot, e.g. %q", paramConsumerGroupPrefix, prefix, example)
	case !has && role != roleWriter && d.scoped():
		return fmt.Errorf("parameters.%s is required for role %s: consumer groups need a grant; set it to the prefix of the client's group ids, starting with the namespace and a dot, e.g. %q", paramConsumerGroupPrefix, role, example)
	}
	return nil
}

// userName is the SCRAM username of an access.
func userName(namespace, name string) (string, error) {
	u := namespace + "." + name
	if !userRE.MatchString(u) {
		return "", fmt.Errorf("kadm: access %s/%s does not make a username of the form <namespace>.<accessName>", namespace, name)
	}
	return u, nil
}

// isAdmin reports whether user is the controller's own.
func (d *Driver) isAdmin(user string) bool {
	return d.cfg != nil && d.cfg.Admin != nil && d.cfg.Admin.Username == user
}

// ---- credentials ----

// appliedCredentials remembers, per user, a digest of the password
// this process last upserted. A pass that finds the same password
// and the credential still on the broker writes nothing; after a
// restart, or with a password changed in the Secret, the credential
// is upserted once. The broker stores only salted verifiers, so
// this memory is what tells "already applied" from "differs".
type appliedCredentials struct {
	mu      sync.Mutex
	applied map[string][32]byte
}

func (c *appliedCredentials) get(user string) ([32]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.applied[user]
	return v, ok
}

func (c *appliedCredentials) set(user string, digest [32]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.applied == nil {
		c.applied = map[string][32]byte{}
	}
	c.applied[user] = digest
}

func (c *appliedCredentials) forget(user string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.applied, user)
}

func digest(user, pw string) [32]byte {
	return sha256.Sum256([]byte(user + "\x00" + pw))
}

// ensureCredential makes the broker hold a SCRAM-SHA-512 credential
// for user with password pw. fresh says pw was generated in this
// pass, so no credential can match it yet.
func (d *Driver) ensureCredential(ctx context.Context, user, pw string, fresh bool) error {
	sum := digest(user, pw)
	if prev, ok := d.credentials.get(user); ok && prev == sum && !fresh {
		described, err := d.aclient.DescribeUserSCRAMs(ctx, user)
		if err != nil {
			return fmt.Errorf("kadm: describe SCRAM credential of %q: %w", user, err)
		}
		r, ok := described[user]
		if ok && r.Err == nil && hasSha512(r.CredInfos) {
			return nil
		}
		if ok && r.Err != nil && !errors.Is(r.Err, kerr.ResourceNotFound) {
			return fmt.Errorf("kadm: describe SCRAM credential of %q: %w", user, withMessage(r.Err, r.ErrMessage))
		}
		// Deleted out of band: upsert it again.
	}
	resp, err := d.aclient.AlterUserSCRAMs(ctx, nil, []kadm.UpsertSCRAM{{
		User:       user,
		Mechanism:  kadm.ScramSha512,
		Iterations: scramIterations,
		Password:   pw,
	}})
	if err != nil {
		return fmt.Errorf("kadm: upsert SCRAM credential of %q: %w", user, err)
	}
	if r, ok := resp[user]; ok && r.Err != nil {
		return fmt.Errorf("kadm: upsert SCRAM credential of %q: %w", user, withMessage(r.Err, r.ErrMessage))
	}
	d.credentials.set(user, sum)
	logr.FromContextOrDiscard(ctx).Info("kadm: SCRAM credential written", "user", user, "generated", fresh)
	return nil
}

func hasSha512(infos []kadm.CredInfo) bool {
	for _, i := range infos {
		if i.Mechanism == kadm.ScramSha512 {
			return true
		}
	}
	return false
}

// ---- ACLs ----

// acl is one ALLOW ACL for any host, as the driver writes them.
type acl struct {
	resource kmsg.ACLResourceType
	name     string
	pattern  kmsg.ACLResourcePatternType
	op       kmsg.ACLOperation
}

func (a acl) String() string {
	return fmt.Sprintf("%s %s:%s:%s", a.op, a.resource, a.pattern, a.name)
}

// wantACLs is the ACL set of role on topic, sorted.
func wantACLs(topic, role, groupPrefix string) []acl {
	return wantTopicsACLs([]string{topic}, role, groupPrefix)
}

// wantTopicsACLs is the ACL set of role on each of topics, with the
// group grant once, sorted. No topics leaves the group grant alone.
func wantTopicsACLs(topics []string, role, groupPrefix string) []acl {
	var ops []kmsg.ACLOperation
	switch role {
	case roleReader:
		ops = []kmsg.ACLOperation{kmsg.ACLOperationRead}
	case roleWriter:
		ops = []kmsg.ACLOperation{kmsg.ACLOperationWrite}
	default: // ReadWrite, the CRD's default
		ops = []kmsg.ACLOperation{kmsg.ACLOperationRead, kmsg.ACLOperationWrite}
	}
	ops = append(ops, kmsg.ACLOperationDescribe, kmsg.ACLOperationDescribeConfigs)
	var out []acl
	seen := map[string]bool{}
	for _, topic := range topics {
		if seen[topic] {
			continue
		}
		seen[topic] = true
		for _, op := range ops {
			out = append(out, acl{kmsg.ACLResourceTypeTopic, topic, kmsg.ACLResourcePatternTypeLiteral, op})
		}
	}
	if groupPrefix != "" {
		out = append(out, acl{kmsg.ACLResourceTypeGroup, groupPrefix, kmsg.ACLResourcePatternTypePrefixed, kmsg.ACLOperationRead})
	}
	sortACLs(out)
	return out
}

func sortACLs(s []acl) {
	sort.Slice(s, func(i, j int) bool { return s[i].String() < s[j].String() })
}

// alignACLs makes principal's ALLOW ACLs exactly want: missing ones
// are created and every other ALLOW naming the principal is deleted,
// whatever wrote it. DENY entries are left alone, so an operator can
// quarantine an access without the next pass undoing it, whatever
// want holds, none included (an access with bucketySelector and no
// grants).
func (d *Driver) alignACLs(ctx context.Context, principal string, want []acl) error {
	return d.applyACLs(ctx, principal, want, false)
}

// revokeACLs deletes every ACL naming principal, DENY entries too.
func (d *Driver) revokeACLs(ctx context.Context, principal string) error {
	return d.applyACLs(ctx, principal, nil, true)
}

func (d *Driver) applyACLs(ctx context.Context, principal string, want []acl, revoke bool) error {
	have, err := d.describeACLs(ctx, principal)
	if err != nil {
		return err
	}
	missing, extraACLs := planACLs(have, want, revoke)
	log := logr.FromContextOrDiscard(ctx)
	if len(missing) > 0 {
		if err := d.createACLs(ctx, principal, missing); err != nil {
			return err
		}
		log.Info("kadm: ACLs created", "principal", principal, "acls", aclStrings(missing))
	}
	if len(extraACLs) > 0 {
		if err := d.deleteACLs(ctx, principal, extraACLs); err != nil {
			return err
		}
		log.Info("kadm: ACLs deleted", "principal", principal, "acls", describedStrings(extraACLs))
	}
	return nil
}

// planACLs compares the ACLs the broker holds for a principal with
// want: which to create and which to delete. DENY entries are deleted
// only when revoke.
func planACLs(have []describedACL, want []acl, revoke bool) (missing []acl, extra []describedACL) {
	wanted := map[acl]bool{}
	for _, a := range want {
		wanted[a] = true
	}
	held := map[acl]bool{}
	for _, a := range have {
		if !revoke && a.exact && wanted[a.acl] {
			held[a.acl] = true
			continue
		}
		if !revoke && a.permission == kmsg.ACLPermissionTypeDeny {
			continue
		}
		extra = append(extra, a)
	}
	if revoke {
		return nil, extra
	}
	for _, a := range want {
		if !held[a] {
			missing = append(missing, a)
		}
	}
	return missing, extra
}

// describedACL is an ACL the broker holds for the principal. exact
// says it has the shape the driver writes (ALLOW, any host), so acl
// alone identifies it.
type describedACL struct {
	acl
	host       string
	permission kmsg.ACLPermissionType
	exact      bool
}

func (d *Driver) describeACLs(ctx context.Context, principal string) ([]describedACL, error) {
	req := kmsg.NewPtrDescribeACLsRequest()
	req.ResourceType = kmsg.ACLResourceTypeAny
	req.ResourcePatternType = kmsg.ACLResourcePatternTypeAny
	req.Principal = kmsg.StringPtr(principal)
	req.Operation = kmsg.ACLOperationAny
	req.PermissionType = kmsg.ACLPermissionTypeAny
	resp, err := req.RequestWith(ctx, d.kclient)
	if err != nil {
		return nil, fmt.Errorf("kadm: describe ACLs of %q: %w", principal, err)
	}
	if err := kerr.ErrorForCode(resp.ErrorCode); err != nil {
		return nil, fmt.Errorf("kadm: describe ACLs of %q: %w", principal, withMessage(err, deref(resp.ErrorMessage)))
	}
	var out []describedACL
	for _, r := range resp.Resources {
		for _, a := range r.ACLs {
			if a.Principal != principal {
				continue
			}
			out = append(out, describedACL{
				acl:        acl{r.ResourceType, r.ResourceName, r.ResourcePatternType, a.Operation},
				host:       a.Host,
				permission: a.PermissionType,
				exact:      a.Host == "*" && a.PermissionType == kmsg.ACLPermissionTypeAllow,
			})
		}
	}
	return out, nil
}

func (d *Driver) createACLs(ctx context.Context, principal string, acls []acl) error {
	req := kmsg.NewPtrCreateACLsRequest()
	for _, a := range acls {
		c := kmsg.NewCreateACLsRequestCreation()
		c.ResourceType = a.resource
		c.ResourceName = a.name
		c.ResourcePatternType = a.pattern
		c.Operation = a.op
		c.Principal = principal
		c.Host = "*"
		c.PermissionType = kmsg.ACLPermissionTypeAllow
		req.Creations = append(req.Creations, c)
	}
	resp, err := req.RequestWith(ctx, d.kclient)
	if err != nil {
		return fmt.Errorf("kadm: create ACLs for %q: %w", principal, err)
	}
	for i, r := range resp.Results {
		if err := kerr.ErrorForCode(r.ErrorCode); err != nil {
			return fmt.Errorf("kadm: create ACL %s for %q: %w", acls[i], principal, withMessage(err, deref(r.ErrorMessage)))
		}
	}
	return nil
}

// deleteACLs deletes each ACL with a filter that matches only it.
func (d *Driver) deleteACLs(ctx context.Context, principal string, acls []describedACL) error {
	req := kmsg.NewPtrDeleteACLsRequest()
	for _, a := range acls {
		f := kmsg.NewDeleteACLsRequestFilter()
		f.ResourceType = a.resource
		f.ResourceName = kmsg.StringPtr(a.name)
		f.ResourcePatternType = a.pattern
		f.Principal = kmsg.StringPtr(principal)
		f.Host = kmsg.StringPtr(a.host)
		f.Operation = a.op
		f.PermissionType = a.permission
		req.Filters = append(req.Filters, f)
	}
	resp, err := req.RequestWith(ctx, d.kclient)
	if err != nil {
		return fmt.Errorf("kadm: delete ACLs of %q: %w", principal, err)
	}
	for i, r := range resp.Results {
		if err := kerr.ErrorForCode(r.ErrorCode); err != nil {
			return fmt.Errorf("kadm: delete ACL %s of %q: %w", acls[i].acl, principal, withMessage(err, deref(r.ErrorMessage)))
		}
		for _, m := range r.MatchingACLs {
			if err := kerr.ErrorForCode(m.ErrorCode); err != nil {
				return fmt.Errorf("kadm: delete ACL %s of %q: %w", acls[i].acl, principal, withMessage(err, deref(m.ErrorMessage)))
			}
		}
	}
	return nil
}

func aclStrings(acls []acl) []string {
	out := make([]string, len(acls))
	for i, a := range acls {
		out[i] = a.String()
	}
	return out
}

func describedStrings(acls []describedACL) []string {
	out := make([]string, len(acls))
	for i, a := range acls {
		out[i] = a.acl.String()
		if !a.exact {
			out[i] += fmt.Sprintf(" (%s from %s)", a.permission, a.host)
		}
	}
	return out
}

func withMessage(err error, msg string) error {
	if msg == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, msg)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
