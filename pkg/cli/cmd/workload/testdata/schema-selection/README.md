# Schema selection fixture

`helmrelease-v2.json` contains the public
[CRDs-catalog HelmRelease v2 schema](https://github.com/datreeio/CRDs-catalog/blob/27233a506de0085e71c7f9702597806a7f95eb24/helm.toolkit.fluxcd.io/helmrelease_v2.json).
The adjacent `LICENSE` retains that revision's original MIT terms.

The repository formatter normalizes JSON layout. The original download's SHA-256
is `73e96c113f28b430121890e75b5980c3712bda9b7bde223a82149b40b83406bb`.
The fixture and persisted cache must both retain the original JSON tokens:
SHA-256 after Go's `json.Compact` is
`c853417c55e892ae5ea7041629af046477fd70a07485c92fa656fd6dfdb65d38`.
Only insignificant whitespace is removed; schema rules, strings, numeric tokens,
key ordering and duplicate keys remain part of that identity.

The command tests serve this pinned schema through a verified, loopback-only
TLS registry. Built-in misses are real HTTP 404 responses; no invented `null`
schema is put in the cache. This tests schema selection and native validation,
not a claim that every remote reference is available offline.

The Helm render tests select this HelmRelease schema and two more local fixtures.
They require a schema for every resource they validate. The separate schema
selection tests still exercise the registry and cache paths through loopback.

| Fixture                 | Upstream source                                                                                                                                                           | Download SHA-256                                                   |
| ----------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------ |
| `configmap-v1.json`     | [Kubernetes JSON Schema, ConfigMap v1](https://github.com/yannh/kubernetes-json-schema/blob/d1c4696e4196b30341bd6831f1eaead0585ce936/master-standalone/configmap-v1.json) | `ef9bb042a5f6cdf603eaffc93c548678f9863b08421ea6dd6a362eddb1b8d788` |
| `ocirepository-v1.json` | [CRDs-catalog, OCIRepository v1](https://github.com/datreeio/CRDs-catalog/blob/27233a506de0085e71c7f9702597806a7f95eb24/source.toolkit.fluxcd.io/ocirepository_v1.json)   | `880ebb8213431782a7d20061931034f033e5fe545e8e93dd0a6f565a8f79955f` |

The ConfigMap fixture retains its [upstream notice](KUBERNETES-LICENSE) and
[Apache 2.0 license](APACHE-2.0). The OCIRepository fixture uses the same
[catalogue license](LICENSE) as the HelmRelease fixture.
