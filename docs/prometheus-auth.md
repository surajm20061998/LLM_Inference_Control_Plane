# Secured Prometheus queries

Set the provider under `spec.rollout.canary.analysis.provider`, `spec.autoscaling.provider`, or both. The controller reads credential and TLS keys from Secrets in the ModelDeployment namespace.

```yaml
provider:
  address: https://prometheus.monitoring.svc:9090
  timeout: 10s
  authorization:
    credentialsSecretRef:
      name: llmcp-prometheus
      key: token
  tlsConfig:
    caSecretRef:
      name: llmcp-prometheus
      key: ca.crt
```

For basic authentication, use `basicAuth.usernameSecretRef` and `basicAuth.passwordSecretRef` in place of `authorization`. Add `tlsConfig.certSecretRef` and `tlsConfig.keySecretRef` together for client certificate authentication. Without a custom CA, the client uses system roots. The endpoint hostname is verified by default. Set `tlsConfig.serverName` when the certificate names a different DNS host.

HTTPS is required with authentication or custom TLS. Use the final backend URL because secured queries refuse redirects. Configure namespace admission and egress policy to restrict the Prometheus endpoints and credential references users can select, particularly when multiple teams can write ModelDeployments in a namespace.

## Grant read access

The default controller role leaves Secret access to the administrator. Create this Role and RoleBinding in the ModelDeployment namespace and adjust the controller ServiceAccount for your installation.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: llmcp-prometheus-secrets
  namespace: inference
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["llmcp-prometheus"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: llmcp-prometheus-secrets
  namespace: inference
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: llmcp-prometheus-secrets
subjects:
  - kind: ServiceAccount
    name: llmcp-controller-manager
    namespace: llmcp-system
```

Rotate credentials by updating the Secret. A subsequent canary analysis or autoscaling pass reads the new values without a manager restart. An unreadable Secret, failed TLS handshake, or rejected request produces a provider error. Autoscaling holds capacity when evidence is unavailable. A canary holds until its metric scope is ready and uses its configured provider-error limit during analysis. These fields configure outbound Prometheus queries. Configure Prometheus scrape credentials separately.

For the Prometheus server's web configuration, see [Prometheus HTTPS and authentication](https://prometheus.io/docs/prometheus/latest/configuration/https/). The [Kind verification record](implementation-status.md#2026-12-04-secured-prometheus-evidence) covers basic authentication and client certificate rotation.
