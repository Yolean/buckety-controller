package kadm

// Integration test against a real Apache Kafka broker with a SASL
// listener and StandardAuthorizer, skipped unless
// BUCKETY_KAFKA_TEST_BOOTSTRAP is set. test/integration/kafka.sh runs
// it in Docker against Kafka 4.4, with SASL_SSL and with
// SASL_PLAINTEXT, as CI does. Against a broker of your own:
//
//	BUCKETY_KAFKA_TEST_BOOTSTRAP=host:9095 \
//	BUCKETY_KAFKA_TEST_PROTOCOL=SASL_SSL \
//	BUCKETY_KAFKA_TEST_CA_FILE=ca.crt \
//	BUCKETY_KAFKA_TEST_ADMIN_PASSWORD=... \
//	  go test ./pkg/drivers/kadm -run TestIntegration -v -count=1
//
// The admin user is buckety-controller (BUCKETY_KAFKA_TEST_ADMIN_USER
// overrides), a super user on that listener. The test creates two
// topics and the users of its accesses, named after a random run id,
// and deletes them at the end. It never prints a password.

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/sasl/scram"

	"github.com/Yolean/buckety-controller/pkg/drivers/registry"
)

func TestIntegration(t *testing.T) {
	bootstrap := os.Getenv("BUCKETY_KAFKA_TEST_BOOTSTRAP")
	if bootstrap == "" {
		t.Skip("BUCKETY_KAFKA_TEST_BOOTSTRAP not set; see the comment at the top of integration_test.go")
	}
	protocol := envOr("BUCKETY_KAFKA_TEST_PROTOCOL", protocolSASLSSL)
	if os.Getenv("BUCKETY_KAFKA_TEST_ADMIN_PASSWORD") == "" {
		t.Fatal("BUCKETY_KAFKA_TEST_ADMIN_PASSWORD not set")
	}
	var caPEM []byte
	if protocol == protocolSASLSSL {
		var err error
		if caPEM, err = os.ReadFile(os.Getenv("BUCKETY_KAFKA_TEST_CA_FILE")); err != nil {
			t.Fatalf("BUCKETY_KAFKA_TEST_CA_FILE: %v", err)
		}
	}

	// The backend config as an operator writes it, the admin
	// password through ${VAR} as from a Secret.
	cfg := map[string]any{
		"seedBrokers":      []string{bootstrap},
		"clientID":         "buckety-controller-it",
		"clientBootstrap":  bootstrap,
		"securityProtocol": protocol,
		"admin": map[string]any{
			"securityProtocol": protocol,
			"username":         envOr("BUCKETY_KAFKA_TEST_ADMIN_USER", "buckety-controller"),
			"password":         "${BUCKETY_KAFKA_TEST_ADMIN_PASSWORD}",
		},
	}
	if protocol == protocolSASLSSL {
		cfg["caSecret"] = map[string]any{"namespace": "kafka", "name": "broker-tls"}
	}
	raw, _ := json.Marshal(cfg)
	f, _ := registry.Lookup(DriverName)
	drv, err := f(raw)
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	d := drv.(*Driver)
	secretReads := 0
	registry.UseSecretReader(d, func(_ context.Context, ns, name string) (map[string][]byte, error) {
		secretReads++
		if ns != "kafka" || name != "broker-tls" {
			return nil, fmt.Errorf("unexpected Secret %s/%s", ns, name)
		}
		return map[string][]byte{"ca.crt": caPEM, "tls.crt": []byte("not the CA")}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	run := "it-" + randomHex(t, 4)
	topic := run + ".events.001"
	other := run + ".other.001"
	for _, name := range []string{topic, other} {
		if err := d.EnsureBuckety(ctx, registry.EnsureRequest{Name: name, Namespace: run, BucketyName: name, Parameters: map[string]string{"partitions": "1"}}); err != nil {
			t.Fatalf("EnsureBuckety %s: %v", name, err)
		}
	}
	principals := map[string]string{}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()
		for _, p := range principals {
			if err := d.RevokeAccess(cctx, p); err != nil {
				t.Errorf("cleanup: revoke %s: %v", p, err)
			}
		}
		for _, name := range []string{topic, other} {
			if err := d.DeleteBuckety(cctx, registry.DeleteRequest{Name: name}); err != nil {
				t.Errorf("cleanup: delete %s: %v", name, err)
			}
		}
	})

	grant := func(t *testing.T, name, role string, params map[string]string, existing map[string][]byte) registry.GrantResult {
		t.Helper()
		res, err := d.GrantAccess(ctx, registry.GrantRequest{
			BucketyName: topic, AccessNamespace: run, AccessName: name, Role: role,
			Parameters: params, ExistingSecretData: existing,
		})
		if err != nil {
			t.Fatalf("GrantAccess %s: %v", name, err)
		}
		principals[name] = res.Principal
		return res
	}

	writer := grant(t, "writer", "Writer", nil, nil)
	reader := grant(t, "reader", "Reader", map[string]string{"consumerGroupPrefix": run + ".reader"}, nil)
	rw := grant(t, "rw", "ReadWrite", map[string]string{"consumerGroupPrefix": run + ".rw"}, nil)
	writerG := grant(t, "writer-g", "Writer", map[string]string{"consumerGroupPrefix": run + ".writer-g"}, nil)

	// A record on the other topic, as the controller (a super user),
	// so that a consumer refused it is refused, not merely idle.
	if err := produce(ctx, d.kclient, other, "on-other"); err != nil {
		t.Fatalf("produce to %s as the controller: %v", other, err)
	}

	t.Run("secret", func(t *testing.T) {
		want := []string{"bootstrap", "mechanism", "password", "securityProtocol", "topic", "username"}
		if protocol == protocolSASLSSL {
			want = append(want, "ca.crt")
			slices.Sort(want)
		}
		got := keys(reader.SecretData)
		if !slices.Equal(got, want) {
			t.Errorf("Secret keys %v, want %v", got, want)
		}
		for k, v := range map[string]string{
			"bootstrap": bootstrap, "topic": topic, "username": run + ".reader",
			"mechanism": "SCRAM-SHA-512", "securityProtocol": protocol,
		} {
			if string(reader.SecretData[k]) != v {
				t.Errorf("Secret %s = %q, want %q", k, reader.SecretData[k], v)
			}
		}
		if protocol == protocolSASLSSL && string(reader.SecretData["ca.crt"]) != string(caPEM) {
			t.Error("ca.crt is not the CA from caSecret")
		}
		if len(reader.SecretData["password"]) != 32 || string(reader.SecretData["password"]) == string(writer.SecretData["password"]) {
			t.Error("passwords are not 32 characters per access")
		}
		if reader.Principal != "User:"+run+".reader" || !reader.Scoped || !reader.Revocable || !reader.Minted {
			t.Errorf("grant result %+v", registry.GrantResult{Principal: reader.Principal, Scoped: reader.Scoped, Revocable: reader.Revocable, Minted: reader.Minted})
		}
	})

	t.Run("writer", func(t *testing.T) {
		c := clientFor(t, writer.SecretData)
		if err := produce(ctx, c, topic, "from-writer"); err != nil {
			t.Fatalf("produce to the granted topic: %v", err)
		}
		c2 := clientFor(t, writer.SecretData)
		if err := produce(ctx, c2, other, "x"); !errors.Is(err, kerr.TopicAuthorizationFailed) {
			t.Errorf("produce to another topic: %v, want TOPIC_AUTHORIZATION_FAILED", err)
		}
		if err := commit(ctx, c, run+".reader.g", topic); !errors.Is(err, kerr.GroupAuthorizationFailed) {
			t.Errorf("Writer without a group grant committed offsets: %v, want GROUP_AUTHORIZATION_FAILED", err)
		}
		if _, err := kadm.NewClient(c).DescribeTopicConfigs(ctx, topic); err != nil {
			t.Errorf("describe configs of the granted topic: %v", err)
		}
	})

	t.Run("reader", func(t *testing.T) {
		c := clientFor(t, reader.SecretData)
		recs, err := consume(ctx, reader.SecretData, topic, 1)
		if err != nil || len(recs) == 0 || string(recs[0].Value) != "from-writer" {
			t.Fatalf("consume the granted topic: %d records, %v", len(recs), err)
		}
		if err := commit(ctx, c, run+".reader.g1", topic); err != nil {
			t.Errorf("commit in a group under the prefix: %v", err)
		}
		if err := commit(ctx, c, run+".rw.g1", topic); !errors.Is(err, kerr.GroupAuthorizationFailed) {
			t.Errorf("commit in another access's group: %v, want GROUP_AUTHORIZATION_FAILED", err)
		}
		// An idempotent producer holding WRITE on no topic is refused
		// at InitProducerId (KIP-679), before any topic is checked.
		if err := produce(ctx, clientFor(t, reader.SecretData), topic, "x"); !errors.Is(err, kerr.ClusterAuthorizationFailed) {
			t.Errorf("Reader produced idempotently: %v, want CLUSTER_AUTHORIZATION_FAILED", err)
		}
		if err := produce(ctx, clientFor(t, reader.SecretData, kgo.DisableIdempotentWrite()), topic, "x"); !errors.Is(err, kerr.TopicAuthorizationFailed) {
			t.Errorf("Reader produced: %v, want TOPIC_AUTHORIZATION_FAILED", err)
		}
		if recs, err := consume(ctx, reader.SecretData, other, 1); !errors.Is(err, kerr.TopicAuthorizationFailed) {
			t.Errorf("Reader consumed another topic: %d records, %v, want TOPIC_AUTHORIZATION_FAILED", len(recs), err)
		}
		if _, err := kadm.NewClient(c).CreateTopic(ctx, 1, -1, nil, run+".created"); !errors.Is(err, kerr.TopicAuthorizationFailed) && !errors.Is(err, kerr.ClusterAuthorizationFailed) {
			t.Errorf("Reader created a topic: %v", err)
		}
	})

	// A Writer with consumerGroupPrefix may use its groups (for
	// membership), but without topic READ commits no offsets.
	t.Run("writer with a group", func(t *testing.T) {
		if got, want := aclsOf(t, d, writerG.Principal), aclStrings(wantACLs(topic, "Writer", run+".writer-g")); !slices.Equal(got, want) {
			t.Errorf("ACLs %v, want %v", got, want)
		}
		c := clientFor(t, writerG.SecretData)
		if err := commit(ctx, c, run+".writer-g.g1", topic); !errors.Is(err, kerr.TopicAuthorizationFailed) {
			t.Errorf("commit in its own group: %v, want TOPIC_AUTHORIZATION_FAILED (group allowed, topic READ not)", err)
		}
		if err := commit(ctx, c, run+".reader.g1", topic); !errors.Is(err, kerr.GroupAuthorizationFailed) {
			t.Errorf("commit in another access's group: %v, want GROUP_AUTHORIZATION_FAILED", err)
		}
	})

	// Idempotent producers (franz-go's default, as enable.idempotence
	// is the Java client's) need no IDEMPOTENT_WRITE on the cluster:
	// since KIP-679 the broker accepts topic WRITE for InitProducerId.
	t.Run("idempotent producers", func(t *testing.T) {
		for name, s := range map[string]map[string][]byte{"Writer": writer.SecretData, "ReadWrite": rw.SecretData} {
			c := clientFor(t, s)
			if err := produce(ctx, c, topic, "idempotent"); err != nil {
				t.Errorf("%s: produce: %v", name, err)
				continue
			}
			if id, _, err := c.ProducerID(ctx); err != nil || id < 0 {
				t.Errorf("%s: not idempotent: producer id %d, %v", name, id, err)
			}
		}
	})

	t.Run("readwrite", func(t *testing.T) {
		c := clientFor(t, rw.SecretData)
		if err := produce(ctx, c, topic, "from-rw"); err != nil {
			t.Fatalf("produce: %v", err)
		}
		if err := commit(ctx, c, run+".rw.g1", topic); err != nil {
			t.Errorf("commit: %v", err)
		}
	})

	t.Run("regrant reuses the Secret", func(t *testing.T) {
		before := aclsOf(t, d, reader.Principal)
		again := grant(t, "reader", "Reader", map[string]string{"consumerGroupPrefix": run + ".reader"}, reader.SecretData)
		if again.Minted || string(again.SecretData["password"]) != string(reader.SecretData["password"]) {
			t.Error("a regrant minted a new password")
		}
		if after := aclsOf(t, d, reader.Principal); !slices.Equal(before, after) {
			t.Errorf("ACLs changed on regrant: %v -> %v", before, after)
		}
		if err := clientFor(t, again.SecretData).Ping(ctx); err != nil {
			t.Errorf("login after regrant: %v", err)
		}
		// A controller restart has no memory of applied passwords;
		// the credential is upserted with the same password.
		d.credentials.forget(run + ".reader")
		grant(t, "reader", "Reader", map[string]string{"consumerGroupPrefix": run + ".reader"}, reader.SecretData)
		if err := clientFor(t, reader.SecretData).Ping(ctx); err != nil {
			t.Errorf("login after a regrant without memory: %v", err)
		}
	})

	t.Run("password written into the Secret", func(t *testing.T) {
		changed := clone(rw.SecretData)
		changed["password"] = []byte("Changed-in-the-Secret-0123456789")
		res := grant(t, "rw", "ReadWrite", map[string]string{"consumerGroupPrefix": run + ".rw"}, changed)
		if string(res.SecretData["password"]) != "Changed-in-the-Secret-0123456789" || res.Minted {
			t.Fatal("the Secret's password was not kept")
		}
		eventually(t, "login with the new password", func() error { return clientFor(t, changed).Ping(ctx) })
		eventually(t, "the old password refused", func() error { return refusedLogin(ctx, clientFor(t, rw.SecretData)) })
		rw = res
	})

	t.Run("role change rewrites ACLs", func(t *testing.T) {
		res := grant(t, "reader", "Writer", nil, reader.SecretData)
		got := aclsOf(t, d, res.Principal)
		want := aclStrings(wantACLs(topic, "Writer", ""))
		if !slices.Equal(got, want) {
			t.Errorf("ACLs after Reader -> Writer: %v, want %v", got, want)
		}
		eventually(t, "the former Reader produces", func() error { return produce(ctx, clientFor(t, reader.SecretData), topic, "now-writer") })
		reader = grant(t, "reader", "Reader", map[string]string{"consumerGroupPrefix": run + ".reader"}, reader.SecretData)
	})

	t.Run("out-of-band drift is corrected", func(t *testing.T) {
		p := reader.Principal
		// An extra grant, as a person might add by hand, and a missing one.
		if err := d.createACLs(ctx, p, []acl{{kmsg.ACLResourceTypeTopic, other, kmsg.ACLResourcePatternTypeLiteral, kmsg.ACLOperationRead}}); err != nil {
			t.Fatal(err)
		}
		if err := d.alignACLs(ctx, p, wantACLs(topic, "Writer", "")); err != nil {
			t.Fatal(err)
		}
		// A DENY, as an operator quarantining the access would add.
		deny := kmsg.NewCreateACLsRequestCreation()
		deny.ResourceType, deny.ResourceName, deny.ResourcePatternType = kmsg.ACLResourceTypeTopic, topic, kmsg.ACLResourcePatternTypeLiteral
		deny.Principal, deny.Host, deny.Operation, deny.PermissionType = p, "*", kmsg.ACLOperationWrite, kmsg.ACLPermissionTypeDeny
		dreq := kmsg.NewPtrCreateACLsRequest()
		dreq.Creations = append(dreq.Creations, deny)
		if resp, err := dreq.RequestWith(ctx, d.kclient); err != nil || resp.Results[0].ErrorCode != 0 {
			t.Fatalf("create DENY: %v %+v", err, resp)
		}
		reader = grant(t, "reader", "Reader", map[string]string{"consumerGroupPrefix": run + ".reader"}, reader.SecretData)
		have, err := d.describeACLs(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		var allows []string
		denies := 0
		for _, a := range have {
			if a.permission == kmsg.ACLPermissionTypeDeny {
				denies++
				continue
			}
			allows = append(allows, a.String())
		}
		slices.Sort(allows)
		if want := aclStrings(wantACLs(topic, "Reader", run+".reader")); !slices.Equal(allows, want) || denies != 1 {
			t.Errorf("ACLs after drift: ALLOW %v (want %v), %d DENY (want 1)", allows, want, denies)
		}
		// The credential deleted by hand comes back on the next pass.
		if _, err := d.aclient.AlterUserSCRAMs(ctx, []kadm.DeleteSCRAM{{User: run + ".reader", Mechanism: kadm.ScramSha512}}, nil); err != nil {
			t.Fatal(err)
		}
		eventually(t, "login refused after the out-of-band delete", func() error { return refusedLogin(ctx, clientFor(t, reader.SecretData)) })
		grant(t, "reader", "Reader", map[string]string{"consumerGroupPrefix": run + ".reader"}, reader.SecretData)
		eventually(t, "login after the credential was restored", func() error { return clientFor(t, reader.SecretData).Ping(ctx) })
	})

	// An access with bucketySelector, in a namespace of its own: one
	// principal over the topics of other namespaces' Bucketies that
	// share with it. Each grant aligns its ACLs to the topics given,
	// so a topic dropped from the list (a sharedWith withdrawn) is
	// revoked while the credential and the other topics stay.
	t.Run("selector across namespaces", func(t *testing.T) {
		sel := func(topics []string, existing map[string][]byte) registry.GrantResult {
			t.Helper()
			res, err := d.GrantAccess(ctx, registry.GrantRequest{
				BySelector: true, BucketyNames: topics,
				AccessNamespace: run + "-idp", AccessName: "user-states", Role: "Writer",
				ExistingSecretData: existing,
			})
			if err != nil {
				t.Fatalf("GrantAccess %v: %v", topics, err)
			}
			principals["selector"] = res.Principal
			return res
		}
		both := []string{other, topic}
		slices.Sort(both)
		res := sel(both, nil)
		if _, ok := res.SecretData["topic"]; ok || res.Principal != "User:"+run+"-idp.user-states" {
			t.Errorf("selector Secret keys %v, principal %s", keys(res.SecretData), res.Principal)
		}
		if got, want := aclsOf(t, d, res.Principal), aclStrings(wantTopicsACLs(both, "Writer", "")); !slices.Equal(got, want) {
			t.Errorf("ACLs %v, want %v", got, want)
		}
		for _, tp := range both {
			if err := produce(ctx, clientFor(t, res.SecretData), tp, "from-selector"); err != nil {
				t.Errorf("produce to %s: %v", tp, err)
			}
		}

		// other is withdrawn.
		again := sel([]string{topic}, res.SecretData)
		if again.Minted || string(again.SecretData["password"]) != string(res.SecretData["password"]) {
			t.Error("a regrant with fewer topics minted a new password")
		}
		eventually(t, "produce to the withdrawn topic refused", func() error {
			err := produce(ctx, clientFor(t, res.SecretData), other, "x")
			if errors.Is(err, kerr.TopicAuthorizationFailed) {
				return nil
			}
			return fmt.Errorf("produce to %s: %v, want TOPIC_AUTHORIZATION_FAILED", other, err)
		})
		if err := produce(ctx, clientFor(t, res.SecretData), topic, "still-granted"); err != nil {
			t.Errorf("produce to the topic still granted: %v", err)
		}

		// Nothing matches: no topic ACLs, and the credential still
		// logs in, for the client to keep running until one does. An
		// operator's DENY (quarantine) stays; revocation deletes it.
		deny := kmsg.NewCreateACLsRequestCreation()
		deny.ResourceType, deny.ResourceName, deny.ResourcePatternType = kmsg.ACLResourceTypeTopic, topic, kmsg.ACLResourcePatternTypeLiteral
		deny.Principal, deny.Host, deny.Operation, deny.PermissionType = res.Principal, "*", kmsg.ACLOperationWrite, kmsg.ACLPermissionTypeDeny
		dreq := kmsg.NewPtrCreateACLsRequest()
		dreq.Creations = append(dreq.Creations, deny)
		if dresp, err := dreq.RequestWith(ctx, d.kclient); err != nil || dresp.Results[0].ErrorCode != 0 {
			t.Fatalf("create DENY: %v %+v", err, dresp)
		}
		sel(nil, res.SecretData)
		denyLeft := fmt.Sprintf("WRITE TOPIC:LITERAL:%s (DENY from *)", topic)
		if got := aclsOf(t, d, res.Principal); !slices.Equal(got, []string{denyLeft}) {
			t.Errorf("ACLs with no topics: %v, want only the DENY %q", got, denyLeft)
		}
		// An idempotent producer with WRITE on no topic is refused at
		// InitProducerId, before the topic (KIP-679).
		eventually(t, "produce refused with no topics", func() error {
			err := produce(ctx, clientFor(t, res.SecretData), topic, "x")
			if errors.Is(err, kerr.TopicAuthorizationFailed) || errors.Is(err, kerr.ClusterAuthorizationFailed) {
				return nil
			}
			return fmt.Errorf("produce: %v, want an authorization failure", err)
		})
		if err := clientFor(t, res.SecretData).Ping(ctx); err != nil {
			t.Errorf("login with no topics granted: %v", err)
		}

		if err := d.RevokeAccess(ctx, res.Principal); err != nil {
			t.Fatal(err)
		}
		if got := aclsOf(t, d, res.Principal); len(got) != 0 {
			t.Errorf("ACLs left after revoking the selector access: %v", got)
		}
		delete(principals, "selector")
		eventually(t, "login refused after revoking the selector access", func() error { return refusedLogin(ctx, clientFor(t, res.SecretData)) })
	})

	if protocol == protocolSASLSSL {
		t.Run("tls", func(t *testing.T) {
			if secretReads == 0 {
				t.Error("the CA was never read from caSecret")
			}
			noCA := clone(rw.SecretData)
			delete(noCA, "ca.crt")
			if err := clientFor(t, noCA).Ping(ctx); err == nil || !strings.Contains(err.Error(), "certificate") {
				t.Errorf("a client without the CA: %v, want a certificate error", err)
			}
		})
	}

	// A first grant whose ACLs fail leaves no credential behind: no
	// Secret would carry its password, and an access deleted before
	// it ever succeeded has no principal in status to revoke.
	t.Run("failed first grant deletes its credential", func(t *testing.T) {
		user := run + ".rollback"
		hasCredential := func() (bool, error) {
			described, err := d.aclient.DescribeUserSCRAMs(ctx, user)
			if err != nil {
				return false, err
			}
			r, ok := described[user]
			return ok && r.Err == nil && hasSha512(r.CredInfos), nil
		}
		gctx, cancel := context.WithCancel(ctx)
		defer cancel()
		written := false
		// The ACLs fail after the credential is on the broker, and the
		// grant's context is done by then: the rollback has its own.
		d.aclAligner = func(context.Context, string, []acl) error {
			eventually(t, "the credential written before the ACLs", func() error {
				if ok, err := hasCredential(); err != nil || !ok {
					return fmt.Errorf("credential present %v, %v", ok, err)
				}
				written = true
				return nil
			})
			cancel()
			return errors.New("injected ACL failure")
		}
		defer func() { d.aclAligner = nil }()
		_, err := d.GrantAccess(gctx, registry.GrantRequest{
			BucketyName: topic, AccessNamespace: run, AccessName: "rollback", Role: "Writer",
		})
		if err == nil || !strings.Contains(err.Error(), "injected") || !written {
			t.Fatalf("grant: %v (credential written first: %v)", err, written)
		}
		eventually(t, "the credential deleted after the failed grant", func() error {
			if ok, err := hasCredential(); err != nil || ok {
				return fmt.Errorf("credential present %v, %v", ok, err)
			}
			return nil
		})
	})

	t.Run("revoke", func(t *testing.T) {
		if err := d.RevokeAccess(ctx, writer.Principal); err != nil {
			t.Fatal(err)
		}
		if got := aclsOf(t, d, writer.Principal); len(got) != 0 {
			t.Errorf("ACLs left after revoke: %v", got)
		}
		eventually(t, "login refused after revoke", func() error { return refusedLogin(ctx, clientFor(t, writer.SecretData)) })
		if err := d.RevokeAccess(ctx, writer.Principal); err != nil {
			t.Errorf("second revoke: %v", err)
		}
		delete(principals, "writer")

		// The reader holds an operator's DENY (drift subtest), which
		// alignment keeps and revocation deletes.
		if err := d.RevokeAccess(ctx, reader.Principal); err != nil {
			t.Fatal(err)
		}
		if got := aclsOf(t, d, reader.Principal); len(got) != 0 {
			t.Errorf("ACLs left after revoking the reader: %v", got)
		}
		delete(principals, "reader")
	})

}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func randomHex(t *testing.T, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func clone(m map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// clientOpts configures a client from an access Secret alone, as a
// workload does.
func clientOpts(s map[string][]byte) []kgo.Opt {
	opts := []kgo.Opt{
		kgo.SeedBrokers(strings.Split(string(s["bootstrap"]), ",")...),
		kgo.SASL(scram.Auth{User: string(s["username"]), Pass: string(s["password"])}.AsSha512Mechanism()),
		kgo.RequestRetries(1),
		kgo.RetryTimeout(5 * time.Second),
	}
	if string(s["securityProtocol"]) == protocolSASLSSL {
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if ca, ok := s["ca.crt"]; ok {
			cfg.RootCAs = x509.NewCertPool()
			cfg.RootCAs.AppendCertsFromPEM(ca)
		}
		opts = append(opts, kgo.Dialer((&tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: cfg}).DialContext))
	}
	return opts
}

func clientFor(t *testing.T, s map[string][]byte, extra ...kgo.Opt) *kgo.Client {
	t.Helper()
	if string(s["mechanism"]) != "SCRAM-SHA-512" {
		t.Fatalf("mechanism %q", s["mechanism"])
	}
	c, err := kgo.NewClient(append(clientOpts(s), extra...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func produce(ctx context.Context, c *kgo.Client, topic, value string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return c.ProduceSync(ctx, &kgo.Record{Topic: topic, Value: []byte(value)}).FirstErr()
}

// consume reads up to n records of topic from the start, without a
// group, as the Secret's user.
func consume(ctx context.Context, s map[string][]byte, topic string, n int) ([]*kgo.Record, error) {
	opts := append(clientOpts(s), kgo.ConsumeTopics(topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	c, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var recs []*kgo.Record
	for len(recs) < n {
		fs := c.PollFetches(ctx)
		if err := fs.Err0(); err != nil {
			return recs, err
		}
		var ferr error
		fs.EachError(func(_ string, _ int32, err error) { ferr = err })
		if ferr != nil {
			return recs, ferr
		}
		recs = append(recs, fs.Records()...)
	}
	return recs, nil
}

// commit commits offset 0 of topic's partition 0 in group. The
// first commits on a fresh broker can meet the offsets topic still
// loading; those retriable answers are retried.
func commit(ctx context.Context, c *kgo.Client, group, topic string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var offsets kadm.Offsets
	offsets.Add(kadm.Offset{Topic: topic, Partition: 0, At: 0, LeaderEpoch: -1})
	for {
		resp, err := kadm.NewClient(c).CommitOffsets(ctx, group, offsets)
		if err == nil {
			err = resp.Error()
		}
		if !kerr.IsRetriable(err) || ctx.Err() != nil {
			return err
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// refusedLogin is nil when the broker refuses the client's
// credential.
func refusedLogin(ctx context.Context, c *kgo.Client) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := c.Ping(ctx)
	if errors.Is(err, kerr.SaslAuthenticationFailed) {
		return nil
	}
	return fmt.Errorf("login not refused: %v", err)
}

func aclsOf(t *testing.T, d *Driver, principal string) []string {
	t.Helper()
	have, err := d.describeACLs(context.Background(), principal)
	if err != nil {
		t.Fatal(err)
	}
	out := describedStrings(have)
	slices.Sort(out)
	return out
}

// eventually retries f for up to 20 s: ACLs and credentials reach
// the broker from the KRaft controller asynchronously.
func eventually(t *testing.T, what string, f func() error) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		err := f()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("%s: %v", what, err)
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}
