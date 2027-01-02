# Contributing

You need Go, [golangci-lint](https://golangci-lint.run) 2, and Docker or Podman for the image and the kernel test. Make
takes the first of the two it finds, or the one in `CONTAINER`. The kernel test needs Docker 28 or later, not rootless,
or Podman. `make help` lists all targets.

## Before a pull request

- `make check` lints and requires that the unit tests cover every statement.
- `make test-kernel` measures workloads of known need on the kernel that runs your containers. Run it if you change how
  refault measures.
- `make test-vm KERNEL=v6.12.124 LRU=classic` does the same on another kernel, in a virtual machine. It needs Linux on
  x86, root, QEMU and [virtme-ng](https://github.com/arighi/virtme-ng). CI does so on every longterm and stable series
  that [kernel.org](https://kernel.org/category/releases.html) supports, from 6.6 on with both of the kernel's LRUs.
- `make lint-files` lints the workflows, scripts and Helm chart. It needs [shellcheck](https://www.shellcheck.net) and
  Helm.
- `make test-chart` tests the Helm chart. A new setting also goes into `charts/refault/values.schema.json`, which refuses
  the ones it does not know.
- `make vuln` looks for known vulnerabilities in what refault uses.

Tests are table-driven where there is more than one case, and sit next to the file they test. A change to the
measurement needs a workload in `internal/knownneed` that fails without it, with the need you expect stated in advance.

Commits follow [Conventional Commits](https://www.conventionalcommits.org), in one line. The release notes are made from
them.

## Releases

Pushing a tag such as `v0.1.0` for a commit on main tests it, publishes and signs the image for x86 and Arm and the
[Helm](https://helm.sh) chart, and drafts a GitHub release with [GoReleaser](https://goreleaser.com). Read the draft and
publish it. CI builds the same on every pull request, without publishing or signing.
