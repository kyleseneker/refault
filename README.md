# refault

refault measures how much memory a pod needs, by taking a little away and counting what comes back.
The kernel calls data that comes back a refault.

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
The 227 was too low. It came from a run on a slow disk, in which the test had turned off refault's limit on stalls.

Real applications, each under a steady load, with the smallest memory limit that did not slow it down:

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

## Status

Early. It has been tested with synthetic workloads on Linux 6.15 (arm64) with the multi-generational LRU and on 7.0
(x86) with that and with the classic LRU, with the three applications above on 6.15, and on a one-node
[kind](https://kind.sigs.k8s.io) cluster (Kubernetes 1.37, containerd), where the manifest below ran as it is. There,
six pods that read, map or hold data, one of them with a file in memory, came out within 2 MiB of the cache they use.
One with too low a limit was reported as `constrained`. One that uses 150 MiB and streams 4 MiB/s of new data came out
at 409, with 225 of it as slack. Pods that write in bursts were last tested in a cluster before that was fixed. For what
can still come out wrong, see [Limits](#limits). On a machine with swap (7.0), measuring a container with 150 MiB of
unused heap put nothing in swap. CI runs the manifest in a one-node [k3s](https://k3s.io) cluster on 7.0 (x86), where
AppArmor confines the agent. SELinux was tested only outside a cluster, in a Podman container confined like the agent.
It has not run in production.

## Measure one cgroup

Needs Linux 5.19 with cgroup v2, root to write to `memory.reclaim`, and pressure accounting. Some distributions, such as
CentOS Stream 9 and 10, have that off unless the kernel boots with `psi=1`. Without it refault could not tell when a
measurement slows the container down, so it refuses to run, as an agent too. `-without-pressure` makes it go on, with
nothing to stop a measurement that hurts.

```console
$ make build
$ sudo bin/refault measure /sys/fs/cgroup/system.slice/postgresql.service
```

It takes 2 to 40 minutes with the default horizon of one minute. `-horizon 10s` is faster and counts anything unused
for 10 seconds as not needed. `-json` prints bytes for scripts.

## Measure pods

```console
$ make image IMAGE=registry.example.com/refault:dev PLATFORM=linux/amd64
$ docker push registry.example.com/refault:dev    # and set this name in deploy/refault.yaml
$ kubectl apply -f deploy/refault.yaml
$ kubectl label pod my-pod refault/measure=true
```

The agent measures labelled pods every hour, at most four containers per node at once. It stops while the node itself is
short of memory: while tasks wait for memory more than 10% of the time and the node reclaims some. Tasks that wait
because their own container is at its limit do not count, unless the node reclaims memory as well.

The agent leaves a new container alone for five horizons, because what a container loads at its start would pass for a
burst. Some load data later than that, so it measures a new one again sooner: after each measurement, once the container
has run for twice as long, until that takes an hour.

The agent runs as root without capabilities, and writes only to `memory.reclaim`. For containers with shared memory it
also reads `/proc/kpagecgroup` and `/proc/kpageflags`, which list every page of the node. With SELinux, its type is
`container_init_t`, because `container_t` may not write to cgroups. AppArmor's default profile for containers does not
get in its way.

| Metric | Meaning |
|---|---|
| `refault_container_need_bytes` | What the container needs: its fixed memory now and its measured cache |
| `refault_container_need_slack_bytes` | Part of the need that could not be tested. The true need may be lower by up to this |
| `refault_container_need_slack_part_bytes` | The same by `part`: `mapped` for mapped files that no eviction reached, `new` for new data that has not had its turn, `room` for a burst that has come and gone |
| `refault_container_result` | `settled`, `unsettled` (use kept changing or stalls kept getting in the way, the need is a high estimate) or `constrained` (needs more than it has: raise its limit and measure again) |
| `refault_container_returned_bytes_total` | What measuring cost the container: data it had to read again |

Heap changes between measurements, so size from the highest value over time:

```promql
max_over_time(refault_container_need_bytes[7d]) * 1.15
  unless on (namespace, pod, container) refault_container_result{result="constrained"}
```

This leaves out a container that was short of memory when last measured. Its need is above what it uses, but by how much
is not known until its limit is raised. `unsettled` figures do count, and can make the result too high.

All metrics are per `namespace`, `pod` and `container`, and `/metrics` describes the rest. The pods carry the
`prometheus.io/scrape` annotations. With the Prometheus Operator, point a PodMonitor at the port `metrics`.

## How it works

1. Watch the container for one horizon. If it is already re-reading evicted data, it is short of memory: report that
   and leave it alone. The same goes for a container that gets short of memory later on, while it is measured. If some
   task waits for memory or the disk more than 90% of the time, refault could not tell when it makes others wait too:
   report `unsettled`, with all of the cache as needed, and leave it alone as well.
2. Evict a share of its page cache through `memory.reclaim`, wait one horizon, and compare what came back with what
   the cache lost.
3. If little came back, the evicted data was cold. Evict more. If most came back, evict less.
4. After three rounds in a row in which most came back, the cache that is left is what the container uses.

The need is that cache plus everything the kernel cannot take back without swap: heap, shared memory and its own
structures. Unused heap counts as needed, because a limit that ignores it gets the container killed.

Newer kernels can evict hot files used through `read()` before cold mapped ones. Small steps may never reach the cold
data then. To see whether the mapped files are used, refault evicts everything in front of them, if that is within
`-burst` (128 MiB), and up to a quarter of the cache more. A slow disk may take longer than a horizon to bring that
back. As long as tasks wait for it, refault waits too, for five horizons at most. Files used every few minutes are not
back yet after such a burst, so for all that is not mapped the figure from the rounds before stands. If the burst would
be too large, the untested part is reported as slack.

New data, such as a log, refills the cache as refault evicts. A round therefore evicts as much as came in lately on top
of its share. If that was not enough and the cache did not shrink, the round says nothing: refault does not count it and
evicts more. New data also queues for eviction behind older data. What arrives during a measurement and may not have had
its turn is reported as slack too. And new data needs room when it arrives, so the need has room for the most that one
horizon of the measurement brought, even if the last one brought less. That room is slack as well.

The slack comes in these three parts, because they mean different things. Mapped files that were out of reach may be all
in use or all idle; a larger `-burst` may tell. New data may be a log that nobody reads, but also a burst that is still
in the cache and whose room the next one needs. Room is for a burst that is already gone, and the next one needs that
too. An `unsettled` measurement reports no slack, and is uncertain as a whole.

## What it costs

Measuring makes the container read some of its hot data again: between a quarter and 2.7 times its needed cache per
measurement in these tests. The most was for mapped files and for the case that needs a burst. Prometheus answered as
fast while measured as unmeasured instances beside it. The 95th percentile of PostgreSQL went from 2.4 to 4.3 ms.

A round stops evicting once tasks have waited for memory or IO for 5% more of the time than before, whoever causes it.
It then counts only for the part that it got to test. A wait does not show while another task waits anyway, so if some
task already waits half of the time, what shows counts double. To see such waits, refault uses about 0.6% of a CPU for
each container that it is measuring. It never changes a limit, never kills anything and never asks for heap to be
swapped out.

That limit works between evictions, so it cannot stop one that is too large. A burst comes all at once. And for mapped
files in use, the multi-generational LRU takes far more than it is asked for: asked for 24 MiB of 600 again and again,
Linux 7.0 took 29 to 99% more on the whole, and up to 207 MiB at once. Asking for less at a time did not help. The
classic LRU took what it was asked for.

## Limits

- The need covers data used within the horizon. A job that runs once an hour needs more than its measurement says. With
  the limit above, Prometheus took over a minute for its start and a burst of queries over older data, not 5 seconds.
- New data that is written and never read, such as a write-ahead log, counts as needed for one horizon. With the default
  horizon, a container that uses 150 MiB all the time came out at 353 to 409 when it also wrote 4 MiB/s and at 565 with
  8. The kernel's counters do not tell such data from data in use, so refault reports it as slack and does not subtract
  it. Log from before the measurement is not always in the slack.
- Do not subtract it either. Two such containers that wrote 180 MiB every 45 seconds and 600 every 150 seconds came out
  at 513 and 753, and ran with limits of 543 and 828. With a limit of 170 the kernel killed both. Bursts more than a
  horizon apart may also end `unsettled`, as the second one did.
- A burst counts only if it comes during the measurement. A container that uses 100 MiB of files and writes 30 at once
  every three horizons, and so needs 130 of cache, came out at 130 to 133 in ten of twelve runs, at 122 in one and at
  157 in one. The last counts a burst that the kernel had not evicted yet along with the next one. Six of the twelve
  ended `unsettled`. Bursts that are further apart than a measurement takes, some ten minutes with the default horizon,
  can be missing from the need.
- What a container loads while refault first watches it counts as a burst too. The need is then too high by up to that
  much, reported as slack. The agent avoids most of this, see above, but `refault measure` does not.
- A burst of less than 4 MiB or a tenth of the cache gets no room and is not reported.
- A short horizon slows a container down more if its disk is slow. With `-horizon 10s`, one that uses 600 MiB of files
  on a disk that reads 20 MiB/s waited 4 to 5% of the time with the classic LRU, which is the limit, but 27 to 28% with
  the multi-generational one, which evicts more than refault asks for.
- With the multi-generational LRU, the default `-burst` is small for a container with much hot data. One that reads 500
  MiB of hot files and maps 750 of cold ones came out at 1,306, with 750 of it as slack, where 554 is right. With
  `-burst 1073741824` (1 GiB) it came out at 556 without slack in two runs of two, and read back 1,500 MiB instead of
  250. With the classic LRU it came out at 556 with the default. This was measured with a horizon of 2.5 seconds.
- Shared memory that no process has mapped, such as a file in a memory-backed volume, can hide cold mapped files. A
  container's own counters do not tell it from mapped shared memory, so refault looks in the kernel's list of all
  pages. That takes about 5 ms per GiB of the node's memory in each round. A container with a 200 MiB file in memory
  and 200 MiB of cold mapped files then came out right in fourteen of fourteen runs on Linux 6.15 and in the first run
  with each LRU on 7.0. If refault cannot read the list, or if the container keeps mapping and unmapping shared memory,
  such a container comes out 200 too high with the multi-generational LRU, with no slack to show for it.
- New data hides data that is used only every few minutes. With 400 MiB in use, most of it every three minutes, the need
  came out at 435 with 1 MiB/s of new data and at 587 with 4.
- When other jobs start to keep the disk so busy that the container always waits, a measurement takes longer or ends
  `unsettled`, with a figure that is too high.
- A container whose tasks wait for the disk most of the time even before it is measured often ends `unsettled`, with a
  figure that is too high. Above 90% of the time it always does.
- If that waiting stops during the measurement, the limit on stalls is too generous for the rest of it, and the figure
  may be too low. In 48 runs on a disk limited to 120 reads per second, none was more than 8% too low.
- The kernel understates how long tasks wait, more so the more CPUs a machine has. It averages the waiting over the CPUs
  on which a task ran or waited, so a thread that moves between them shows as less. refault makes it do so 50 times a
  second, which leaves little time to move. A thread that always waited for the disk and could use 7 CPUs then showed
  as 81 to 98%, instead of 21 to 23%. Some of the waiting is still lost: a thread that waited 20% of the time showed as
  13%. So the 5% above can be more for a container with few threads.
- The kernel's figure for a node short of memory also counts tasks that wait at their own container's limit. The agent
  ignores it while the node reclaims nothing. On a node whose free memory is full of cache, which the kernel then
  reclaims all the time, one such container can still keep the agent from measuring the others.
- Page cache is charged to the first container that reads a file. A shared file counts for that one only.
- On a node with swap, a kernel before 6.11 cannot be told to spare the heap, and refault refuses to measure.

## Related work

The feedback loop comes from Meta's [Senpai](https://github.com/facebookincubator/senpai) and
[TMO](https://www.cs.cmu.edu/~dskarlat/publications/tmo_asplos22.pdf), which free memory continuously.
[Katalyst](https://github.com/kubewharf/katalyst-core), [ebb](https://github.com/rogercoll/ebb) and
[mem-density](https://github.com/chikato222/mem-density) do that for containers. refault measures, reports a number to
size by, and stops.

## Development

`make check` lints and requires full unit-test coverage. `make help` lists the rest.

The image and `make test-kernel` need Docker or Podman. Make takes the first it finds, or the one in `CONTAINER`. The
kernel test needs Docker 28 or later, not rootless, or Podman.

Pushing a tag such as `v0.1.0` for a commit on main tests it, publishes the image for x86 and Arm, and drafts a GitHub
release with [GoReleaser](https://goreleaser.com). CI tries the same on every pull request, without publishing.

## License

[Apache 2.0](LICENSE)
