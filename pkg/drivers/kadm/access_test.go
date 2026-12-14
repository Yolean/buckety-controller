package kadm

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

func TestDecodeConfig(t *testing.T) {
	t.Setenv("KADM_TEST_ADMIN_PASSWORD", "admin-secret")
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{"v0.1 shape", `{"seedBrokers":["k:9092"],"clientID":"x"}`, ""},
		{"no seedBrokers", `{}`, "seedBrokers"},
		{"unknown key", `{"seedBrokers":["k:9092"],"sasl":{}}`, "unknown field"},
		{"sasl_ssl", `{"seedBrokers":["k:9095"],"admin":{"securityProtocol":"SASL_SSL","username":"buckety-controller","password":"${KADM_TEST_ADMIN_PASSWORD}"},"clientBootstrap":"k:9095","securityProtocol":"SASL_SSL","caSecret":{"namespace":"kafka","name":"broker-tls"}}`, ""},
		{"sasl_plaintext", `{"seedBrokers":["k:9095"],"admin":{"securityProtocol":"SASL_PLAINTEXT","username":"u","password":"p"},"securityProtocol":"SASL_PLAINTEXT"}`, ""},
		// y-cluster's envsubst policy rejects ${...} outside tagged fields.
		{"reference in an untagged field", `{"seedBrokers":["${X}"]}`, "seedBrokers"},
		{"bad client protocol", `{"seedBrokers":["k:9092"],"securityProtocol":"PLAINTEXT"}`, "must be SASL_SSL or SASL_PLAINTEXT"},
		{"sasl_ssl clients over a plaintext admin connection", `{"seedBrokers":["k:9092"],"securityProtocol":"SASL_SSL"}`, "needs the controller to authenticate"},
		{"sasl_ssl clients over a sasl_plaintext admin connection", `{"seedBrokers":["k:9092"],"admin":{"securityProtocol":"SASL_PLAINTEXT","username":"u","password":"p"},"securityProtocol":"SASL_SSL"}`, "needs an encrypted admin connection"},
		{"scoped with an anonymous TLS admin", `{"seedBrokers":["k:9092"],"admin":{"securityProtocol":"SSL"},"securityProtocol":"SASL_SSL"}`, "needs the controller to authenticate"},
		{"scoped with a dotted admin username", `{"seedBrokers":["k:9092"],"admin":{"securityProtocol":"SASL_PLAINTEXT","username":"kafka.admin","password":"p"},"securityProtocol":"SASL_PLAINTEXT"}`, "without a dot"},
		{"scoped with an admin username that is no access's", `{"seedBrokers":["k:9092"],"admin":{"securityProtocol":"SASL_PLAINTEXT","username":"Admin.User","password":"p"},"securityProtocol":"SASL_PLAINTEXT"}`, "without a dot"},
		{"dotted admin username without per-access credentials", `{"seedBrokers":["k:9092"],"admin":{"securityProtocol":"SASL_PLAINTEXT","username":"kafka.admin","password":"p"}}`, ""},
		{"sasl admin without password", `{"seedBrokers":["k:9095"],"admin":{"securityProtocol":"SASL_SSL","username":"u"}}`, "admin.password are required"},
		{"plaintext admin with a credential", `{"seedBrokers":["k:9092"],"admin":{"securityProtocol":"PLAINTEXT","username":"u","password":"p"}}`, "need admin.securityProtocol"},
		{"admin without protocol", `{"seedBrokers":["k:9092"],"admin":{}}`, "admin.securityProtocol"},
		{"unknown admin protocol", `{"seedBrokers":["k:9092"],"admin":{"securityProtocol":"SASL_GSSAPI"}}`, "must be one of"},
		{"admin password with a line break", `{"seedBrokers":["k:9092"],"admin":{"securityProtocol":"SASL_PLAINTEXT","username":"u","password":"p\n"}}`, "line break"},
		{"caSecret without TLS", `{"seedBrokers":["k:9092"],"caSecret":{"namespace":"a","name":"b"}}`, "only with TLS"},
		{"caSecret without name", `{"seedBrokers":["k:9095"],"admin":{"securityProtocol":"SSL"},"caSecret":{"namespace":"a"}}`, "caSecret.name"},
		{"bad clientBootstrap", `{"seedBrokers":["k:9092"],"clientBootstrap":"k"}`, "host:port"},
		{"clientBootstrap list", `{"seedBrokers":["k:9092"],"clientBootstrap":"a:9095,b:9095"}`, ""},
		{"clientBootstrap without a host", `{"seedBrokers":["k:9092"],"clientBootstrap":":9095"}`, "host:port"},
		{"clientBootstrap without a port", `{"seedBrokers":["k:9092"],"clientBootstrap":"k:"}`, "host:port"},
		{"clientBootstrap with a non-numeric port", `{"seedBrokers":["k:9092"],"clientBootstrap":"k:abc"}`, "host:port"},
		{"clientBootstrap with a signed port", `{"seedBrokers":["k:9092"],"clientBootstrap":"k:+9095"}`, "host:port"},
		{"clientBootstrap with an empty entry", `{"seedBrokers":["k:9092"],"clientBootstrap":"a:9095,,b:9095"}`, "host:port"},
		{"clientBootstrap with a trailing comma", `{"seedBrokers":["k:9092"],"clientBootstrap":"a:9095,"}`, "host:port"},
		{"clientBootstrap with a space", `{"seedBrokers":["k:9092"],"clientBootstrap":"a:9095, b:9095"}`, "host:port"},
		{"clientBootstrap with a bracketed IPv6 host", `{"seedBrokers":["k:9092"],"clientBootstrap":"[::1]:9095"}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := decodeConfig(json.RawMessage(c.yaml))
			checkErr(t, err, c.wantErr)
		})
	}
	cfg, err := decodeConfig(json.RawMessage(cases[3].yaml))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Admin.Password != "admin-secret" {
		t.Error("admin.password was not substituted from the environment")
	}
	if cfg.CASecret.Key != "ca.crt" {
		t.Errorf("caSecret.key defaulted to %q", cfg.CASecret.Key)
	}
	if cfg.bootstrap() != "k:9095" {
		t.Errorf("bootstrap = %q", cfg.bootstrap())
	}
	v01, _ := decodeConfig(json.RawMessage(`{"seedBrokers":["a:9092","b:9092"]}`))
	if v01.bootstrap() != "a:9092,b:9092" {
		t.Errorf("v0.1 bootstrap = %q, want seedBrokers joined", v01.bootstrap())
	}
}

func scopedDriver() *Driver {
	return &Driver{cfg: &Config{SeedBrokers: []string{"k:9095"}, SecurityProtocol: protocolSASLSSL}}
}

// Per-access ACLs isolate namespaces only with allowedNamePrefixes,
// so config.Load refuses a scoped backend without them.
func TestNamePrefixesRequired(t *testing.T) {
	if why := registry.NamePrefixesRequired(scopedDriver()); why == "" {
		t.Error("a backend with securityProtocol does not require allowedNamePrefixes")
	}
	if why := registry.NamePrefixesRequired(&Driver{cfg: &Config{SeedBrokers: []string{"k:9092"}}}); why != "" {
		t.Errorf("a v0.1 backend requires allowedNamePrefixes: %s", why)
	}
}

func TestValidateAccess(t *testing.T) {
	cases := []struct {
		name    string
		drv     *Driver
		role    string
		params  map[string]string
		wantErr string
	}{
		{"v0.1 no params", d, "Reader", nil, ""},
		{"v0.1 prefix in namespace", d, "Reader", map[string]string{"consumerGroupPrefix": "site-a.reporting"}, ""},
		{"v0.1 prefix outside namespace", d, "Reader", map[string]string{"consumerGroupPrefix": "site-b.reporting"}, "must start with the access's namespace"},
		{"v0.1 unknown key", d, "Reader", map[string]string{"groupId": "x"}, "unknown BucketyAccess parameter"},
		{"scoped reader needs prefix", scopedDriver(), "Reader", nil, "consumerGroupPrefix is required for role Reader"},
		{"scoped readwrite needs prefix", scopedDriver(), "ReadWrite", nil, "required for role ReadWrite"},
		{"scoped default role needs prefix", scopedDriver(), "", nil, "required for role ReadWrite"},
		{"scoped writer without prefix", scopedDriver(), "Writer", nil, ""},
		{"scoped writer with prefix", scopedDriver(), "Writer", map[string]string{"consumerGroupPrefix": "site-a.x"}, ""},
		{"scoped writer with a foreign prefix", scopedDriver(), "Writer", map[string]string{"consumerGroupPrefix": "site-b.x"}, "must start with the access's namespace"},
		{"scoped reader", scopedDriver(), "Reader", map[string]string{"consumerGroupPrefix": "site-a.notifications-v1"}, ""},
		{"namespace alone is a prefix", scopedDriver(), "Reader", map[string]string{"consumerGroupPrefix": "site-a."}, ""},
		{"dash does not separate", scopedDriver(), "Reader", map[string]string{"consumerGroupPrefix": "site-a-b.x"}, "must start with"},
		{"namespace without the dot", scopedDriver(), "Reader", map[string]string{"consumerGroupPrefix": "site-a"}, "must start with"},
		{"bad charset", scopedDriver(), "Reader", map[string]string{"consumerGroupPrefix": "site-a.x y"}, "[a-zA-Z0-9._-]"},
		{"empty prefix", scopedDriver(), "Reader", map[string]string{"consumerGroupPrefix": ""}, "1-249"},
		{"unknown role", scopedDriver(), "Admin", map[string]string{"consumerGroupPrefix": "site-a.x"}, "unknown role"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := registry.ValidateAccess(c.drv, registry.AccessRequest{Namespace: "site-a", Name: "reader", Role: c.role, Parameters: c.params})
			checkErr(t, err, c.wantErr)
		})
	}
	if err := d.ValidateAccessParameters(map[string]string{"consumerGroupPrefix": "x.y"}); err != nil {
		t.Errorf("ValidateAccessParameters, which knows no namespace, rejected a well-formed prefix: %v", err)
	}
}

func TestWantACLs(t *testing.T) {
	str := func(acls []acl) string { return strings.Join(aclStrings(acls), "; ") }
	topic := "ns.t.001"
	cases := []struct {
		role, prefix string
		want         []string
	}{
		{"Reader", "ns.r", []string{"DESCRIBE TOPIC:LITERAL:ns.t.001", "DESCRIBE_CONFIGS TOPIC:LITERAL:ns.t.001", "READ GROUP:PREFIXED:ns.r", "READ TOPIC:LITERAL:ns.t.001"}},
		{"Writer", "", []string{"DESCRIBE TOPIC:LITERAL:ns.t.001", "DESCRIBE_CONFIGS TOPIC:LITERAL:ns.t.001", "WRITE TOPIC:LITERAL:ns.t.001"}},
		{"Writer", "ns.w", []string{"DESCRIBE TOPIC:LITERAL:ns.t.001", "DESCRIBE_CONFIGS TOPIC:LITERAL:ns.t.001", "READ GROUP:PREFIXED:ns.w", "WRITE TOPIC:LITERAL:ns.t.001"}},
		{"ReadWrite", "ns.rw", []string{"DESCRIBE TOPIC:LITERAL:ns.t.001", "DESCRIBE_CONFIGS TOPIC:LITERAL:ns.t.001", "READ GROUP:PREFIXED:ns.rw", "READ TOPIC:LITERAL:ns.t.001", "WRITE TOPIC:LITERAL:ns.t.001"}},
		// The CRD defaults the role to ReadWrite.
		{"", "ns.rw", []string{"DESCRIBE TOPIC:LITERAL:ns.t.001", "DESCRIBE_CONFIGS TOPIC:LITERAL:ns.t.001", "READ GROUP:PREFIXED:ns.rw", "READ TOPIC:LITERAL:ns.t.001", "WRITE TOPIC:LITERAL:ns.t.001"}},
	}
	for _, c := range cases {
		got := wantACLs(topic, c.role, c.prefix)
		if s := str(got); s != strings.Join(c.want, "; ") {
			t.Errorf("role %q: %s", c.role, s)
		}
		for _, a := range got {
			switch a.op {
			case kmsg.ACLOperationCreate, kmsg.ACLOperationDelete, kmsg.ACLOperationAlter, kmsg.ACLOperationAlterConfigs, kmsg.ACLOperationAll:
				t.Errorf("role %q holds %s", c.role, a)
			}
		}
	}
}

// An access with bucketySelector holds the role's topic ACLs on
// each topic, once per topic, and the group grant once.
func TestWantTopicsACLs(t *testing.T) {
	got := aclStrings(wantTopicsACLs([]string{"b.t", "a.t", "b.t"}, "Writer", "idp.w"))
	want := []string{
		"DESCRIBE TOPIC:LITERAL:a.t", "DESCRIBE TOPIC:LITERAL:b.t",
		"DESCRIBE_CONFIGS TOPIC:LITERAL:a.t", "DESCRIBE_CONFIGS TOPIC:LITERAL:b.t",
		"READ GROUP:PREFIXED:idp.w",
		"WRITE TOPIC:LITERAL:a.t", "WRITE TOPIC:LITERAL:b.t",
	}
	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Errorf("got %v", got)
	}
	if got := aclStrings(wantTopicsACLs(nil, "Writer", "")); len(got) != 0 {
		t.Errorf("no topics: %v", got)
	}
}

// Alignment keeps an operator's DENY whatever the grant holds, an
// empty one included (a selector access with no grants); only
// revocation deletes it.
func TestPlanACLsKeepsDenyUnlessRevoking(t *testing.T) {
	deny := describedACL{
		acl:  acl{kmsg.ACLResourceTypeTopic, "a.t", kmsg.ACLResourcePatternTypeLiteral, kmsg.ACLOperationWrite},
		host: "*", permission: kmsg.ACLPermissionTypeDeny,
	}
	stale := describedACL{
		acl:  acl{kmsg.ACLResourceTypeTopic, "b.t", kmsg.ACLResourcePatternTypeLiteral, kmsg.ACLOperationWrite},
		host: "*", permission: kmsg.ACLPermissionTypeAllow, exact: true,
	}
	have := []describedACL{deny, stale}
	for name, want := range map[string][]acl{
		"zero topics":  wantTopicsACLs(nil, "Writer", ""),
		"nil want":     nil,
		"other topics": wantTopicsACLs([]string{"a.t"}, "Writer", ""),
	} {
		_, extra := planACLs(have, want, false)
		for _, e := range extra {
			if e.permission == kmsg.ACLPermissionTypeDeny {
				t.Errorf("%s: the DENY would be deleted", name)
			}
		}
		if len(extra) != 1 || extra[0].name != "b.t" {
			t.Errorf("%s: deletes %v, want the stale ALLOW only", name, describedStrings(extra))
		}
	}
	missing, extra := planACLs(have, wantTopicsACLs([]string{"a.t"}, "Writer", ""), true)
	if len(missing) != 0 || len(extra) != 2 {
		t.Errorf("revoke: creates %v, deletes %v; want nothing created and both deleted", aclStrings(missing), describedStrings(extra))
	}
}

func TestUserName(t *testing.T) {
	if u, err := userName("site-a", "notifications"); err != nil || u != "site-a.notifications" {
		t.Errorf("userName = %q, %v", u, err)
	}
	if u, err := userName("site-a", "a.b"); err != nil || u != "site-a.a.b" {
		t.Errorf("dotted access name: %q, %v", u, err)
	}
	if _, err := userName("", "x"); err == nil {
		t.Error("empty namespace accepted")
	}
}

func TestRevokeAccessRefusesForeignPrincipals(t *testing.T) {
	// The zero driver has no broker client: a principal that passed
	// the check would panic on the first request instead of erroring.
	for _, p := range []string{"", v01Principal} {
		if err := d.RevokeAccess(context.Background(), p); err != nil {
			t.Errorf("RevokeAccess(%q) = %v, want a no-op", p, err)
		}
	}
	for _, p := range []string{"User:buckety-controller", "buckety-controller", "User:*", "User:_cluster.keycloak", "User:CN=kafka-broker", "Group:a.b", "User:A.b"} {
		err := d.RevokeAccess(context.Background(), p)
		checkErr(t, err, "refusing to revoke")
	}
	// The controller's own user, whatever its name.
	own := &Driver{cfg: &Config{Admin: &AdminConfig{SecurityProtocol: protocolSASLSSL, Username: "kafka.admin", Password: "p"}}}
	checkErr(t, own.RevokeAccess(context.Background(), "User:kafka.admin"), "refusing to revoke")
}

func TestGrantAccessWithoutSecurityProtocol(t *testing.T) {
	drv := &Driver{cfg: &Config{SeedBrokers: []string{"a:9092", "b:9092"}}}
	res, err := drv.GrantAccess(context.Background(), registry.GrantRequest{
		BucketyName: "tenant1.orders", AccessNamespace: "tenant1", AccessName: "orders", Role: "Reader",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Scoped || res.Revocable || res.Minted || res.Principal != v01Principal {
		t.Errorf("v0.1 grant result: %+v", res)
	}
	if len(res.SecretData) != 2 || string(res.SecretData["bootstrap"]) != "a:9092,b:9092" || string(res.SecretData["topic"]) != "tenant1.orders" {
		t.Errorf("v0.1 Secret: %v", res.SecretData)
	}
	// An access with bucketySelector has no single topic.
	res, err = drv.GrantAccess(context.Background(), registry.GrantRequest{
		BySelector: true, BucketyNames: []string{"a.t", "b.t"}, AccessNamespace: "idp", AccessName: "w", Role: "Writer",
	})
	if err != nil || len(res.SecretData) != 1 || res.SecretData["bootstrap"] == nil || res.Scoped {
		t.Errorf("v0.1 selector grant: %v %v", res.SecretData, err)
	}
	drv.cfg.ClientBootstrap = "y-bootstrap:9095"
	res, _ = drv.GrantAccess(context.Background(), registry.GrantRequest{BucketyName: "t"})
	if string(res.SecretData["bootstrap"]) != "y-bootstrap:9095" {
		t.Errorf("bootstrap = %q, want clientBootstrap", res.SecretData["bootstrap"])
	}
}

// A scoped grant validates before it touches the broker: the zero
// clients would panic otherwise.
func TestGrantAccessValidatesFirst(t *testing.T) {
	_, err := scopedDriver().GrantAccess(context.Background(), registry.GrantRequest{
		BucketyName: "site-a.t", AccessNamespace: "site-a", AccessName: "r", Role: "Reader",
		Parameters: map[string]string{"consumerGroupPrefix": "site-b.x"},
	})
	checkErr(t, err, "must start with")
	_, err = scopedDriver().GrantAccess(context.Background(), registry.GrantRequest{
		BucketyName: "site-a.t", AccessNamespace: "site-a", AccessName: "w", Role: "Writer",
		ExistingSecretData: map[string][]byte{"password": []byte("short")},
	})
	if err == nil {
		t.Fatal("a malformed password from the Secret was accepted")
	}
	if strings.Contains(err.Error(), "short") {
		t.Error("the error echoes the password")
	}
	// Every topic of a selector access is validated.
	_, err = scopedDriver().GrantAccess(context.Background(), registry.GrantRequest{
		BySelector: true, BucketyNames: []string{"site-a.t", "bad topic"}, AccessNamespace: "idp", AccessName: "w", Role: "Writer",
	})
	checkErr(t, err, "bad topic")
}

func testCA(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestCAFromSecret(t *testing.T) {
	ca := testCA(t)
	now := time.Unix(1000, 0)
	reads := 0
	var data map[string][]byte
	var readErr error
	drv := &Driver{
		cfg: &Config{CASecret: &SecretKeyRef{Namespace: "kafka", Name: "broker-tls", Key: "ca.crt"}},
		now: func() time.Time { return now },
	}
	if _, err := drv.ca(context.Background()); err == nil || !strings.Contains(err.Error(), "no Secret reader") {
		t.Fatalf("ca without a reader: %v", err)
	}
	registry.UseSecretReader(drv, func(_ context.Context, ns, name string) (map[string][]byte, error) {
		reads++
		if ns != "kafka" || name != "broker-tls" {
			t.Errorf("read %s/%s", ns, name)
		}
		return data, readErr
	})

	// A read the caller cancelled is not remembered.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	readErr = context.Canceled
	if _, err := drv.ca(cancelled); err == nil || reads != 1 {
		t.Fatalf("cancelled read: %d reads, %v", reads, err)
	}
	readErr = errors.New("forbidden")
	if _, err := drv.ca(context.Background()); err == nil || !strings.Contains(err.Error(), "forbidden") || reads != 2 {
		t.Fatalf("read error after a cancelled read: %d reads, %v", reads, err)
	}
	// A failure is answered from memory until caTTL has passed.
	readErr = nil
	data = map[string][]byte{"ca.crt": ca}
	if _, err := drv.ca(context.Background()); err == nil || reads != 2 {
		t.Fatalf("failure not remembered: %d reads, %v", reads, err)
	}
	now = now.Add(caTTL)
	data = map[string][]byte{"tls.crt": ca}
	if _, err := drv.ca(context.Background()); err == nil || !strings.Contains(err.Error(), "holds no PEM certificate") {
		t.Fatalf("missing key: %v", err)
	}
	now = now.Add(caTTL)
	// A bundle with a private key: only the certificate is kept.
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("not a real key")})
	data = map[string][]byte{"ca.crt": append(append([]byte{}, key...), ca...)}
	b, err := drv.ca(context.Background())
	if err != nil || string(b.pem) != string(ca) || b.pool == nil {
		t.Fatalf("ca = %q, %v", b.pem, err)
	}
	n := reads
	now = now.Add(caTTL / 2)
	if _, err := drv.ca(context.Background()); err != nil || reads != n {
		t.Errorf("read again within caTTL (%d reads, err %v)", reads-n, err)
	}
	now = now.Add(caTTL)
	if _, err := drv.ca(context.Background()); err != nil || reads != n+1 {
		t.Errorf("not read again after caTTL (%d reads, err %v)", reads-n, err)
	}
	// A failed re-read keeps the CA read before.
	now = now.Add(caTTL)
	readErr = errors.New("apiserver unavailable")
	if b, err := drv.ca(context.Background()); err != nil || string(b.pem) != string(ca) {
		t.Errorf("failed re-read: %v", err)
	}
}

// Pins the published access-parameters schema to
// ValidateAccessParameters.
func TestAccessParametersSchemaInSync(t *testing.T) {
	raw, err := os.ReadFile("schema/v0.2/access-parameters.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	for key := range s.Properties {
		if err := d.ValidateAccessParameters(map[string]string{key: "ns.x"}); err != nil {
			t.Errorf("schema property %q rejected: %v", key, err)
		}
	}
	err = d.ValidateAccessParameters(map[string]string{"definitely-not": "x"})
	if err == nil || !strings.Contains(err.Error(), "accepts: "+paramConsumerGroupPrefix+")") {
		t.Fatalf("unknown key: %v", err)
	}
	if len(s.Properties) != 1 {
		t.Errorf("schema lists %d properties, the driver accepts 1", len(s.Properties))
	}
}
