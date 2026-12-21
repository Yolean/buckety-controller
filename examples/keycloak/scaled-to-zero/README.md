# keycloak / scaled-to-zero

**Scenario:** SPEC.md, End-to-end coverage #5, for the `keycloak`
driver: after the access Secret is minted the controller is scaled
to zero, and a consumer Job still gets a token from the realm by
client credentials grant, using only the Secret. The operator is
off the data path: Keycloak issues tokens, the controller only
made the realm and copied the client's secret.
