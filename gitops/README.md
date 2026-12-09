# gitops/

Everything Argo CD and Kargo read. CI never writes here; Kargo writes only
`environments/*/images/`.

```
gitops/
├── argocd/          Argo CD's install, projects, root app and the environments ApplicationSet
├── platform/        add-ons: cert-manager, KEDA, Kargo, KServe (one Application each)
├── cluster/         this k3d cluster: k3d.yaml creates it, the rest is its gateway
├── services/        one hardened base per service and the model, the same in every environment
├── environments/    staging, uat, prod
│   ├── common/        network policies and the routes to web, for every environment
│   └── <env>/         placement and sizing; images/ (Kargo), worker.env, namespace/
└── kargo/           the promotion pipeline: warehouse, promotion task, stages
```

## How it fits together

1. `make bootstrap` installs Argo CD and applies `argocd/root.yaml`.
2. Root deploys `cluster/`: Argo CD's setup, the add-ons and the gateway.
3. The ApplicationSet gives each environment two apps: `<env>` (the services
   and the model) and `namespace-<env>` (namespace, quota, limits, network policies, and the
   route that serves `https://web.<env>.localtest.me`).
4. A release tag publishes signed images. Kargo turns each release into
   Freight and promotes it: to staging on its own, to UAT and prod when
   someone promotes it. Each promotion commits to `environments/<env>/images/`
   and syncs that environment.

## Who changes what

| Path | Changed by |
| ---- | ---------- |
| `environments/*/images/` | Kargo, through promotions |
| everything else | people, through pull requests |
| `environments/prod/`, `argocd/`, `kargo/` | need the release manager's review (CODEOWNERS) |
