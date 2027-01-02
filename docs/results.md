# Test results

## Workloads of known need

Kubernetes sizes and evicts pods by the *working set*: memory in use minus `inactive_file`. That figure depends on how
a process reads its files and on the kernel's page-reclaim code, not only on what the process needs. These pods all
need the same 100 MiB of page cache on top of their heap (Linux 6.15, sizes in MiB):

| Pod | In use | Working set | refault | True need |
|---|---|---|---|---|
| reads its files | 353 | 53 | 153 | 154 |
| reads them twice at the start | 354 | 54 | 153 | 154 |
| maps its files | 354 | 354 | 154 | 154 |
| reads hot files, maps cold ones | 354 | 254 | 154 | 154 |
| maps hot files, reads cold ones | 354 | 154 | 153 | 154 |
| holds 150 of heap it never uses again | 503 | 203 | 303 | 304 |
| reads hot files at random, each page every third horizon, maps cold ones | 314 | 214 | 245 | 254 |
| streams 4 MiB/s of new data | 353 | 53 | 167, slack 68 | 154 |
| writes a log at 4 MiB/s, has no cold files | 151 | 51 | 175, slack 44 | 154 |
| writes 30 MiB at once every third horizon | 353 | 53 | 185 | 184 |
| is short of memory | 89 | 52 | "constrained" | 154 |

With refault's figure plus 10% as its memory limit, each of the first ten read next to nothing back. At 20% below their
true need, each re-read more than 5 MiB/s. True need is heap, hot data and about 4 MiB for the process itself. Slack is
what refault could not test: the need may be lower by up to that. It varies from run to run. `make test-kernel` repeats
the measurement on your kernel in under ten minutes. On x86 with Linux 7.0 the needs were within 2 MiB of these,
except 227 to 251 for the random reads, 168 to 180 for the stream, 165 to 171 for the log and 176 to 212 for the bursts.
The 227 was too low: it found 74 of the 100 MiB of cache in use. Some later runs found as little. In those that were
traced, the kernel had evicted far more in a round than it was asked to, and refault settled while the container was
still reading that back. Now it goes on until the cache is at rest. In 80 runs each with the multi-generational LRU, the
lowest found 74 before that change and 88 after it.

## Real applications

Each ran under a steady load. The last column is the smallest memory limit that did not slow it down. Sizes are in
MiB.

| Application | In use | Working set | refault, each run | Smallest limit |
|---|---|---|---|---|
| PostgreSQL 18, 1.5 GB of data, keys from all over it | 1,828 | 194 | 1,636 to 1,818 | 1,700 |
| Prometheus 3.5, dashboards over 24 of 48 hours of data | 500 | 500 | 261 to 276 | 274 |
| Redis 8, 500,000 keys | 338 | 338 | 336 | 354 |

refault's figure plus 15% worked as a limit for all three, and for PostgreSQL also while other instances kept the disk
busy. The working set plus 15% did not for PostgreSQL, whose 95th percentile latency rose from 4 ms to between 71 and
285, and gave Prometheus twice what it needed. For Redis, which is nearly all heap, the two are the same. PostgreSQL's
figure includes some of its write-ahead log, and refault reports 449 to 925 as slack. Do not subtract that: on the busy
disk, PostgreSQL was slower at 1,650.

## Where refault has been tested

refault has been tested with synthetic workloads on Linux 6.15 (arm64) with the multi-generational LRU and on 7.0 (x86)
with that and with the classic LRU. CI repeats them on every longterm and stable series that
[kernel.org](https://kernel.org/category/releases.html) supports (x86), in a virtual machine that is otherwise always
the same, so that a difference is due to the kernel. 6.1 and 6.6 are tested with the classic LRU only, because refault
can be wrong on them with the other. Distributions change their kernels. Amazon Linux 2023's 6.1, 6.12 and 6.18 and
AlmaLinux 9's 5.14 were measured once, on 1 January 2027, and came out right. So did Ubuntu 24.04's 6.8 with the classic
LRU. With the multi-generational one, its default, measurements of containers that stream new data often [did not
settle](limits.md).

It has also been tested with the three applications above on 6.15, and on a one-node [kind](https://kind.sigs.k8s.io)
cluster (Kubernetes 1.37, containerd), where the agent ran with its default settings. There, six pods that read, map or
hold data, one of them with a file in memory, came out within 2 MiB of the cache they use. One with too low a limit was
reported as `constrained`. One that uses 150 MiB and streams 4 MiB/s of new data came out at 409, with 225 of it as
slack. Pods that write in bursts were last tested in a cluster before that was fixed. For what can still come out wrong,
see [Limits](limits.md). On a machine with swap (7.0), measuring a container with 150 MiB of unused heap put nothing in
swap. CI installs the last release in a one-node [k3s](https://k3s.io) cluster on 7.0 (x86), upgrades it and measures
pods, on the three newest Kubernetes versions that k3s has. AppArmor confines the agent there. SELinux was tested only
outside a cluster, in a Podman container confined like the agent. It has not run in production.
