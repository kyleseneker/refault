#!/bin/sh
# Starts a k3s cluster on this machine, installs the chart in it, and checks what the agent reports for pods of known
# need. The chart is used with its defaults, but for the image and a shorter horizon.
#
# usage: cluster-test.sh <k3s version> <sha256 of its binary>
set -eu

# It installs a cluster and leaves it running, which only a machine that is thrown away should have to bear.
[ "${GITHUB_ACTIONS:-}" = true ] || { echo "$0 runs only on GitHub's machines" >&2; exit 1; }

# The kubectl of the new cluster, whatever other clusters this machine knows.
kubectl() { sudo k3s kubectl "$@"; }

metrics() { kubectl get --raw "/api/v1/namespaces/refault/pods/$(agent):9743/proxy/metrics"; }

agent() { kubectl -n refault get pods -o jsonpath='{.items[0].metadata.name}'; }

# value <metric> <pod> prints a metric of a pod's container in MiB.
value() { metrics | awk -v m="$1{" -v p="pod=\"$2\"" 'index($1, m) == 1 && index($1, p) {printf "%d", $2 / 1048576}'; }

result() { metrics | sed -n "s/^refault_container_result{.*pod=\"$1\".*result=\"\([a-z]*\)\".*/\1/p"; }

# pod <name> <workload> <memory limit> prints a pod to measure. See internal/knownneed for the workload, in MiB.
pod() {
	cat <<-EOF
		---
		apiVersion: v1
		kind: Pod
		metadata: {name: $1, labels: {refault/measure: "true"}}
		spec:
		  containers:
		    - name: app
		      image: refault-workload:dev
		      env:
		        - {name: REFAULT_WORKLOAD, value: '$2'}
		        - {name: REFAULT_CGROUP, value: /data} # nothing there to join: the pod has a cgroup already
		      resources: {limits: {memory: $3}}
		      volumeMounts: [{name: data, mountPath: /data}]
		  volumes: [{name: data, emptyDir: {}}]
	EOF
}

curl -fsSL -o /tmp/k3s "https://github.com/k3s-io/k3s/releases/download/$(echo "$1" | sed 's/+/%2B/')/k3s"
echo "$2  /tmp/k3s" | sha256sum -c
sudo install /tmp/k3s /usr/local/bin/k3s
sudo systemd-run --quiet --unit k3s -p Type=notify -p Delegate=yes -p KillMode=process \
	k3s server --disable coredns,local-storage,metrics-server,servicelb,traefik

CGO_ENABLED=0 go test -c -o bin/workload ./internal/knownneed
printf 'FROM scratch\nCOPY workload /workload\nENTRYPOINT ["/workload"]\n' | docker build -q -t refault-workload:dev -f - bin
docker save refault:dev refault-workload:dev | sudo k3s ctr images import -

until kubectl get serviceaccount default >/dev/null 2>&1; do sleep 1; done
sudo helm --kubeconfig /etc/rancher/k3s/k3s.yaml install refault charts/refault --namespace refault --create-namespace \
	--wait --timeout 90s --set image.repository=refault,image.tag=dev,horizon=5s
sizes='"Heap": 50, "Hot": 50, "Warm": 50, "Dir": "/data"'
{
	pod read "{$sizes, \"Cold\": 200}" 1Gi
	pod mapped "{$sizes, \"Cold\": 200, \"ColdMapped\": true}" 1Gi
	pod file-in-memory "{$sizes, \"Cold\": 200, \"ColdMapped\": true, \"InMemory\": 200}" 1Gi
	pod constrained "{$sizes}" 110Mi
} | kubectl apply -f -
kubectl apply --dry-run=server -f bin/refault.yaml # the plain manifest of a release
kubectl wait --for condition=Ready pod --all --timeout 90s

pid=$(pgrep -f '^/refault agent')
echo "the agent's AppArmor profile: $(sudo cat "/proc/$pid/attr/current")"
echo "its cgroup: $(cat "/proc/$pid/cgroup")"
grep -E 'CapEff|NoNewPrivs|Seccomp:' "/proc/$pid/status"
sudo grep -q '(enforce)' "/proc/$pid/attr/current"

for _ in $(seq 60); do
	[ "$(metrics | grep -c '^refault_container_result{')" = 4 ] && break
	sleep 5
done
kubectl -n refault logs ds/refault

bad=0
# check <pod> <result> <least> <most>
check() {
	need=$(value refault_container_need_bytes "$1") got=$(result "$1")
	echo "$1: ${got:-no result}, need ${need:-unknown} MiB, want $2, $3 to $4"
	[ "$got" = "$2" ] && [ "$need" -ge "$3" ] && [ "$need" -le "$4" ] || bad=1
}
check read settled 148 175
check mapped settled 148 175
check file-in-memory settled 348 375
check constrained constrained 90 110
exit $bad
