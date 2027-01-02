# Limits

- The need covers data used within the horizon. A job that runs once an hour needs more than its measurement says. With
  its need plus 15% as the limit, Prometheus took over a minute for its start and a burst of queries over older data,
  not 5 seconds.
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
  much, reported as slack. The agent avoids most of this by waiting after the start of a container. `refault measure`
  does not.
- A burst of less than 4 MiB or a tenth of the cache gets no room and is not reported.
- A short horizon slows a container down more if its disk is slow. With `-horizon 10s`, one that uses 600 MiB of files
  on a disk that reads 20 MiB/s waited 4 to 5% of the time with the classic LRU, which is the limit, but 27 to 28% with
  the multi-generational one, which evicts more than refault asks for.
- With the multi-generational LRU, the default `-burst` is small for a container with much hot data. One that reads 500
  MiB of hot files and maps 750 of cold ones came out at 1,306, with 750 of it as slack, where 554 is right. With
  `-burst 1073741824` (1 GiB) it came out at 556 without slack in two runs of two, and read back 1,500 MiB instead of
  250. With the classic LRU it came out at 556 with the default. This was measured with a horizon of 2.5 seconds. refault
  suggests a larger burst in such a case.
- Since Linux 7.2, the multi-generational LRU now and then evicts mapped files in use before unused ones, which then
  count as used too. refault tests for that with a burst. Without it, two processes that use 50 MiB of files each came
  out at 116 to 133 in 12 of 156 runs on Linux 7.3 and 7.4, and once at 200, with no slack to show for it. This can still
  happen if the files that are not mapped exceed `-burst`, if most files in use are mapped, because a burst reaches only
  a quarter of the cache beyond the others, or if the cache has not shrunk before.
- On Linux 7.1 and 7.2, which kernel.org no longer supports, refault takes data in use for slack with the
  multi-generational LRU. The same two processes were reported with 10 to 100 MiB of slack where there is none in 36 of
  64 runs. The kernel seems not to count all that it reads back there. Linux 7.0, 7.3 and 7.4 do not have this.
- On Linux 6.1 with the multi-generational LRU, which is not its default, refault takes data in use for slack and now
  and then comes out far too high. In three runs of three, two processes that use 50 MiB of files each were reported
  with 45 to 77 MiB of slack where there is none, and in one of them 47 too high. This does not happen with the classic
  LRU. Which one a node uses is in `/sys/kernel/mm/lru_gen/enabled`: 0x0000 is the classic one.
- A container that uses each page of its files only every few horizons can come out somewhat low. One that reads 100 MiB
  a page at a time in random order, each page every three horizons on average, came out at 91 to 98 with the classic LRU
  and at 87 to 106 with the multi-generational one. That was with Linux's default read-ahead of 128 KiB. With 4 MiB it
  came out at 94 to 99.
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
- With `-stall 1`, or with `-without-pressure` on a kernel that has no pressure accounting, the need can come out too
  low on a slow disk, with no slack to show for it. Only the time that tasks wait tells data that is slow to come back
  from data that is not used. This was seen in a simulator and not on a kernel: with 200 MiB in use all the time and a
  disk that reads 128 KiB/s, the need came out at 173 with either flag. With the defaults the measurement ended
  `unsettled` at 200.
- A container whose tasks wait for the disk most of the time even before it is measured often ends `unsettled`, with a
  figure that is too high. Above 90% of the time it always does if it has 4 MiB of cache or more. If it is still reading
  back what it lost before the measurement, the figure can also be too low, because it is what is there by then.
- If that waiting stops during the measurement, the limit on stalls is too generous for the rest of it, and the figure
  may be too low. In 48 runs on a disk limited to 120 reads per second, none was more than 8% too low.
- The kernel understates how long tasks wait, in two ways, and what helps against one makes the other worse. It
  averages the waiting over the CPUs on which a task ran or waited since it was last asked, so a thread that moves
  between them shows as less: the longer ago, the less. And it counts a CPU by the whole ticks of its clock for which
  the CPU had a task of the container, so of a CPU that had one for less than a tick since then, nothing shows: the
  shorter ago and the slower the clock, the less. refault asks 50 times a second for a fifth of a second, then not at
  all for as long, and goes by whichever shows more. Each way sees half of the time, so waiting that is uneven can show
  as less than it is, or as up to twice as much.
  - A thread that always waited for the disk and could use 7 CPUs showed as 93 to 97%. Asked only at the start and the
    end, the kernel showed 22 to 29%.
  - On Amazon Linux 2023, whose clock ticks 100 times a second, threads that had a CPU to themselves and waited for a
    part of the time showed as 2.7 to 24.6%. Asked only at the start and the end, the kernel showed 3.2 to 24.5% for
    them, and asked 50 times a second all the time, 0.5% at most.
  - What both ways hide is still lost. On that kernel, nothing showed of a thread for which the kernel otherwise showed
    1.2%, and a thread that moved between CPUs showed as 5.0%, where it showed as 6.5% when it stayed on one. So the 5%
    that refault allows can be more for a container with few threads.
  - A horizon shorter than 6.4 seconds shortens the time that refault does not ask, and with it what a slow clock
    shows. With 2.5 seconds on that kernel, next to nothing showed of a thread for which the kernel otherwise showed 6%.
- The kernel's figure for a node short of memory also counts tasks that wait at their own container's limit. The agent
  ignores it while the node reclaims nothing. On a node whose free memory is full of cache, which the kernel then
  reclaims all the time, one such container can still keep the agent from measuring the others.
- Page cache is charged to the first container that reads a file. A shared file counts for that one only.
- On a node with swap, a kernel before 6.11 cannot be told to spare the heap, and refault refuses to measure.
