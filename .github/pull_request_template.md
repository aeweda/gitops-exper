## What changes

<!-- One or two sentences. -->

## Why

<!-- The problem or requirement (R-ID from Plan.md, if there is one). -->

## How I checked it

- [ ] `make test` passes (if `src/` changed)
- [ ] `make lint` passes
- [ ] Tried in staging or UAT first (if `gitops/environments/prod/` changed)

## Checklist

- [ ] No image digest edited by hand under `gitops/environments/`: image versions move only through Kargo promotions.
- [ ] No secret or credential committed, not even encoded: credentials come from `~/.config/gitops-lab` when the cluster is created or bootstrapped.
- [ ] Every new action or image is pinned to a commit SHA or a digest.
