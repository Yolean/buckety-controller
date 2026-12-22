// gen-cr-schemas emits standalone whole-document JSON schemas for
// Buckety and BucketyAccess into schema/, for yaml-language-server
// annotations on CR files (the kubernetes-json-schema pattern).
//
// The CRD yamls stay the source of truth for the CR shape; the
// per-driver and per-family parameters schemas stay the source of
// truth for spec.parameters. This generator only composes them, so
// the suffixed outputs form a specialize/generalize hierarchy a
// maintainer walks by switching the URL:
//
//	buckety.schema.json               any driver, parameters unconstrained
//	buckety-blobstore.schema.json     family-common parameters only (portable CR)
//	buckety-gcs.schema.json           full gcs driver parameters
//	buckety-s3.schema.json            full s3 driver parameters
//	buckety-kadm.schema.json          kadm driver parameters (no family)
//	buckety-mysql.schema.json         mysql driver parameters (no family)
//	buckety-keycloak.schema.json      keycloak driver parameters (no family)
//	buckety-mail.schema.json          mail family parameters (none; mailbridge, sendgrid)
//	bucketyaccess.schema.json         any driver, parameters unconstrained
//	bucketyaccess-kadm.schema.json    kadm driver access parameters
//	bucketyaccess-keycloak.schema.json keycloak driver access parameters
//
// Run via `go run ./scripts/gen-cr-schemas` from the repo root; CI
// asserts the output is committed (git diff --exit-code -- schema/).
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	yaml "sigs.k8s.io/yaml"
)

const rawBase = "https://raw.githubusercontent.com/Yolean/buckety-controller/main/schema/"

type doc = map[string]interface{}

func main() {
	bucketySpec, bucketyStatus := crdSchema("deploy/kustomize/crd/buckety.yaml")
	accessSpec, accessStatus := crdSchema("deploy/kustomize/crd/bucketyaccess.yaml")

	variants := []struct {
		suffix     string
		paramsFile string
		desc       string
	}{
		{"", "",
			"Standalone editor schema for a Buckety against any backend. spec.parameters is unconstrained at this level; SPECIALIZE by switching the $schema URL suffix: buckety-blobstore (portable across bucket backends), buckety-gcs, buckety-s3, buckety-kadm, buckety-mysql, buckety-keycloak, buckety-mail."},
		// "blobstore" is the user-facing name of the object-store
		// driver family (pkg/drivers/objectstore) - it matches how
		// consumers talk about these resources (blobs namespaces
		// etc), while the family package keeps the SPEC term.
		{"blobstore", "pkg/drivers/objectstore/schema/v0.1/parameters.schema.json",
			"Standalone editor schema for a Buckety carrying only object-store family-common parameters, provisionable on any bucket backend (gcs, s3) - see SPEC.md \"Driver families\". SPECIALIZE to buckety-gcs or buckety-s3 for driver-specific parameters; GENERALIZE to buckety for no parameter constraints."},
		{"gcs", "pkg/drivers/gcs/schema/v0.2/parameters.schema.json",
			"Standalone editor schema for a Buckety whose backend resolves to the gcs driver. GENERALIZE to buckety-blobstore to keep the resource portable across bucket backends, or to buckety for no parameter constraints."},
		{"s3", "pkg/drivers/s3/schema/v0.1/parameters.schema.json",
			"Standalone editor schema for a Buckety whose backend resolves to the s3 driver. GENERALIZE to buckety-blobstore to keep the resource portable across bucket backends, or to buckety for no parameter constraints."},
		{"kadm", "pkg/drivers/kadm/schema/v0.2/parameters.schema.json",
			"Standalone editor schema for a Buckety whose backend resolves to the kadm driver. kadm is deliberately not in a driver family (families are per service kind); GENERALIZE to buckety for no parameter constraints."},
		{"mysql", "pkg/drivers/mysql/schema/v0.1/parameters.schema.json",
			"Standalone editor schema for a Buckety whose backend resolves to the mysql driver (a MariaDB/MySQL database). mysql is not in a driver family; GENERALIZE to buckety for no parameter constraints. spec.name must resolve to a name starting with the backend's namePrefix, e.g. b_${namespace}_${name}; admission enforces it."},
		{"keycloak", "pkg/drivers/keycloak/schema/v0.1/parameters.schema.json",
			"Standalone editor schema for a Buckety whose backend resolves to the keycloak driver (a Keycloak realm made from platform snippets). keycloak is not in a driver family; GENERALIZE to buckety for no parameter constraints. Keys the backend declares for its snippets are checked at admission against the declaration, which this schema cannot see."},
		// The mail family's drivers (mailbridge, sendgrid) take no
		// parameters of their own, so the family rung is the only
		// one: there is nothing to specialize to.
		{"mail", "pkg/drivers/mail/schema/v0.1/parameters.schema.json",
			"Standalone editor schema for a Buckety whose backend resolves to a driver of the mail family (mailbridge, sendgrid): a sender, whose local part is spec.name (default metadata.name) and whose domain is the backend's. The mail drivers take no parameters, so the same Buckety provisions on either; see docs/mail.md. GENERALIZE to buckety for no parameter constraints."},
	}

	must(os.MkdirAll("schema", 0o755))
	for _, v := range variants {
		spec := deepCopy(bucketySpec)
		if v.paramsFile != "" {
			params := loadJSON(v.paramsFile)
			delete(params, "$schema")
			spec["properties"].(doc)["parameters"] = params
		}
		name := "buckety"
		title := "Buckety (any driver)"
		if v.suffix != "" {
			name += "-" + v.suffix
			title = "Buckety (" + v.suffix + ")"
		}
		write("schema/"+name+".schema.json",
			wrap(name, title, v.desc, "Buckety", spec, deepCopy(bucketyStatus)))
	}
	write("schema/bucketyaccess.schema.json",
		wrap("bucketyaccess", "BucketyAccess",
			"Standalone editor schema for a BucketyAccess. Driver-specific spec.parameters validation happens at admission; this schema leaves it unconstrained. SPECIALIZE by switching the $schema URL suffix: bucketyaccess-kadm, bucketyaccess-keycloak.",
			"BucketyAccess", deepCopy(accessSpec), deepCopy(accessStatus)))
	kadmAccess := deepCopy(accessSpec)
	params := loadJSON("pkg/drivers/kadm/schema/v0.2/access-parameters.schema.json")
	delete(params, "$schema")
	kadmAccess["properties"].(doc)["parameters"] = params
	write("schema/bucketyaccess-kadm.schema.json",
		wrap("bucketyaccess-kadm", "BucketyAccess (kadm)",
			"Standalone editor schema for a BucketyAccess whose Buckety's backend resolves to the kadm driver. Admission also checks that consumerGroupPrefix starts with the access's namespace and a dot, and requires one for Reader and ReadWrite on a backend with per-access credentials. GENERALIZE to bucketyaccess for no parameter constraints.",
			"BucketyAccess", kadmAccess, deepCopy(accessStatus)))
	keycloakAccess := deepCopy(accessSpec)
	params = loadJSON("pkg/drivers/keycloak/schema/v0.1/access-parameters.schema.json")
	delete(params, "$schema")
	keycloakAccess["properties"].(doc)["parameters"] = params
	write("schema/bucketyaccess-keycloak.schema.json",
		wrap("bucketyaccess-keycloak", "BucketyAccess (keycloak)",
			"Standalone editor schema for a BucketyAccess whose Buckety's backend resolves to the keycloak driver: the access reads the secret of a confidential client the Buckety's snippets define. Admission also requires spec.role Reader. GENERALIZE to bucketyaccess for no parameter constraints.",
			"BucketyAccess", keycloakAccess, deepCopy(accessStatus)))
}

// crdSchema extracts the served version's spec and status schemas
// from a CRD manifest, with Kubernetes-only extensions stripped.
func crdSchema(path string) (spec, status doc) {
	raw, err := os.ReadFile(path)
	must(err)
	var crd doc
	must(yaml.Unmarshal(raw, &crd))
	versions := crd["spec"].(doc)["versions"].([]interface{})
	root := versions[0].(doc)["schema"].(doc)["openAPIV3Schema"].(doc)
	stripKubernetesExtensions(root)
	props := root["properties"].(doc)
	return props["spec"].(doc), props["status"].(doc)
}

// stripKubernetesExtensions removes x-kubernetes-* keys (CEL
// validations, list-type hints, preserve-unknown-fields) that are
// not JSON Schema and would be dead weight in an editor schema.
func stripKubernetesExtensions(m doc) {
	for k, v := range m {
		if strings.HasPrefix(k, "x-kubernetes-") {
			delete(m, k)
			continue
		}
		switch t := v.(type) {
		case doc:
			stripKubernetesExtensions(t)
		case []interface{}:
			for _, e := range t {
				if em, ok := e.(doc); ok {
					stripKubernetesExtensions(em)
				}
			}
		}
	}
}

func wrap(name, title, description, kind string, spec, status doc) doc {
	return doc{
		"$schema":     "http://json-schema.org/draft-07/schema#",
		"$id":         rawBase + name + ".schema.json",
		"title":       title,
		"description": description,
		"type":        "object",
		"required":    []string{"apiVersion", "kind", "metadata", "spec"},
		"properties": doc{
			"apiVersion": doc{"type": "string", "enum": []string{"buckety.yolean.se/v1alpha1"}},
			"kind":       doc{"type": "string", "enum": []string{kind}},
			"metadata": doc{
				"type":     "object",
				"required": []string{"name"},
				"properties": doc{
					"name":        doc{"type": "string"},
					"namespace":   doc{"type": "string"},
					"labels":      doc{"type": "object", "additionalProperties": doc{"type": "string"}},
					"annotations": doc{"type": "object", "additionalProperties": doc{"type": "string"}},
				},
			},
			"spec":   spec,
			"status": status,
		},
	}
}

func loadJSON(path string) doc {
	raw, err := os.ReadFile(path)
	must(err)
	var m doc
	must(json.Unmarshal(raw, &m))
	return m
}

func deepCopy(m doc) doc {
	raw, err := json.Marshal(m)
	must(err)
	var out doc
	must(json.Unmarshal(raw, &out))
	return out
}

func write(path string, m doc) {
	raw, err := json.MarshalIndent(m, "", "  ")
	must(err)
	must(os.WriteFile(path, append(raw, '\n'), 0o644))
	fmt.Println("wrote", path)
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
