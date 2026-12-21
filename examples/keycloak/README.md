# keycloak driver examples

Keycloak realms as `Buckety`, an OpenID client's secret as
`BucketyAccess`. The design and the decisions are in
[`docs/keycloak.md`](../../docs/keycloak.md); this page is the setup.

| Path | What |
| --- | --- |
| `buckety-controller.yaml` | the backend config: in-cluster `url`, the controller's client from env, `caSecret`, `issuerBaseUrl`, the snippets ConfigMap and two declared parameters |
| `controller-env-patch.yaml` | the controller Deployment env the config reads |
| `platform/` | the snippets ConfigMap `realm-snippets` (`platform/snippets/`) and a Role with `get` on that one ConfigMap, for the controller's service account |
| `happy-path/` | a Buckety for a realm with two features, and a BucketyAccess for its OpenID client (`role: Reader`, `clientId: ${name}-openid`); the e2e scenario |

## 1. The controller's client in the master realm

A confidential client with a service account, whose only role is the
master realm's `create-realm`, and (Keycloak 26.8 and later) the
client scope `kc-admin-api` as a default scope. The e2e bootstrap
Job, `test/e2e/backing-services/keycloak/bootstrap-job.yaml`, makes
one with `kcadm.sh`. Put its id and secret in a Secret
`keycloak-buckety` (keys `client-id`, `client-secret`) in the
controller's namespace.

## 2. Snippets and RBAC

```sh
kubectl apply -k examples/keycloak/platform
```

Edit `platform/snippets/` for the site: `base.json` and
`secure.json` are realm snippets, `20-oauth2-proxy.json` and
`90-support-user.json` feature snippets. The controller re-reads the
ConfigMap within a minute of a change; existing realms are not
changed by it (the `SnippetDrift` condition shows where they differ).

## 3. The backend

Merge `buckety-controller.yaml` into the controller's config and
`controller-env-patch.yaml` into its Deployment, then restart it.

## 4. A realm and its client

```sh
kubectl -n tenant1 apply -f examples/keycloak/happy-path/buckety.yaml -f examples/keycloak/happy-path/access.yaml
```

The scenario's `spec.backend` is `keycloak`, the e2e backend
(`test/e2e/configs/keycloak.yaml`); with the config above it is
`site-realms`. The Secret `shop-openid` gets `realm`, `issuer`, `clientId` and
`clientSecret` (and `ca.crt` with `caSecret`).
