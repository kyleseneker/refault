# inseam

inseam measures how much memory a pod needs, by taking a little away and counting what comes back.

Kubernetes sizes and evicts pods by the *working set*: memory in use minus `inactive_file`. That figure depends on how
a process reads its files and on the kernel's page-reclaim code, not only on what the process needs. These pods all
need the same 100 MiB of page cache on top of their heap (Linux 6.15, sizes in MiB):

| Pod | In use | Working set | inseam | True need |
|---|---|---|---|---|
| reads its files | 353 | 53 | 153 | 154 |
| reads them twice at the start | 354 | 54 | 153 | 154 |
| maps its files | 354 | 354 | 154 | 154 |
| reads hot files, maps cold ones | 354 | 254 | 154 | 154 |
| maps hot files, reads cold ones | 354 | 154 | 153 | 154 |
| holds 150 of heap it never uses again | 504 | 204 | 303 | 304 |
| streams 4 MiB/s of new data | 353 | 53 | 164 | 154 |
| is short of memory | 89 | 52 | "constrained" | 154 |

With inseam's figure plus 10% as its memory limit, each of the first seven ran without reading anything back. At 20%
below it, each re-read more than 20 MiB/s. True need is heap, hot data and about 4 MiB for the process itself. `make test-kernel`
repeats the measurement on your kernel in about a minute.

## Status

Early. It has been tested with synthetic workloads on one kernel (6.15, arm64, multi-generational LRU) and on a one-node
[kind](https://kind.sigs.k8s.io) cluster (Kubernetes 1.37, containerd), where the manifest below ran as it is and every
pod settled within 2 MiB of its need or, when streaming, 11. It has not run with swap, on nodes that enforce SELinux or
AppArmor on containers, or with production workloads.

## Measure one cgroup

Needs Linux 5.19 with cgroup v2, and root to write to `memory.reclaim`.

```console
$ make build
$ sudo bin/inseam measure /sys/fs/cgroup/system.slice/postgresql.service
```

It takes 10 to 40 minutes with the default horizon of one minute. `-horizon 10s` is faster and counts anything unused
for 10 seconds as not needed. `-json` prints bytes for scripts.

## Measure pods

```console
$ make image IMAGE=registry.example.com/inseam:dev PLATFORM=linux/amd64
$ docker push registry.example.com/inseam:dev    # and set this name in deploy/inseam.yaml
$ kubectl apply -f deploy/inseam.yaml
$ kubectl label pod my-pod inseam/measure=true
```

The agent measures labelled pods every hour, at most four containers per node at once, and stops while the node itself
is short of memory. It runs as root without capabilities, and writes only to `memory.reclaim`. A node that enforces
SELinux or AppArmor on host paths may need an exception.

| Metric | Meaning |
|---|---|
| `inseam_container_need_bytes` | What the container needs: its fixed memory now and its measured cache |
| `inseam_container_need_slack_bytes` | Part of the need that could not be tested. The true need may be lower by up to this |
| `inseam_container_result` | `settled`, `unsettled` (use kept changing, the need is a high estimate) or `constrained` (needs more than it has: raise its limit and measure again) |
| `inseam_container_returned_bytes_total` | What measuring cost the container: data it had to read again |

Heap changes between measurements, so size from the highest value over time:

```promql
max_over_time(inseam_container_need_bytes[7d]) * 1.15
```

All metrics are per `namespace`, `pod` and `container`, and `/metrics` describes the rest. The pods carry the
`prometheus.io/scrape` annotations. With the Prometheus Operator, point a PodMonitor at the port `metrics`.

## How it works

1. Watch the container for one horizon. If it is already re-reading evicted data, it is short of memory: report that
   and leave it alone.
2. Evict a share of its page cache through `memory.reclaim`, wait one horizon, and compare what came back with what
   the cache lost.
3. If little came back, the evicted data was cold. Evict more. If most came back, evict less.
4. After three rounds in a row in which most came back, the cache that is left is what the container uses.

The need is that cache plus everything the kernel cannot take back without swap: heap, shared memory and its own
structures. Unused heap counts as needed, because a limit that ignores it gets the container killed.

Newer kernels evict hot files used through `read()` before cold mapped ones. Small steps never reach the cold data
then, so inseam evicts everything in front of it once, if that is within `-burst` (128 MiB). If it is not, the
untested part is reported as slack.

## What it costs

Measuring makes the container read some of its hot data again: between a third and 2.5 times its needed cache per
measurement in these tests. The most was for mapped files and for the case that needs a burst. A round stops evicting
when stall time for memory or IO rises by more than 5%. inseam never changes a limit, never kills anything and never asks for heap to be swapped out.

## Limits

- The need covers data used within the horizon. A job that runs once an hour needs more than its measurement says.
- Page cache is charged to the first container that reads a file. A shared file counts for that one only.
- On a node with swap, a kernel before 6.11 cannot be told to spare the heap, and inseam refuses to measure.

## Related work

The feedback loop comes from Meta's [Senpai](https://github.com/facebookincubator/senpai) and
[TMO](https://www.cs.cmu.edu/~dskarlat/publications/tmo_asplos22.pdf), which free memory continuously.
[Katalyst](https://github.com/kubewharf/katalyst-core), [ebb](https://github.com/rogercoll/ebb) and
[mem-density](https://github.com/chikato222/mem-density) do that for containers. inseam measures, reports a number to
size by, and stops.

## Development

`make check` lints and requires full unit-test coverage. `make help` lists the rest.

The image and `make test-kernel` need Docker or Podman. Make takes the first it finds, or the one in `CONTAINER`. The
kernel test needs Docker 28 or later, not rootless, or Podman.

## License

[Apache 2.0](LICENSE)
