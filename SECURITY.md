# Security

Please report a vulnerability privately, with *Report a vulnerability* on the repository's **Security** tab, and not in
an issue. Fixes go into the latest release only.

## What the agent may do

The agent runs on every node as root, because the kernel lets only root write to `memory.reclaim`. It has no
capabilities, cannot gain privileges, and its root file system is read-only.

- It can write to the node's whole cgroup hierarchy, which is mounted into it. refault itself writes only to
  `memory.reclaim` of the containers that it measures, but somebody who takes over the agent could change limits or
  freeze containers.
- It can read `/proc/kpagecgroup` and `/proc/kpageflags`, which say for each page of the node which cgroup it belongs to
  and what kind it is, but not what it holds.
- Its service account can list and watch all pods of the cluster.
- `/metrics`, `/healthz` and `/readyz` are open to whoever reaches the pod. The metrics name the measured pods and their
  memory.
