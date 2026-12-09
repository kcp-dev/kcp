---
description: >
    Updating kcp's Pointer To Kubernetes Fork
---

# Updating kcp's Pointer To Kubernetes Fork

If changes have been made to the `kcp-dev/kubernetes` fork, they will not automatically be built
into kcp, as the version is pinned there. As a result, you will need to create a PR, updating the
reference in `kcp-dev/kcp` to point to the updated branches. To make this easier, we use the
following script:

```sh
BRANCH=<k8s-fork-branch> BUMP_STAGING_MODULES=true ./hack/bump-k8s.sh
```

`BRANCH` refers to the branch name `kcp-dev/kubernetes` (e.g `kcp-1.37.0`).
`BUMP_STAGING_MODULES` instructs the script to also update all staging modules. This is what you want
99% of the time.

The following process is applicable to both `main` as well as `release-*` branches. Keep in mind that
different release branches most likely are built against different kubernetes fork branches as well.

## Troubleshooting

If the push to `kcp-dev/kubernetes` was very recent, sometimes the go proxy has not picked up the
sum for it yet and will return a not found for the version you are trying to fetch. In these cases
it is fine to make use of `GONOSUMDB`:

```sh
GONOSUMDB=github.com/kcp-dev/kubernetes BUMP_STAGING_MODULES=true BRANCH=<k8s-fork-branch> ./hack/bump-k8s.sh
```
