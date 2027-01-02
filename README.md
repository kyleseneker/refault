# refault

[![CI](https://github.com/kyleseneker/refault/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/kyleseneker/refault/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

refault measures how much memory a Kubernetes pod needs. It takes some of the pod's page cache away and counts what the
pod reads back. The kernel calls data that comes back a refault.

Kubernetes sizes and evicts pods by the *working set*: memory in use minus `inactive_file`. That figure depends on how
a process reads its files and on the kernel's page-reclaim code, not only on what the process needs. Some pods that need
the same 100 MiB of cache on top of their heap, in MiB:

| Pod | In use | Working set | refault | True need |
|---|---|---|---|---|
| reads its files | 353 | 53 | 153 | 154 |
| maps its files | 354 | 354 | 154 | 154 |
| holds 150 of heap it never uses again | 503 | 203 | 303 | 304 |
| streams 4 MiB/s of new data | 353 | 53 | 167, of which 68 uncertain | 154 |

Under a steady load, refault's figure plus 15% also worked as the memory limit of PostgreSQL, Prometheus and Redis. See
[all results](docs/results.md).

> **Status:** early. It has been tested on Linux 6.1 to 7.4 on x86 and 6.15 on Arm, but not in production. Read the
> [limits](docs/limits.md) before you rely on a figure.

## Install

The nodes need cgroup v2 with `memory.reclaim`, and pressure accounting. `memory.reclaim` came with Linux 5.19. RHEL 9.2
has it in its 5.14 too, but Ubuntu 22.04 does not in its 5.15. Nodes with swap need Linux 6.11. Some distributions, such
as CentOS Stream 9 and 10, have pressure accounting off unless the kernel boots with `psi=1`. CI measures workloads of
known need on every longterm and stable series that [kernel.org](https://kernel.org/category/releases.html) supports. It
installs and upgrades the chart on the three newest Kubernetes versions that [k3s](https://k3s.io) has.

```console
$ helm install refault oci://ghcr.io/kyleseneker/charts/refault --namespace refault --create-namespace
```

Or without Helm:

```console
$ kubectl apply -f https://github.com/kyleseneker/refault/releases/latest/download/refault.yaml
```

The agent mounts the node's cgroup hierarchy. If your cluster enforces
[Pod Security Standards](https://kubernetes.io/docs/concepts/security/pod-security-standards/), only the `privileged`
level allows that, so label the namespace `refault` with `pod-security.kubernetes.io/enforce=privileged`. The plain
manifest does so itself.

[values.yaml](charts/refault/values.yaml) lists the settings. The agent runs on every Linux node that has no taints, and
on others if you set `tolerations`. It is root but without capabilities, and writes only to `memory.reclaim`.
[SECURITY.md](SECURITY.md) says what it may do, and how to verify a release.

## Measure pods

```console
$ kubectl label pod my-pod refault/measure=true
```

The first measurement begins five minutes after the start of a container and takes 1 to 40 minutes. More follow, at
first soon and later an hour apart. To size from the figures, take the highest over time:

```promql
max by (namespace, pod, container) (max_over_time(refault_container_need_bytes[7d])) * 1.15
  unless on (namespace, pod, container) (
    max_over_time(refault_container_result{result="constrained"}[7d])
    unless on (namespace, pod, container) refault_container_result{result!="constrained"})
```

This leaves out a container that was short of memory at some time in those seven days, unless it has another result by
now. It needs more than it had, but by how much is not known until it has been measured with a higher limit. Even then
it is left out while it has no result, because its pod is gone or the agent has restarted. `unsettled` figures do count,
and can make the result too high.

| Metric | Meaning |
|---|---|
| `refault_container_need_bytes` | What the container needs: its fixed memory now and its measured cache. Missing if it is `constrained` |
| `refault_container_need_slack_bytes` | Part of the need that could not be tested. The true need may be lower by up to this |
| `refault_container_need_slack_part_bytes` | The same by `part`: `mapped` for mapped files that no eviction reached, `new` for new data that has not had its turn, `room` for a burst that has come and gone |
| `refault_container_result` | `settled`, `unsettled` (the need is a high estimate) or `constrained` (the container needs more than it has) |
| `refault_container_returned_bytes_total` | What measuring cost the container: data it had to read again |

All are per `namespace`, `pod` and `container`, and `/metrics` on port 9743 describes the rest. The pods carry the
`prometheus.io/scrape` annotations. For the Prometheus Operator, set `podMonitor.enabled=true`. If these labels name the
agent instead, and the container is in `exported_container`, Prometheus needs `honor_labels: true` for this job.

## Measure one cgroup

Without Kubernetes, as root on the machine:

```console
$ curl -fsSL https://github.com/kyleseneker/refault/releases/latest/download/refault_linux_amd64.tar.gz | tar -xz refault
$ sudo ./refault measure /sys/fs/cgroup/system.slice/postgresql.service
```

It takes 1 to 40 minutes. `-horizon 10s` is faster and counts anything unused for 10 seconds, instead of a minute, as
not needed. `-json` prints bytes for scripts.

## Documentation

- [How it works](docs/how-it-works.md), when it measures, and what that costs a container
- [Limits](docs/limits.md): what can come out wrong
- [Test results](docs/results.md)
- [Contributing](CONTRIBUTING.md) and [security](SECURITY.md)

## Related work

The feedback loop comes from Meta's [Senpai](https://github.com/facebookincubator/senpai) and
[TMO](https://www.cs.cmu.edu/~dskarlat/publications/tmo_asplos22.pdf), which free memory continuously.
[Katalyst](https://github.com/kubewharf/katalyst-core), [ebb](https://github.com/rogercoll/ebb) and
[mem-density](https://github.com/chikato222/mem-density) do that for containers. refault measures, reports a number to
size by, and stops.

## License

[Apache 2.0](LICENSE)
