package main

import (
	_ "embed"
	"fmt"
	"strings"

	bucketyv1 "github.com/Yolean/buckety-controller/pkg/api/v1alpha1"
)

// The workloads' images. All are clients; none is a backing service,
// and none depends on which implementation is behind the backend.
const (
	kafkaImage = "apache/kafka:4.4.0@sha256:833b867a9585a141da455dc2b57431c65cbccb27f11c91f694444cca9f777e0f"
	awsImage   = "public.ecr.aws/aws-cli/aws-cli:2.36.39@sha256:df8b292f3ae0092a2861eb4ad37f46d755ffd082615f99bb404bb0d118e6e1f1"
	mysqlImage = "ghcr.io/yolean/mariadb:10.11.19-jammy@sha256:7f22313fc130a377a44999965bcb0a08dd5b21e8502824c1b864f792f9bc66ab"
	curlImage  = "curlimages/curl:8.17.0@sha256:935d9100e9ba842cdb060de42472c7ca90cfe9a7c96e4dacb55e79e560b3ff40"
)

var (
	//go:embed workloads/prelude.sh
	prelude string
	//go:embed workloads/kadm.sh
	kadmScript string
	//go:embed workloads/s3.sh
	s3Script string
	//go:embed workloads/gcs-emulator.sh
	gcsEmulatorScript string
	//go:embed workloads/mysql.sh
	mysqlScript string
	//go:embed workloads/keycloak.sh
	keycloakScript string
	//go:embed workloads/mail.sh
	mailScript string
)

// envKey is an environment variable of a workload, from a key of the
// access Secret.
type envKey struct {
	env, key string
	optional bool
}

// profile is how the suite tests one backend.
type profile struct {
	image  string
	script string
	env    []envKey
	// role of the accesses that workloads use.
	role bucketyv1.Role
	// name is the spec.name template of the test's Bucketies.
	name     string
	adoption bucketyv1.AdoptionPolicy
	// shared says why accesses share a credential, so that deleting one
	// revokes nothing; empty when each has its own.
	shared string
	// revocable is what status.principalRevocable of an access must
	// be: whether deleting it revokes a credential.
	revocable bool
	// rolesIgnored says why a Reader is not held to reading; empty when
	// it is, and rolesApply false when a role is no question for the
	// driver.
	rolesIgnored string
	rolesApply   bool
	// useSkip says why the resource is not used, empty when it is.
	useSkip string
}

// newProfile derives how to test b, or says why it cannot be tested.
func newProfile(b backend) (*profile, error) {
	p := &profile{role: bucketyv1.RoleReadWrite, name: b.Test.Name}
	name := func(sep string) {
		if p.name == "" {
			p.name = "${namespace}" + sep + "${name}"
		}
	}
	const rolesAdvisory = "the driver does not scope credentials by role (ScopingNotImplemented)"
	switch b.Driver {
	case "kadm":
		name(".")
		p.image, p.script = kafkaImage, kadmScript
		p.env = []envKey{{env: "TOPIC", key: "topic"}, {env: "BOOTSTRAP", key: "bootstrap"}}
		p.rolesApply = true
		if b.Config.SecurityProtocol == "" {
			p.shared = "the backend has no securityProtocol: its Secrets hold no credential"
			p.rolesIgnored = rolesAdvisory
			break
		}
		p.env = append(p.env,
			envKey{env: "USERNAME", key: "username"}, envKey{env: "PASSWORD", key: "password"},
			envKey{env: "MECHANISM", key: "mechanism"}, envKey{env: "SECURITY_PROTOCOL", key: "securityProtocol"},
			envKey{env: "CA_CRT", key: "ca.crt", optional: true})
	case "s3":
		name("-")
		p.image, p.script = awsImage, s3Script
		p.env = s3Env
		p.rolesApply = true
		p.rolesIgnored = rolesAdvisory
		p.shared = "every access gets the backend's own keys"
	case "gcs":
		name("-")
		p.env = s3Env
		p.image, p.script = awsImage, s3Script
		if b.Test.Emulator {
			p.image, p.script = curlImage, gcsEmulatorScript
		}
		p.rolesApply = true
		p.rolesIgnored = rolesAdvisory
		p.shared = "every access gets the backend's own HMAC pair; revoking a service account key (parameters.serviceAccount) is not tested"
		if value(b, "hmac") == "false" {
			p.env = []envKey{{env: "ENDPOINT", key: "endpoint"}, {env: "BUCKET", key: "bucket"}}
			p.useSkip = "the backend's Secrets hold no HMAC pair (hmac: \"false\"), and use with a service account key is not implemented"
		}
	case "mysql":
		prefix := b.Config.NamePrefix
		if prefix == "" {
			prefix = "b_"
		}
		if p.name == "" {
			p.name = prefix + "${namespace}_${name}"
		}
		p.image, p.script = mysqlImage, mysqlScript
		p.env = []envKey{{env: "DB_HOST", key: "host"}, {env: "DB_PORT", key: "port"}, {env: "DATABASE", key: "database"},
			{env: "USERNAME", key: "username"}, {env: "MYSQL_PWD", key: "password"}}
		p.rolesApply = true
	case "keycloak":
		name("-")
		p.role = bucketyv1.RoleReader
		p.image, p.script = curlImage, keycloakScript
		p.env = []envKey{{env: "ISSUER", key: "issuer"}, {env: "REALM", key: "realm"}, {env: "CLIENT_ID", key: "clientId"},
			{env: "CLIENT_SECRET", key: "clientSecret"}, {env: "CA_CRT", key: "ca.crt", optional: true}}
		p.shared = "the secret is the realm client's, shared by every access that names it"
	case "mailbridge", "sendgrid":
		name("-")
		p.role = bucketyv1.RoleWriter
		p.image, p.script = curlImage, mailScript
		p.env = []envKey{{env: "MAILBOX", key: "mailbox"}, {env: "ENDPOINT", key: "endpoint"}, {env: "API_KEY", key: "apiKey"},
			{env: "CA_CRT", key: "ca.crt", optional: true}}
		if b.Driver == "sendgrid" {
			p.shared = "every access gets the cluster's SendGrid key"
			if b.Test.MailTo == "" {
				p.useSkip = "sending is not tested: SendGrid documents no call that checks a key without sending mail, and no mailTo is configured"
			}
		}
		if lp := b.Config.LocalPart; lp != nil && len(lp.Enum) > 0 && b.Test.Name == "" {
			// The address may be in use, and holds no state of its own.
			p.name, p.adoption = lp.Enum[0], bucketyv1.AdoptionAdopt
		}
	default:
		return nil, fmt.Errorf("the suite has no workload for driver %q", b.Driver)
	}
	// A gcs service account key is revoked, though the pair next to it,
	// which the workload uses, is not.
	p.revocable = p.shared == "" || b.Driver == "gcs" && value(b, "serviceAccount") != ""
	if b.Test.Name == "" && p.adoption == "" && b.AllowedNamePrefixes != nil && len(*b.AllowedNamePrefixes) > 0 {
		p.name = prefixedName(*b.AllowedNamePrefixes)
	}
	return p, nil
}

var s3Env = []envKey{{env: "ENDPOINT", key: "endpoint"}, {env: "BUCKET", key: "bucket"},
	{env: "ACCESS_KEY_ID", key: "accessKeyID"}, {env: "SECRET_ACCESS_KEY", key: "secretAccessKey"},
	{env: "REGION", key: "region", optional: true}}

// value is the effective Buckety parameter key on b.
func value(b backend, key string) string {
	if v, ok := b.Test.Parameters[key]; ok {
		return v
	}
	return b.Parameters[key]
}

// prefixedName is a name template within a backend's
// allowedNamePrefixes, whose templates spec.name can use verbatim. A
// prefix with the namespace makes names unique by itself.
func prefixedName(prefixes []string) string {
	for _, p := range prefixes {
		if strings.Contains(p, "${namespace}") {
			return p + "${name}"
		}
	}
	return prefixes[0] + "${namespace}-${name}"
}
