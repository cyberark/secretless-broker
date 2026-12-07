#!/bin/bash
# Shared by start, test and stop. Sourced, not executed.

# kind pulls its node image, and the scripts build images, for the host's
# architecture. A DOCKER_DEFAULT_PLATFORM left in the environment, e.g. for
# amd64 emulation on an arm64 Mac, would make kind start an emulated node.
unset DOCKER_DEFAULT_PLATFORM

readonly CONJUR_CHART_VERSION=2.1.2
readonly CONJUR_CHART_REPO=https://cyberark.github.io/helm-charts

# The authn-k8s authenticator ID and the test namespace, see policy.yml and
# manifests/test-job.yaml.
readonly AUTHENTICATOR_ID=it07
readonly CONJUR_NAMESPACE=conjur
readonly TEST_NAMESPACE=it07
# CI builds this with bin/build; see start for local builds.
readonly TEST_IMAGE=secretless-dev:latest

# CONJUR_HOST_AUTHORIZATION_TOKEN_TTL, in seconds. Must match hostTokenTTL in
# conjur_k8s_test.go.
readonly HOST_TOKEN_TTL=5

test_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly test_dir
repo_dir="$(cd "$test_dir/../../.." && pwd)"
readonly repo_dir

# Everything a run creates lives under state_dir, so that stop can clean up
# and the user's ~/.kube/config is never touched.
readonly state_dir="$test_dir/.state"
export KUBECONFIG="$state_dir/kubeconfig"

announce() {
  echo "++++ $*"
}

# cluster_name is unique per run, so runs on the same agent don't collide. It
# is kept in state_dir for test and stop.
cluster_name() {
  cat "$state_dir/cluster-name"
}

# in_tools_container runs a script of container/ in a tools container
# (Dockerfile.tools, built on first use) and returns its status. The container
# gets the Docker socket, so that kind creates its node on the runner's Docker
# daemon, and the repository at the same path as on the runner. kind, kubectl
# and helm exist only in the container; the runner needs only Docker.
in_tools_container() {
  local image=secretless-it07-tools
  # Cached layers make this instant unless Dockerfile.tools changed.
  docker build --quiet --tag "$image" - < "$test_dir/Dockerfile.tools" >/dev/null

  # Run as the runner's user, so that the files written to .state/ are not
  # owned by root, with the group of the Docker socket, as seen in a container.
  local socket_gid
  socket_gid="$(docker run --rm --volume /var/run/docker.sock:/var/run/docker.sock \
    "$image" stat -c %g /var/run/docker.sock)"

  docker run --rm \
    --user "$(id -u):$(id -g)" --group-add "$socket_gid" \
    --volume /var/run/docker.sock:/var/run/docker.sock \
    --volume "$repo_dir:$repo_dir" \
    --workdir "$test_dir" \
    --env HOME=/tmp \
    --env KEEP_KIND="${KEEP_KIND:-false}" \
    "$image" bash "$test_dir/container/$1"
}

# connect_cluster joins the container to kind's Docker network and writes a
# kubeconfig that reaches the API server by the node's name there, so it works
# the same on Linux and macOS runners.
connect_cluster() {
  mkdir -p "$state_dir"
  docker network connect kind "$(hostname)"
  kind get kubeconfig --internal --name "$(cluster_name)" > "$KUBECONFIG"
}

# conjur_pod prints the name of the running Conjur pod. A pod that is being
# deleted stays Running until it is gone, e.g. the old one after the rollout
# that sets the token TTL, and commands run in it are killed (exit code 137).
conjur_pod() {
  local pod
  pod="$(kubectl -n "$CONJUR_NAMESPACE" get pod -l app=conjur-oss -o go-template='{{range .items}}{{if and (not .metadata.deletionTimestamp) (eq .status.phase "Running")}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}' | head -n 1)"
  [[ -n "$pod" ]] || { echo "ERROR: no running Conjur pod that is not being deleted" >&2; return 1; }
  echo "$pod"
}

# conjur_exec runs a command in the Conjur server container.
conjur_exec() {
  kubectl -n "$CONJUR_NAMESPACE" exec -i "$(conjur_pod)" -c conjur-oss -- "$@"
}
