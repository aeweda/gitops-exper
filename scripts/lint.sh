#!/usr/bin/env bash
# Repo checks, same locally (`make lint`) and in CI: kustomize build + strict
# kubeconform, gitleaks (tree and history), actionlint, shellcheck. Each tool
# runs from a pinned image, so Docker is enough.
set -euo pipefail
cd "$(dirname "$0")/.."
# shellcheck source=versions.env
source versions.env

KUSTOMIZE="$KUSTOMIZE_IMAGE"
KUBECONFORM=ghcr.io/yannh/kubeconform:v0.8.0@sha256:faffaf43f95aa6425306e1ab8d6fcad72acb9049158f38e574c085ea1ec0f64e
GITLEAKS=ghcr.io/gitleaks/gitleaks:v8.30.1@sha256:c00b6bd0aeb3071cbcb79009cb16a60dd9e0a7c60e2be9ab65d25e6bc8abbb7f
ACTIONLINT=rhysd/actionlint:1.7.12@sha256:b1934ee5f1c509618f2508e6eb47ee0d3520686341fec936f3b79331f9315667
SHELLCHECK=koalaman/shellcheck:v0.12.0@sha256:58f379f5dc85dd049c9795f66706745f7cf9c8638f5149f4a5b87c0d42de4149

# Manifests must validate against the oldest Kubernetes the lab supports.
KUBERNETES_VERSION=1.32.0
# CRD schemas from the community catalog, pinned to one commit.
CRD_SCHEMAS='https://raw.githubusercontent.com/datreeio/CRDs-catalog/b47880ea17febcd167ee477066b2dee882a5c37a/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json'
# Kinds with no schema anywhere (the CRDs themselves; their resources are checked).
KUBECONFORM_SKIP="${KUBECONFORM_SKIP:-CustomResourceDefinition}"

failed=0
fail() {
  echo "FAIL: $*" >&2
  failed=1
}

# docker run as the calling user, with the repo mounted read-only at /repo.
in_container() { docker run --rm --quiet --user "$(id -u):$(id -g)" -v "$PWD:/repo:ro" -w /repo "$@"; }

echo "== kustomize build | kubeconform"
mapfile -t dirs < <(
  find . -name kustomization.yaml -not -path './.git/*' -not -path './src/*' -print0 |
    xargs -0 -r grep -L '^kind: Component' |
    xargs -r -n1 dirname | sed 's|^\./||' | sort
)
if ((${#dirs[@]} == 0)); then
  echo "skip (no kustomizations yet)"
fi
for dir in "${dirs[@]}"; do
  if ! manifests=$(in_container "$KUSTOMIZE" build "$dir" 2>&1); then
    fail "kustomize build $dir"
    printf '%s\n' "$manifests" >&2
    continue
  fi
  if printf '%s\n' "$manifests" | docker run --rm --quiet -i "$KUBECONFORM" \
    -strict -summary -kubernetes-version "$KUBERNETES_VERSION" \
    -schema-location default -schema-location "$CRD_SCHEMAS" \
    ${KUBECONFORM_SKIP:+-skip "$KUBECONFORM_SKIP"} -; then
    echo "ok   $dir"
  else
    fail "kubeconform $dir"
  fi
done

echo "== gitleaks"
if in_container "$GITLEAKS" dir --redact --no-banner /repo; then
  echo "ok   working tree"
else
  fail "gitleaks found a secret in the working tree"
fi
if git rev-parse --verify --quiet HEAD >/dev/null; then
  if in_container "$GITLEAKS" git --redact --no-banner /repo; then
    echo "ok   history"
  else
    fail "gitleaks found a secret in the Git history"
  fi
else
  echo "skip history (no commits yet)"
fi

echo "== actionlint"
if [[ -d .github/workflows ]]; then
  if in_container "$ACTIONLINT" .github/workflows/*.yaml; then echo "ok   .github/workflows"; else fail "actionlint"; fi
fi

echo "== shellcheck"
mapfile -t scripts < <(find . -name '*.sh' -not -path './.git/*' | sed 's|^\./||' | sort)
if ((${#scripts[@]} > 0)); then
  # -x follows `source` lines, such as scripts reading versions.env.
  if in_container "$SHELLCHECK" -x "${scripts[@]}"; then
    echo "ok   ${scripts[*]}"
  else
    fail "shellcheck"
  fi
fi

if ((failed)); then
  echo "FAILED" >&2
  exit 1
fi
echo "PASS"
