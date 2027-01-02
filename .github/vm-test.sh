#!/bin/sh
# Measures workloads of known need in a virtual machine, as root there: vm-test.sh TEST_BINARY LRU
# LRU is classic, multi-generational, or default for what the kernel starts with. Every machine gets the same disk: in
# memory, half a millisecond per request, and with Linux's default read-ahead. A disk that depends on the host changes
# the figures, and reads from virtio's now and then hang.
set -eu
binary=$1 lru=$2

case $lru in
classic) echo 0 > /sys/kernel/mm/lru_gen/enabled ;;
multi-generational) echo y > /sys/kernel/mm/lru_gen/enabled ;;
default) ;;
*) echo "unknown LRU: $lru" >&2 && exit 2 ;;
esac

modprobe null_blk nr_devices=0
mountpoint -q /sys/kernel/config || mount -t configfs configfs /sys/kernel/config
disk=/sys/kernel/config/nullb/nullb0
mkdir $disk
echo 1 > $disk/memory_backed
echo 6144 > $disk/size # MiB
echo 2 > $disk/irqmode # completes a request after
echo 500000 > $disk/completion_nsec
echo 4 > $disk/submit_queues
echo 1 > $disk/power
echo 128 > /sys/block/nullb0/queue/read_ahead_kb
mkfs.ext4 -q /dev/nullb0
mount /dev/nullb0 /mnt

uname -srm
echo "multi-generational LRU: $(cat /sys/kernel/mm/lru_gen/enabled)"

# The tests expect a cgroup of their own as the root of the hierarchy, as in a container.
cgroup=/sys/fs/cgroup
mountpoint -q $cgroup || mount -t cgroup2 cgroup2 $cgroup
echo "+memory +io" > $cgroup/cgroup.subtree_control
mkdir $cgroup/test
echo 6G > $cgroup/test/memory.max
echo $$ > $cgroup/test/cgroup.procs
# shellcheck disable=SC2016 # for the inner shell
exec unshare --cgroup --mount sh -c 'umount -l /sys/fs/cgroup && mount -t cgroup2 cgroup2 /sys/fs/cgroup &&
	REFAULT_KERNEL=1 TMPDIR=/mnt exec "$1" -test.v -test.parallel 8 -test.count=12 -test.run="TestMeasuredNeed/two_processes$"' - "$binary"
