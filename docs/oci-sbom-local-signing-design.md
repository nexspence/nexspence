# Design: OCI SBOM generation and local signing

## Goal and scope

Provide administrators an explicit way to generate an SBOM for a hosted OCI image and to sign that image with a locally managed key. Store each result as an OCI 1.1 artifact referrer bound to the immutable digest of the subject manifest. The feature includes bounded Syft execution, server configuration, API endpoints, Browse actions, and operator documentation.

Image upload/push does not invoke either operation. The implementation does not add keyless signing, a transparency-log dependency, signature enforcement, or signing for non-OCI formats.

## Contract

- SBOM formats: SPDX JSON by default; SPDX JSON and CycloneDX JSON are selectable.
- SBOM generation: synchronous, administrator-only, with configured timeout and maximum output size. Syft is supplied by the operator. Registry credentials are inherited from Nexspence registry configuration and passed to Syft through its supported environment variables.
- Image reference: resolve the requested tag once, then use the stored manifest digest for scanning/signing and for the OCI artifact `subject`.
- Artifact publication: include explicit OCI `artifactType` and `subject`; publish content/config before the manifest and register the referrer only after manifest storage succeeds. Only hosted OCI repositories are writable targets.
- Signing: use Cosign-compatible simple-signing payload and signature annotation in an OCI 1.1 referrer. Read an encrypted or unencrypted PEM private key from a server-local configured path; never accept private key material from an API request. Rotation is replacing the file and restarting the service.
- Readiness: `GET /api/v1/security/sbom` exposes Syft status and a signing-ready boolean. It does not expose key path, bytes, or password.
- Actions: `POST /api/v1/browse/repositories/{repository}/oci-sbom` accepts `imageName`, `reference`, and optional `format`; `POST /api/v1/browse/repositories/{repository}/oci-signature` accepts `imageName` and `reference`. Both require administrator authorization and return artifact and subject digests after successful publication.
- UI: show actions only for an administrator viewing an image in a hosted OCI repository. Disable actions while pending or unavailable, report failures/readiness, and refresh referrers after publication.

## Configuration

The `sbom` config section defaults to disabled, Syft binary `syft`, timeout `10m`, output cap `67108864` bytes, and `spdx-json`. Signing defaults to disabled with no key path. Encrypted-key password can be set with `NEXSPENCE_SBOM_SIGNING_PASSWORD` or the static config value. File permissions must deny group/world access.

The application has no mutable configuration API. Key paths and passwords are static server configuration; rotation requires restart. Only readiness booleans are exposed over HTTP.

## Acceptance criteria

1. SBOM and signature artifacts are retrievable and discoverable through the OCI referrers browse API, and each artifact is linked to the resolved immutable subject digest.
2. Failures in authorization, target validation, Syft, key loading, timeout, output limit, or publication do not return success or expose private values.
3. The UI presents on-demand actions only for eligible hosted image manifests and makes operation/readiness state visible.
4. Push behavior and existing vulnerability scan behavior remain unchanged.
5. Go API/service/OCI/config tests, frontend tests, build, and lint pass.

## Implementation notes

The implementation is in `internal/service/sbom_service.go`, `internal/service/signing_service.go`, `internal/formats/oci/artifact.go`, `internal/api/handlers/sbom.go`, and the Browse page. See [operator setup and troubleshooting](oci-sbom-signing.md) for the deployment procedure. The working Superpowers task plan and detailed TDD ledger are retained in the local `docs/superpowers/` and `.superpowers/` directories, which this repository ignores.
