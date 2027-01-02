# How it works

1. Watch the container for one horizon. If it is already re-reading evicted data, it is short of memory: report that
   and leave it alone. The same goes for a container that gets short of memory later on, while it is measured. If some
   task waits for memory or the disk more than 90% of the time, refault could not tell when it makes others wait too:
   report `unsettled`, with all of the cache as needed, and leave it alone as well.
2. Evict a share of its page cache through `memory.reclaim`, wait one horizon, and compare what came back with what
   the cache lost.
3. If little came back, the evicted data was cold. Evict more. If most came back, evict less.
4. After three rounds in a row in which most came back, the cache that is left is what the container uses. If the last
   round changed its size by more than a tenth, go on until it is at rest: the kernel may have taken far more than it was
   asked to, and not all of that is back yet. If new data had piled up, a round that took no more than that does not end
   the row, as long as the cache is only back to about its smallest size. The multi-generational LRU before Linux 6.10
   evicts such data in one round of three or so, and a container that streams would seldom get three in a row.

The need is that cache plus everything the kernel cannot take back without swap: heap, shared memory and its own
structures. Unused heap counts as needed, because a limit that ignores it gets the container killed.

Newer kernels can evict hot files used through `read()` before cold mapped ones. Small steps may never reach the cold
data then. To see whether the mapped files are used, refault evicts everything in front of them, if that is within
`-burst` (128 MiB), and up to a quarter of the cache more. A slow disk may take longer than a horizon to bring that
back. As long as tasks wait for it, refault waits too, for five horizons at most. Files used every few minutes are not
back yet after such a burst, so for all that is not mapped the figure from the rounds before stands. If the burst would
be too large, the untested part is reported as slack.

Since Linux 7.2, the multi-generational LRU now and then evicts mapped files in use before unused ones. So if the cache
has shrunk since the measurement began, refault makes such a burst even if the rounds did reach mapped files that are
used. One is enough, unless stalls cut it short. If the burst does not end well, for example because the disk is too
slow to bring the files back, the result from before it stands. If it would be too large, no slack shows that
([limits](limits.md)). With `-burst 0` refault makes no burst at all.

A round that may be the last waits like that too, burst or not. The kernel can evict more than it is asked for, and the
cache at the end of the last round is the result.

If tasks still wait after those five horizons, what is missing may be in use and only slow to come back. The measurement
then ends `unsettled`, with all of the cache from before as needed.

Less than 4 MiB of cache is not worth another round. If a round leaves that little while tasks wait, refault waits for
five horizons as well, but for this reason only once per measurement. It judges later rounds after one horizon. If next
to nothing has come back since that wait began, tasks wait for something else, and what is there is the result.

New data, such as a log, refills the cache as refault evicts. A round therefore evicts as much as came in lately on top
of its share. If that was not enough and the cache did not shrink, the round says nothing: refault does not count it and
evicts more. New data also queues for eviction behind older data. What arrives during a measurement and may not have had
its turn is reported as slack too. And new data needs room when it arrives, so the need has room for the most that one
horizon of the measurement brought, even if the last one brought less. That room is slack as well.

The slack comes in these three parts, because they mean different things. Mapped files that were out of reach may be all
in use or all idle. If only a larger `-burst` can tell, refault says which: `refault measure` prints it, and the agent
exports it as `refault_container_suggested_burst_bytes`. See [what it costs](#what-it-costs) before you use it. New data
may be a log that nobody reads, but also a burst that is still in the cache and whose room the next one needs. Room is
for a burst that is already gone, and the next one needs that too. An `unsettled` measurement reports no slack, and is
uncertain as a whole.

## When the agent measures

The agent measures each container of a labelled pod again an hour after the last time, at most four per node at once. It
stops while the node itself is short of memory: while tasks wait for memory more than 10% of the time and the node
reclaims some. Tasks that wait because their own container is at its limit do not count, unless the node reclaims memory
as well.

A container under a steady load takes about eleven horizons, so with the defaults a node gets through some twenty
containers an hour. With more, each has to wait longer for its turn. The chart's `parallel` changes how many are measured
at once, and with that how much they read again at the same time.

The agent leaves a new container alone for five horizons, because what a container loads at its start would pass for a
burst. Some load data later than that, so it measures a new one again sooner: after each measurement, once the container
has run for twice as long, until that takes an hour.

The agent runs as root without capabilities, and writes only to `memory.reclaim`. For containers with shared memory it
also reads `/proc/kpagecgroup` and `/proc/kpageflags`, which list every page of the node. With SELinux, its type is
`container_init_t`, because `container_t` may not write to cgroups. AppArmor's default profile for containers does not
get in its way.

## What it costs

Measuring makes the container read some of its hot data again: between a quarter and 2.7 times its needed cache per
measurement in these tests. The most was for mapped files and for the case that needs a burst. Prometheus answered as
fast while measured as unmeasured instances beside it. The 95th percentile of PostgreSQL went from 2.4 to 4.3 ms.

A round stops evicting once tasks have waited for memory or IO for 5% more of the time than before, whoever causes it.
It then counts only for the part that it got to test. A wait does not show while another task waits anyway, so if some
task already waits half of the time, what shows counts double. To see such waits, refault uses about 0.2% of a CPU for
each container that it is measuring. It never changes a limit, never kills anything and never asks for heap to be
swapped out.

That limit works between evictions, so it cannot stop one that is too large. A burst comes all at once. And for mapped
files in use, the multi-generational LRU takes far more than it is asked for: asked for 24 MiB of 600 again and again,
Linux 7.0 took 29 to 99% more on the whole, and up to 207 MiB at once. Asking for less at a time did not help. The
classic LRU took what it was asked for.

For a burst, refault asks for all files that are not mapped and a quarter of the cache at once. `-burst` only says how
much the former may be. A measurement may take several bursts. What is in use has to be read back each time, and until
then the container waits for its disk. So try it on one container first, with `refault measure` on its node. The agent
takes `-burst` through the chart's `extraArgs`, for all the containers that it measures.

Without pressure accounting refault could not tell when a measurement slows the container down, so it refuses to run.
`-without-pressure` makes it go on, with nothing to stop a measurement that hurts. `-stall 1` has the same effect where
there is pressure accounting. With either, refault also does not see that tasks still wait for what it evicted, and on a
slow disk the need can come out [too low](limits.md).
