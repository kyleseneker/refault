# Security

Please report a vulnerability privately, with *Report a vulnerability* on the repository's **Security** tab, and not in
an issue. Fixes go into the latest release only.

## What the agent may do

The agent runs as root, because the kernel lets only root write to `memory.reclaim`. It has no capabilities, cannot gain
privileges, and its root file system is read-only.

- It can write to the node's whole cgroup hierarchy, which is mounted into it. refault itself writes only to
  `memory.reclaim` of the containers that it measures, but somebody who takes over the agent could change limits or
  freeze containers.
- It can read `/proc/kpagecgroup` and `/proc/kpageflags`, which say for each page of the node which cgroup it belongs to
  and what kind it is, but not what it holds.
- Its service account can list and watch all pods of the cluster.
- `/metrics`, `/healthz` and `/readyz` are open to whoever reaches the pod. The metrics name the measured pods and their
  memory.

## Verify a release

The release workflow signs the image, the chart and the checksums of the files with
[cosign](https://docs.sigstore.dev/cosign/), in every release after v0.1.1. For `VERSION` without the `v`, this verifies
all three:

```sh
identity="https://github.com/kyleseneker/refault/.github/workflows/release.yml@refs/tags/v$VERSION"
issuer=https://token.actions.githubusercontent.com
for image in "refault:v$VERSION" "charts/refault:$VERSION"; do
  cosign verify "ghcr.io/kyleseneker/$image" --certificate-identity "$identity" --certificate-oidc-issuer "$issuer"
done
gh release download "v$VERSION" --repo kyleseneker/refault
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity "$identity" --certificate-oidc-issuer "$issuer"
sha256sum --check checksums.txt
```

`docker buildx imagetools inspect "ghcr.io/kyleseneker/refault:v$VERSION" --format '{{ json .SBOM }}'` lists what is in
the image.
