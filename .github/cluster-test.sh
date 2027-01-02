#!/bin/sh
# Starts a k3s cluster on this machine, installs the last release in it, upgrades that to the chart and image built
# here, and checks what the agent reports for pods of known need. The chart is used with its defaults, but for the
# image, a shorter horizon and the PodMonitor. A Prometheus that the Prometheus Operator runs has to answer the
# README's query for sizes. In the end nothing of refault may be left, and the pods have to run on.
#
# usage: cluster-test.sh <k3s version> <operator version> <sha256 of its bundle.yaml>
set -eu

# It installs a cluster and leaves it running, which only a machine that is thrown away should have to bear.
[ "${GITHUB_ACTIONS:-}" = true ] || { echo "$0 runs only on GitHub's machines" >&2; exit 1; }

# The kubectl of the new cluster, whatever other clusters this machine knows.
kubectl() { sudo k3s kubectl "$@"; }

run_helm() { sudo helm --kubeconfig /etc/rancher/k3s/k3s.yaml --namespace refault "$@"; }

# deploy <install or upgrade> <chart> <image> [flags] returns once the agent with that image is ready and no other is left.
# Helm's own --wait does not do that: it lets one pod of a DaemonSet be missing, and here there is only one.
deploy() {
	action=$1 chart=$2 want=$3
	shift 3
	run_helm "$action" refault "$chart" --set horizon=5s,podMonitor.enabled=true "$@"
	kubectl -n refault rollout status daemonset/refault --timeout 90s
	for _ in $(seq 30); do
		image=$(kubectl -n refault get pods -o jsonpath='{.items[*].spec.containers[*].image}')
		[ "$image" = "$want" ] && break
		sleep 1
	done
	echo "the agent's image after the $action: $image, want $want"
	[ "$image" = "$want" ]
}

metrics() { kubectl get --raw "/api/v1/namespaces/refault/pods/$(agent):9743/proxy/metrics"; }

agent() { kubectl -n refault get pods -o jsonpath='{.items[0].metadata.name}'; }

# value <metric> <pod> prints a metric of a pod's container in MiB.
value() { metrics | awk -v m="$1{" -v p="pod=\"$2\"" 'index($1, m) == 1 && index($1, p) {printf "%d", $2 / 1048576}'; }

result() { metrics | sed -n "s/^refault_container_result{.*pod=\"$1\".*result=\"\([a-z]*\)\".*/\1/p"; }

# query <PromQL> prints what Prometheus answers.
query() {
	kubectl get --raw "/api/v1/namespaces/default/pods/prometheus-test-0:9090/proxy/api/v1/query?query=$(printf %s "$1" | jq -sRr @uri)"
}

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

k3s=https://github.com/k3s-io/k3s/releases/download/$(echo "$1" | sed 's/+/%2B/')
curl -fsSL --output-dir /tmp --remote-name-all "$k3s/k3s" "$k3s/sha256sum-amd64.txt"
(cd /tmp && sha256sum -c --ignore-missing sha256sum-amd64.txt)
sudo install /tmp/k3s /usr/local/bin/k3s
sudo systemd-run --quiet --unit k3s -p Type=notify -p Delegate=yes -p KillMode=process \
	k3s server --disable coredns,local-storage,metrics-server,servicelb,traefik

CGO_ENABLED=0 go test -c -o bin/workload ./internal/knownneed
printf 'FROM scratch\nCOPY workload /workload\nENTRYPOINT ["/workload"]\n' | docker build -q -t refault-workload:dev -f - bin
docker save refault:dev refault-workload:dev | sudo k3s ctr images import -

until kubectl get serviceaccount default >/dev/null 2>&1; do sleep 1; done
curl -fsSL -o /tmp/operator.yaml "https://github.com/prometheus-operator/prometheus-operator/releases/download/$2/bundle.yaml"
echo "$3  /tmp/operator.yaml" | sha256sum -c
kubectl create -f /tmp/operator.yaml
kubectl wait --for condition=Established --timeout 60s crd/podmonitors.monitoring.coreos.com crd/prometheuses.monitoring.coreos.com
kubectl create serviceaccount prometheus
kubectl create clusterrolebinding prometheus --clusterrole view --serviceaccount default:prometheus
kubectl apply -f - <<-EOF
	apiVersion: monitoring.coreos.com/v1
	kind: Prometheus
	metadata: {name: test}
	spec: {serviceAccountName: prometheus, scrapeInterval: 5s, podMonitorSelector: {}, podMonitorNamespaceSelector: {}}
EOF
last=$(git describe --tags --abbrev=0 HEAD^) # of a release too, as its own chart is not published yet
deploy install oci://ghcr.io/kyleseneker/charts/refault "ghcr.io/kyleseneker/refault:$last" --version "${last#v}" --create-namespace
deploy upgrade charts/refault refault:dev --set image.repository=refault,image.tag=dev
sizes='"Heap": 50, "Hot": 50, "Warm": 50, "Dir": "/data"'
{
	pod read "{$sizes, \"Cold\": 200}" 1Gi
	pod mapped "{$sizes, \"Cold\": 200, \"ColdMapped\": true}" 1Gi
	pod file-in-memory "{$sizes, \"Cold\": 200, \"ColdMapped\": true, \"InMemory\": 200}" 1Gi
	pod constrained "{$sizes}" 110Mi
} | kubectl apply -f -
kubectl apply --dry-run=server -f bin/refault.yaml # the plain manifest of a release
kubectl wait --for condition=Ready pod --all --timeout 180s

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
# check <pod> <least> <most>
check() {
	need=$(value refault_container_need_bytes "$1") got=$(result "$1")
	echo "$1: ${got:-no result}, need ${need:-unknown} MiB, want settled, $2 to $3"
	[ "$got" = settled ] && [ "$need" -ge "$2" ] && [ "$need" -le "$3" ] || bad=1
}
check read 148 175
check mapped 148 175
check file-in-memory 348 375
need=$(value refault_container_need_bytes constrained) got=$(result constrained)
echo "constrained: ${got:-no result}, need ${need:-unknown}, want constrained, unknown"
[ "$got" = constrained ] && [ -z "$need" ] || bad=1

# In Prometheus the figures have to carry the names of the pods that were measured. Then the query leaves out the one
# that is constrained, and no other, also once that pod is gone. As that one has no need, whether the query leaves out
# anything shows only when it is asked for a figure that every pod has.
sizing=$(awk '/promql$/ {on = 1; next} on && length == 3 {exit} on' README.md) # up to the end of the code block
for pods in 4 3; do
	[ "$pods" = 4 ] || kubectl delete pod constrained --grace-period 1
	for _ in $(seq 36); do
		results=$(query 'count(refault_container_result)' | jq -r '.data.result[0].value[1]')
		[ "$results" = "$pods" ] && break
		sleep 5
	done
	for figure in need usage; do
		sized=$(query "$(echo "$sizing" | sed "s/_need_bytes/_${figure}_bytes/")" |
			jq -r '[.data.result[].metric.pod] | sort | join(" ")')
		echo "README's query for the $figure, $results of $pods results: ${sized:-nothing}, want file-in-memory mapped read"
		[ "$results" = "$pods" ] && [ "$sized" = "file-in-memory mapped read" ] || bad=1
	done
done
[ "$bad" = 0 ] || exit 1 # with the agent still there to look at

run_helm uninstall refault --wait --cascade foreground
left=$(kubectl get all,serviceaccounts,podmonitors,clusterroles,clusterrolebindings -A -l app.kubernetes.io/instance=refault -o name)
pods=$(kubectl get pods read mapped file-in-memory \
	-o jsonpath='{range .items[*]}{.status.phase} {.status.containerStatuses[0].restartCount} {end}')
echo "after uninstalling: ${left:-nothing} left, want nothing; pods and their restarts: $pods"
[ -z "$left" ] && [ "$pods" = "Running 0 Running 0 Running 0 " ]
