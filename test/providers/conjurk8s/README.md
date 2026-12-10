# Conjur provider K8s-mode tests

IT-07: in a Kubernetes cluster, the Conjur provider in K8s mode logs in with the
real `authn-k8s` authenticator and, while the authenticator endpoint is
partitioned, keeps serving secrets with its cached access token until Conjur
rejects the token as expired.

## TestIT07_K8sCachedTokenPartition

The test runs in a pod, as a Job (`manifests/test-job.yaml`), because authn-k8s
only authenticates a pod: the client sends Conjur a certificate signing request,
Conjur looks the pod up in the Kubernetes API and execs into its container to
write the signed client certificate, and the client then authenticates with it
over mutual TLS.

The provider's `CONJUR_AUTHN_URL` points at a TCP proxy in the test process, and
`CONJUR_APPLIANCE_URL` at Conjur directly. The proxy forwards raw TCP, so mutual
TLS is unchanged. Blocking the proxy partitions authentication only: retrieval
keeps reaching Conjur, which rejects an expired token with a 401. Blocking all of
Conjur would fail retrieval as unreachable (`retrieve_failed`) instead.

Conjur issues host tokens that live for 5 seconds
(`CONJUR_HOST_AUTHORIZATION_TOKEN_TTL`), and the provider refreshes every second
(`CONJUR_TOKEN_TIMEOUT`). The test:

1. Logs in through the proxy, blocks it, and reads the cached token's own `exp`
   claim from `/run/conjur/access-token`. It fails if less than 3 seconds of
   token life is left, since the check would then prove nothing.
2. Gets the secret with the cached token until half a second before `exp`, and
   checks that the refresh loop's WARN, `Conjur provider could not authenticate,
   retrying in ...`, appears and that the secret is still served after it.
3. Gets `auth_failed` ("Failed to authenticate with Conjur", with the
   `CONJUR_AUTHN_URL` hint) within 3 seconds after `exp`, and not before half a
   second short of it.

The refresh loop issues a new token every second, so the token in use when the
proxy is blocked was issued shortly before it, however long the login took.
Timing from the login instead of from `exp` would let a slow login shorten the
serving check until a provider that refuses requests after the first failed
refresh passes.

Every `GetValues` call is bounded, so a hang fails the test. The binary is built
with the race detector.

## Setup

`./start`:

- creates a kind cluster with a unique name, with its kubeconfig in `.state/`
  (git-ignored; your `~/.kube/config` is not changed),
- installs Conjur OSS with the `cyberark/conjur-oss` Helm chart, with a
  throwaway data key, `authn,authn-k8s/it07` enabled and a certificate that
  also names `localhost`, the proxy's host, and sets the token TTL,
- loads `policy.yml`, initialises the authenticator's CA and sets the secret,
- loads the repository's `secretless-dev` image (`bin/build`) into kind. Locally,
  if its architecture isn't the node's (an arm64 Mac, as `bin/build` builds
  amd64), `start` first builds a copy for the node's architecture with
  `--build-arg GOARCH=...`, on the runner.

The policy's host annotations, and the Job's namespace, service account and
container name, must match. The Job's namespace has a RoleBinding to the
chart's `conjur-conjur-authenticator` ClusterRole, which lets Conjur look up and
exec into the pod. The container needs a shell, for the certificate injection.

`start`, `test` and `stop` run on the runner, which needs only Docker and bash.
They prepare what needs the runner (the test image, see above), then run the
script in `container/` (`up`, `run-test`, `down`) in a tools container
(`Dockerfile.tools`: kind, kubectl, helm and the docker CLI. kind and kubectl are
pinned and checksum-verified, helm is pinned by the base image). The container gets the Docker socket, so
kind's node and the images are the runner's Docker daemon's, and joins kind's
Docker network to reach the API server by the node's name, the same on Linux and
macOS. The scripts unset `DOCKER_DEFAULT_PLATFORM`, so the node runs on the
daemon's native architecture.

## Running

```sh
./start
./test
./stop               # KEEP_KIND=true ./stop keeps the cluster for debugging
```

or, from the repository root, `./bin/run_integration conjurk8s`.

The test runs `go test -race` in the `secretless-dev` image, like the other
integration tests. CI builds it with `bin/build`. If there is no
`secretless-dev:latest` of the node's architecture, `start` builds one from
`Dockerfile.dev`, so `bin/build` is optional locally.

That build needs `go.mod` to be resolvable, which the `latest` `replace`
directives of the CyberArk modules are not. In CI, the Jenkinsfile resolves
them and vendors the dependencies. Locally, resolve them to versions or local
checkouts, run `go mod tidy` and `go mod vendor` (`vendor/` is git-ignored), and
before committing, follow the `go.mod` rule in `AGENTS.md`: restore `latest`
with its one-liner and verify it with the `grep`.

To debug with the cluster kept (`KEEP_KIND=true ./stop`), run kubectl in the
tools container, which reaches the cluster by the node's name on kind's Docker
network, where the host does not:

```sh
docker run --rm --network kind --volume "$PWD/.state:/state" \
  --env KUBECONFIG=/state/kubeconfig secretless-it07-tools \
  kubectl -n it07 logs job/it07
```

The same works for `-n conjur logs deploy/conjur-conjur-oss -c conjur-oss`.
