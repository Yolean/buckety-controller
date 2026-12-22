package keycloak

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

// caTTL is how long a CA read from caSecret is used before it is
// read again, as for the kadm driver's caSecret.
const caTTL = time.Minute

// requestTimeout bounds one call to Keycloak. Deleting a realm with
// many users is the slowest call the driver makes.
const requestTimeout = 60 * time.Second

// tokenMargin is how long before its expiry an access token is
// replaced.
const tokenMargin = 30 * time.Second

// maxErrorBody is how much of an error response is quoted.
const maxErrorBody = 512

// apiError is a non-2xx answer from Keycloak.
type apiError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *apiError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.Path, e.Status, msg)
}

func isStatus(err error, status int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == status
}

// conn is the driver's connection to Keycloak: the HTTP client, the
// CA it verifies with and the controller's access token.
type conn struct {
	cfg *Config
	// base is the transport HTTP requests go through when the CA
	// comes from caSecret; tests replace the whole client.
	client *http.Client
	// now is the clock for token expiry and the CA cache; nil means
	// time.Now.
	now func() time.Time

	caMu      sync.Mutex
	readCA    registry.SecretReader
	caPEM     []byte
	caPool    *x509.CertPool
	caErr     error
	caFetched time.Time
	caClient  *http.Client

	tokenMu     sync.Mutex
	token       string
	tokenExpiry time.Time
}

func (c *conn) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// httpClient returns the client for a request: with caSecret, one
// that verifies Keycloak against the CA read at most caTTL ago.
func (c *conn) httpClient(ctx context.Context) (*http.Client, error) {
	if c.client != nil {
		return c.client, nil
	}
	if c.cfg.CASecret == nil {
		return http.DefaultClient, nil
	}
	ca, err := c.ca(ctx)
	if err != nil {
		return nil, err
	}
	return ca.client, nil
}

type caBundle struct {
	pem    []byte
	client *http.Client
}

// ca returns the CA from caSecret, read at most caTTL ago. A read
// that fails after one succeeded keeps the CA read before.
func (c *conn) ca(ctx context.Context) (caBundle, error) {
	c.caMu.Lock()
	defer c.caMu.Unlock()
	now := c.clock()
	if now.Sub(c.caFetched) < caTTL {
		if c.caPool != nil {
			return caBundle{pem: c.caPEM, client: c.caClient}, nil
		}
		if c.caErr != nil {
			return caBundle{}, c.caErr
		}
	}
	ref := c.cfg.CASecret
	if c.readCA == nil {
		return caBundle{}, fmt.Errorf("keycloak: caSecret %s/%s: no Secret reader is wired to the driver", ref.Namespace, ref.Name)
	}
	pemBytes, pool, err := readCA(ctx, c.readCA, ref)
	if err == nil || ctx.Err() == nil {
		c.caFetched = now
	}
	if err != nil {
		if c.caPool != nil {
			logr.FromContextOrDiscard(ctx).Error(err, "keycloak: keeping the CA read before")
			return caBundle{pem: c.caPEM, client: c.caClient}, nil
		}
		if ctx.Err() == nil {
			c.caErr = err
		}
		return caBundle{}, err
	}
	if !bytes.Equal(pemBytes, c.caPEM) || c.caClient == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
		c.caClient = &http.Client{Transport: tr}
	}
	c.caPEM, c.caPool, c.caErr = pemBytes, pool, nil
	return caBundle{pem: c.caPEM, client: c.caClient}, nil
}

// readCA reads caSecret, keeping only its CERTIFICATE blocks so that
// a key pointing at a bundle with a private key does not copy the
// key into access Secrets.
func readCA(ctx context.Context, read registry.SecretReader, ref *SecretKeyRef) ([]byte, *x509.CertPool, error) {
	data, err := read(ctx, ref.Namespace, ref.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("keycloak: read caSecret %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	var certs []byte
	rest := data[ref.Key]
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			certs = append(certs, pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: block.Bytes})...)
		}
	}
	pool := x509.NewCertPool()
	if len(certs) == 0 || !pool.AppendCertsFromPEM(certs) {
		return nil, nil, fmt.Errorf("keycloak: caSecret %s/%s: key %q holds no PEM certificate", ref.Namespace, ref.Name, ref.Key)
	}
	return certs, pool, nil
}

// caPEMForSecret returns the CA to copy into access Secrets, nil
// without caSecret.
func (c *conn) caPEMForSecret(ctx context.Context) ([]byte, error) {
	if c.cfg.CASecret == nil {
		return nil, nil
	}
	ca, err := c.ca(ctx)
	if err != nil {
		return nil, err
	}
	return ca.pem, nil
}

// accessToken returns the controller's token from the master realm's
// client credentials grant, reused until shortly before it expires.
func (c *conn) accessToken(ctx context.Context) (string, error) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.token != "" && c.clock().Before(c.tokenExpiry) {
		return c.token, nil
	}
	hc, err := c.httpClient(ctx)
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {c.cfg.ClientID},
		"client_secret": {c.cfg.ClientSecret},
	}
	path := "/realms/master/protocol/openid-connect/token"
	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, c.cfg.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("keycloak: token for client %q: %w", c.cfg.ClientID, redactURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("keycloak: token for client %q: %w", c.cfg.ClientID,
			&apiError{Method: http.MethodPost, Path: path, Status: resp.StatusCode, Message: errorMessage(body)})
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("keycloak: token for client %q: the answer holds no access_token", c.cfg.ClientID)
	}
	c.token = tok.AccessToken
	c.tokenExpiry = c.clock().Add(time.Duration(tok.ExpiresIn)*time.Second - tokenMargin)
	return c.token, nil
}

// forgetToken drops the cached token, after Keycloak refused it.
func (c *conn) forgetToken() {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	c.token = ""
}

// do calls the admin API (path under /admin/realms) or, with
// anonymous, a public endpoint. in is sent as JSON when non-nil; a
// 2xx answer is decoded into out when non-nil. A 401 is retried once
// with a new token.
func (c *conn) do(ctx context.Context, method, path string, in, out any) error {
	return c.call(ctx, method, path, in, out, false)
}

func (c *conn) public(ctx context.Context, path string, out any) error {
	return c.call(ctx, http.MethodGet, path, nil, out, true)
}

func (c *conn) call(ctx context.Context, method, path string, in, out any, anonymous bool) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}
	for attempt := 0; ; attempt++ {
		err := c.once(ctx, method, path, payload, out, anonymous)
		if !anonymous && attempt == 0 && isStatus(err, http.StatusUnauthorized) {
			c.forgetToken()
			continue
		}
		return err
	}
}

func (c *conn) once(ctx context.Context, method, path string, payload []byte, out any, anonymous bool) error {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(rctx, method, c.cfg.URL+path, body)
	if err != nil {
		return err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if !anonymous {
		tok, err := c.accessToken(ctx)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, redactURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("%s %s: read answer: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &apiError{Method: method, Path: path, Status: resp.StatusCode, Message: errorMessage(data)}
	}
	if out != nil && len(data) > 0 {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if err := dec.Decode(out); err != nil {
			return fmt.Errorf("%s %s: decode answer: %w", method, path, err)
		}
	}
	return nil
}

// errorMessage extracts Keycloak's error text from an answer body:
// errorMessage, error_description or error, else the body's start.
func errorMessage(body []byte) string {
	var e struct {
		ErrorMessage     string `json:"errorMessage"`
		ErrorDescription string `json:"error_description"`
		Error            string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil {
		for _, m := range []string{e.ErrorMessage, e.ErrorDescription, e.Error} {
			if m != "" {
				return m
			}
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > maxErrorBody {
		s = s[:maxErrorBody] + "..."
	}
	return s
}

// redactURLError drops the URL from a transport error, which repeats
// the configured URL and the path the caller names already.
func redactURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
