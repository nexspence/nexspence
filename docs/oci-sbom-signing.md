# OCI SBOM generation and local image signing

The feature contract and implementation decisions are documented in the [design spec](oci-sbom-local-signing-design.md).

Nexspence can generate an SBOM for a stored hosted Docker/OCI image and attach it as an OCI 1.1 referrer. An administrator can also sign the selected image with a locally configured Cosign-compatible PEM key. These operations are explicit and on demand; image pushes never trigger them.

## Configure

Install Syft on the Nexspence server and make it available at the configured path. The feature is disabled by default:

```yaml
sbom:
  enabled: true
  syft:
    bin: /usr/local/bin/syft
  timeout: 10m
  max_output_bytes: 67108864
  default_format: spdx-json
  signing:
    enabled: true
    private_key_path: /run/secrets/cosign.key
    password: "" # set NEXSPENCE_SBOM_SIGNING_PASSWORD for an encrypted key
```

Supported Syft output formats are `spdx-json` (default) and `cyclonedx-json`. Set `default_format` to choose the UI/API default; API callers may explicitly choose either format. Syft runs with a bounded timeout and output size. Syft pulls from this instance with the bootstrap administrator credentials: `bootstrap.admin_username` and `bootstrap.admin_password` are handed to Syft through its registry-auth environment variables (`SYFT_REGISTRY_AUTH_USERNAME` and `SYFT_REGISTRY_AUTH_PASSWORD`), the same credentials the Trivy scanner uses.

Signing accepts Cosign-compatible PEM private keys, including encrypted keys when their password is supplied through `NEXSPENCE_SBOM_SIGNING_PASSWORD` (or `sbom.signing.password`). Protect the file with owner-only permissions (for example mode `0600`); in Kubernetes, mount a Secret with a restrictive `defaultMode`. Nexspence reads the key from disk and does not return it through the API. To rotate a key, replace the mounted/file key and restart Nexspence so the signing readiness probe reloads it. Keep old public keys available to verification clients for signatures produced before rotation.

`sbom.enabled` is the master switch of the section: with it off, neither SBOM generation nor signing is available, whatever the sub-switches say. SBOM generation needs `sbom.enabled` and a working Syft binary. Signing needs `sbom.enabled` as well as the sub-switch `sbom.signing.enabled` and a readable valid key — the sub-switch arms the signer inside the section, it does not open the section. The admin status endpoint reports readiness without returning key contents. Disabled or unavailable tools do not prevent the registry from serving images.

## Use

In Browse, select a hosted OCI image manifest/tag. Administrators see **Generate SBOM** and **Sign image** when the corresponding local capability is ready. The generated SPDX or CycloneDX document and the signature are published as referrer artifacts attached to the manifest digest resolved when the action starts. If the tag later moves, the artifact remains bound to the original immutable digest.

The API operations are admin-only:

* `GET /api/v1/security/sbom` — Syft and signing readiness (`syft` status and `signingReady` boolean).
* `POST /api/v1/browse/repositories/{repository}/oci-sbom` — JSON `{ "imageName": "team/app", "reference": "1.2.3", "format": "spdx-json" }`; `format` is optional and may be `spdx-json` or `cyclonedx-json`.
* `POST /api/v1/browse/repositories/{repository}/oci-signature` — JSON `{ "imageName": "team/app", "reference": "1.2.3" }`.

Successful POST responses include `artifactDigest`, `subjectDigest`, and (for SBOMs) `format`. Artifacts are discoverable through the existing OCI referrers endpoint and standard registry clients that support OCI 1.1 referrers. The signature uses Cosign's simple-signing payload convention and the `dev.cosignproject.cosign/signature` layer annotation. No keyless identity, network transparency log, or hosted signing service is involved.

## Troubleshooting

* **SBOM controls are unavailable:** check `sbom.enabled`, `sbom.syft.bin`, executable permissions, and that the configured Syft version runs on the host. The status endpoint includes a concise readiness message.
* **Signing controls are unavailable:** check `sbom.enabled` and `sbom.signing.enabled`, the mounted PEM path, file permissions, and password for encrypted keys. The status endpoint only exposes a readiness boolean.
* **Generation times out or exceeds the limit:** review `sbom.timeout` and `sbom.max_output_bytes`; address slow/unreachable registries and Syft registry credentials before increasing limits.
* **Artifact not listed:** confirm the target is a hosted OCI repository and that its registry storage supports OCI 1.1 referrers. Check the action response and server logs for publication errors; successful responses are returned only after publication completes.
* **Verification after key rotation:** verify with the public key corresponding to the key that signed that particular referrer. Rotation does not rewrite prior signatures.
