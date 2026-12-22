package keycloak

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
	"github.com/Yolean/buckety-controller/pkg/snippet"
)

// accessClientID is the access parameter that selects the client
// mode and names the client.
const accessClientID = "clientId"

// GrantAccess returns the realm, issuer, client id and current secret
// of the confidential client the access names. The client must be
// defined by the Buckety's rendered realm or feature snippets, and
// Keycloak must report it confidential. The secret is read on every
// pass, so one regenerated in Keycloak reaches the Secret on the next
// reconcile.
//
// Secret keys: realm (resource-type key), issuer, clientId,
// clientSecret, and ca.crt with caSecret.
func (d *Driver) GrantAccess(ctx context.Context, req registry.GrantRequest) (registry.GrantResult, error) {
	if req.BySelector {
		return registry.GrantResult{}, errNoSelector
	}
	realm := req.BucketyName
	if err := checkRealm(realm); err != nil {
		return registry.GrantResult{}, fmt.Errorf("keycloak: %w", err)
	}
	if err := d.ValidateAccess(registry.AccessRequest{Role: req.Role, Parameters: req.Parameters}); err != nil {
		return registry.GrantResult{}, err
	}
	r, err := d.render(ctx, realm, req.BucketyNamespace, req.BucketyParameters)
	if err != nil {
		return registry.GrantResult{}, fmt.Errorf("keycloak: the Buckety's snippets: %w", err)
	}
	clientID, err := snippet.Interpolate(req.Parameters[accessClientID], d.vars(realm, req.BucketyNamespace, req.BucketyParameters))
	if err != nil {
		return registry.GrantResult{}, fmt.Errorf("keycloak: parameters.%s: %w", accessClientID, err)
	}
	if !r.definedClient(clientID) {
		return registry.GrantResult{}, fmt.Errorf("keycloak: client %q is not defined by the Buckety's realm or feature snippets; an access reads only clients the snippets define", clientID)
	}
	p := realmPath(realm)
	var clients []struct {
		ID           string `json:"id"`
		ClientID     string `json:"clientId"`
		PublicClient bool   `json:"publicClient"`
		BearerOnly   bool   `json:"bearerOnly"`
	}
	if err := d.conn.do(ctx, http.MethodGet, p+"/clients?clientId="+url.QueryEscape(clientID), nil, &clients); err != nil {
		return registry.GrantResult{}, fmt.Errorf("keycloak: realm %q: look up client %q: %w", realm, clientID, err)
	}
	id := ""
	for _, c := range clients {
		if c.ClientID != clientID {
			continue
		}
		if c.PublicClient || c.BearerOnly {
			return registry.GrantResult{}, fmt.Errorf("keycloak: realm %q: client %q is not confidential (public or bearer-only), so it has no secret to hand out", realm, clientID)
		}
		id = c.ID
	}
	if id == "" {
		return registry.GrantResult{}, fmt.Errorf("keycloak: realm %q has no client %q", realm, clientID)
	}
	var secret struct {
		Value string `json:"value"`
	}
	if err := d.conn.do(ctx, http.MethodGet, p+"/clients/"+url.PathEscape(id)+"/client-secret", nil, &secret); err != nil {
		return registry.GrantResult{}, fmt.Errorf("keycloak: realm %q: read the secret of client %q: %w", realm, clientID, err)
	}
	if secret.Value == "" {
		return registry.GrantResult{}, fmt.Errorf("keycloak: realm %q: client %q has no secret (a client authenticator other than client-secret?)", realm, clientID)
	}
	issuer, err := d.issuer(ctx, realm)
	if err != nil {
		return registry.GrantResult{}, err
	}
	data := map[string][]byte{
		"realm":        []byte(realm),
		"issuer":       []byte(issuer),
		"clientId":     []byte(clientID),
		"clientSecret": []byte(secret.Value),
	}
	ca, err := d.conn.caPEMForSecret(ctx)
	if err != nil {
		return registry.GrantResult{}, err
	}
	if ca != nil {
		data["ca.crt"] = ca
	}
	return registry.GrantResult{
		SecretData: data,
		Principal:  realm + "/" + clientID,
	}, nil
}

// issuer is the realm's issuer: issuerBaseUrl with the realm's path
// when configured, else the issuer of the realm's OpenID discovery
// document.
func (d *Driver) issuer(ctx context.Context, realm string) (string, error) {
	if d.cfg.IssuerBaseURL != "" {
		return d.cfg.IssuerBaseURL + "/realms/" + url.PathEscape(realm), nil
	}
	var doc struct {
		Issuer string `json:"issuer"`
	}
	if err := d.conn.public(ctx, "/realms/"+url.PathEscape(realm)+"/.well-known/openid-configuration", &doc); err != nil {
		return "", fmt.Errorf("keycloak: realm %q: read the OpenID discovery document: %w", realm, err)
	}
	if doc.Issuer == "" {
		return "", fmt.Errorf("keycloak: realm %q: the OpenID discovery document has no issuer", realm)
	}
	return doc.Issuer, nil
}

// RevokeAccess is a no-op: the secret belongs to the client, which
// the snippets define, not to the access.
func (d *Driver) RevokeAccess(ctx context.Context, principal string) error { return nil }

// ValidateAccessParameters accepts clientId, required, a string with
// snippet placeholders (${name}, ${namespace}, ${backend.X},
// ${parameters['key']}).
func (d *Driver) ValidateAccessParameters(params map[string]string) error {
	var unknown []string
	for k := range params {
		if k != accessClientID {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("unknown access parameter %s (keycloak accepts: clientId)", strings.Join(unknown, ", "))
	}
	v, ok := params[accessClientID]
	if !ok || v == "" {
		return errors.New("parameters.clientId is required: the client of the realm whose secret the access reads, e.g. ${name}-openid (defaultAccess carries no parameters, so a keycloak realm's access is an explicit BucketyAccess)")
	}
	if err := snippet.CheckSyntax(v); err != nil {
		return fmt.Errorf("parameters.clientId: %w", err)
	}
	return nil
}

// ValidateAccess (registry.ValidateAccess) checks the role and the
// parameters. The client mode hands out the secret of an OpenID
// client, which reads tokens and cannot change the realm: role Reader
// only. Writer and ReadWrite wait for a mode that creates a client
// with realm-management roles per access.
func (d *Driver) ValidateAccess(req registry.AccessRequest) error {
	if req.Role != string(bucketyv1.RoleReader) {
		return fmt.Errorf("role %q is not supported by keycloak: an access with clientId reads the secret of an OpenID client, which is role Reader; Writer and ReadWrite need a service-account mode the driver does not have yet", req.Role)
	}
	return d.ValidateAccessParameters(req.Parameters)
}
