# CI

> This is the canonical GitLab pipeline. The GitHub mirror runs the same lint, test and chart jobs
> in `.github/workflows/ci.yml` and publishes nothing.

Pipeline overview: `.gitlab-ci.yml` (lint, lint:chart, test, build:image on every MR and on main; manual
`e2e`; release jobs on tags). See `docs/deployment.md` for releases.

## The e2e job (kind in docker-in-docker)

`e2e` runs `make kind-up kind-smoke`, then `make kind-deploy` (the full chart flow of
`hack/kind-deploy.sh`: build and load the images, helm install, build -> template -> lease ->
credentials -> release through the in-cluster Service, webhooks, status UI smoke), then
`make kind-undeploy` and `make test-e2e` against one kind cluster created inside a `docker:dind`
service. The release and its CRDs are removed before the kubebuilder suite, which installs its own
CRDs and controller. It is green on the shared VM runner `vm-gitlab-runner-3-alpha` (about 21 minutes
cold: about 7 for the cluster with Agones, snapshot controller, csi-hostpath and MetalLB, about 4 for
the chart flow's image build and 2 for its smoke, about 8 for the Go suite).

What the job needs, and why:

- Runner: a VM runner (`vm-gitlab-runner-3-alpha`/`-bravo`) whose docker executor allows the dind
  service to run privileged with cgroup v2. The LXC runners `ct-gitlab-runner-1/2` are not used.
- The daemon is reached without TLS: `DOCKER_HOST=tcp://docker:2375`, `DOCKER_TLS_CERTDIR=""`.
- `KIND_API_SERVER_HOST=docker`: the kind API server runs inside the dind service, so
  `hack/kind-up.sh` binds it to 0.0.0.0, adds the hostname to the certificate and rewrites the
  kubeconfig to `https://docker:<port>`.
- Docker CLI from the static tarball (`DOCKER_CLI_VERSION`) and the buildx plugin (`BUILDX_VERSION`).
  The golang image has no docker CLI, and Debian's `docker.io` (20.10) is rejected by the dind 29
  daemon ("client version 1.41 is too old"). Without buildx the CLI falls back to the legacy builder,
  which loses `./cmd` because of the Dockerfile's `.dockerignore` (`**` plus `!**/*.go`), so the image
  build fails with "stat /workspace/cmd: directory not found".
- `jq` (static binary, `JQ_VERSION`): the golang image has none and `hack/kind-deploy.sh` and
  `hack/kind-ui-smoke.sh` parse the API's JSON with it (without it the step fails with exit 127).
- `kubectl port-forward` needs nothing special in dind: it tunnels through the API server
  (`https://docker:<port>`) and binds 127.0.0.1 in the job container. `kind load docker-image` talks to
  the dind daemon through `DOCKER_HOST`.
- kubectl and helm are downloaded for the pinned versions.
- `needs: []`: the job does not use artifacts of `test`, so it can start right away.

Run it by playing the manual job in an MR pipeline. `make kind-undeploy` and `make kind-down` run in `after_script`; the dind
service is destroyed with the job anyway.

## Runner notes

- `ct-gitlab-runner-1` has run out of disk before; image-heavy jobs (build:image, e2e) belong on the VM
  runners.
- Cache uploads to the runner cache occasionally answer 500 and are retried; this does not fail the job.
