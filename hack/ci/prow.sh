#!/bin/bash
set -euxo pipefail

# Note this is the default KUBECONFIG setup kind does.
export KUBECONFIG="${KUBECONFIG:-${HOME}/.kube/config}"
# The node fault specs reboot a worker node, so they are opt-in. The CI cluster is
# disposable, so opt in here; the other job label filters them out anyway.
export DRACPU_E2E_NODE_FAULT=true
cluster="${CLUSTER_NAME:-dra-driver-cpu}"

collect_crio_artifacts() {
	if [[ -z ${ARTIFACTS:-} ]] || ! kind get clusters 2>/dev/null | grep -Fxq "$cluster"; then
		return
	fi
	mkdir -p "$ARTIFACTS"
	kind export logs --name "$cluster" "$ARTIFACTS/kind" || true
	kubectl --request-timeout=15s get pods -A -o wide >"$ARTIFACTS/pods.txt" 2>&1 || true
	kubectl --request-timeout=15s get resourceslices -o yaml >"$ARTIFACTS/slices.yaml" 2>&1 || true
	kubectl --request-timeout=15s logs -n kube-system -l app=dracpu --all-containers --prefix >"$ARTIFACTS/driver.log" 2>&1 || true
	for node in $(kind get nodes --name "$cluster" 2>/dev/null); do
		docker exec "$node" journalctl -u crio --no-pager >"$ARTIFACTS/${node}-crio.log" 2>&1 || true
	done
}

if [[ ${KIND_NODE_RUNTIME:-containerd} == "crio" ]]; then
	trap collect_crio_artifacts EXIT
fi

make ci-kind-setup

if [[ ${KIND_NODE_RUNTIME:-containerd} == "crio" ]]; then
	# Fail rather than silently running containerd tests under a CRI-O job name.
	kubectl wait --for=condition=Ready nodes --all --timeout=180s
	versions=$(kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name} {.status.nodeInfo.containerRuntimeVersion}{"\n"}{end}')
	echo "$versions"
	if [[ -z $versions ]] || grep -qv ' cri-o://' <<<"$versions"; then
		echo "expected every node to run cri-o" >&2
		exit 1
	fi
	for node in $(kind get nodes --name "$cluster"); do
		docker exec "$node" test -S /var/run/nri/nri.sock
	done
fi

make test-e2e
