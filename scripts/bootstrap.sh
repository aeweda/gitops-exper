#!/usr/bin/env bash
# Hands a cluster to Argo CD: installs it, writes the credentials that can't come
# from Git (Argo CD's and Kargo's), sets the account passwords, applies root.
# Safe to re-run. Usage: scripts/bootstrap.sh <kube-context>
#
# Reads ~/.config/gitops-lab (or GITOPS_LAB_SECRETS):
#   argocd-app.env/.pem   Argo CD's GitHub App (read-only), or GIT_USERNAME/GIT_TOKEN
#   kargo-app.env/.pem    Kargo's GitHub App (read-write; optional)
#   ghcr-pull.token       read:packages token, for Kargo
# and generates argocd-accounts.env and kargo-admin.env there once.
set -euo pipefail
cd "$(dirname "$0")/.."
# shellcheck source=versions.env
source versions.env

context="${1:?usage: $0 <kube-context>}"
secrets="${GITOPS_LAB_SECRETS:-$HOME/.config/gitops-lab}"
timeout="${BOOTSTRAP_TIMEOUT:-600}"

kc() { kubectl --context "$context" "$@"; }
build() { docker run --rm --quiet --user "$(id -u):$(id -g)" -v "$PWD:/repo:ro" -w /repo "$KUSTOMIZE_IMAGE" build "$1"; }
step() { printf '\n== %s\n' "$*"; }
die() {
  echo "error: $*" >&2
  exit 1
}

# 1. Inputs, all checked before the cluster is touched.
step "Checking inputs"
kc get nodes >/dev/null 2>&1 || die "cannot reach a cluster through kube context '$context'"
grep -q "argo-cd/$ARGOCD_VERSION/" gitops/argocd/install/kustomization.yaml ||
  die "gitops/argocd/install/kustomization.yaml does not install $ARGOCD_VERSION from versions.env; keep them in step"
repo_url="$(awk '/repoURL:/ {print $2; exit}' gitops/argocd/root.yaml)"
[[ -n "$repo_url" ]] || die "no repoURL in gitops/argocd/root.yaml"

if [[ -n "${GIT_TOKEN:-}" ]]; then
  [[ -n "${GIT_USERNAME:-}" ]] || die "GIT_TOKEN is set, so GIT_USERNAME must be set too"
  credential=token
  echo "ok   repo credential: classic token for $GIT_USERNAME"
elif [[ -f "$secrets/argocd-app.env" && -f "$secrets/argocd-app.pem" ]]; then
  # shellcheck source=/dev/null
  source "$secrets/argocd-app.env"
  [[ "${APP_ID:-}" =~ ^[0-9]+$ && "${INSTALLATION_ID:-}" =~ ^[0-9]+$ ]] ||
    die "$secrets/argocd-app.env must set APP_ID and INSTALLATION_ID, both numbers (the Iv23... value on the app page is the Client ID, not the installation ID)"
  credential=app
  echo "ok   repo credential: GitHub App $APP_ID, installation $INSTALLATION_ID"
else
  die "no credential for $repo_url. Put the Argo CD GitHub App in $secrets/argocd-app.env and $secrets/argocd-app.pem, or set GIT_USERNAME and GIT_TOKEN."
fi

# Kargo's app file uses the same variable names as Argo CD's: read it in a subshell.
kargo_app_id="" kargo_installation_id=""
if [[ -f "$secrets/kargo-app.env" && -f "$secrets/kargo-app.pem" ]]; then
  # shellcheck source=/dev/null
  read -r kargo_app_id kargo_installation_id < <(source "$secrets/kargo-app.env" && echo "${APP_ID:-} ${INSTALLATION_ID:-}")
  [[ "$kargo_app_id" =~ ^[0-9]+$ && "$kargo_installation_id" =~ ^[0-9]+$ ]] ||
    die "$secrets/kargo-app.env must set APP_ID and INSTALLATION_ID, both numbers"
  echo "ok   Kargo's Git credential: GitHub App $kargo_app_id, installation $kargo_installation_id"
else
  echo "warn no Kargo GitHub App in $secrets (kargo-app.env and .pem): promotions will fail until it is there"
fi
[[ -s "$secrets/ghcr-pull.token" ]] ||
  echo "warn no $secrets/ghcr-pull.token: Kargo cannot read GHCR until it is there"

# 2. Argo CD
step "Installing Argo CD $ARGOCD_VERSION"
build gitops/argocd/install | kc apply --server-side --force-conflicts -f - >/dev/null
for deployment in argocd-redis argocd-repo-server argocd-server argocd-applicationset-controller argocd-notifications-controller; do
  kc -n argocd rollout status deployment "$deployment" --timeout="${timeout}s"
done
kc -n argocd rollout status statefulset argocd-application-controller --timeout="${timeout}s"

# 3. Repo credential
step "Writing the repo credential"
name="repo-$(basename "$repo_url" .git)"
fields=(--from-literal=type=git --from-literal=url="$repo_url")
if [[ "$credential" == app ]]; then
  fields+=(--from-literal=githubAppID="$APP_ID"
    --from-literal=githubAppInstallationID="$INSTALLATION_ID"
    --from-file=githubAppPrivateKey="$secrets/argocd-app.pem")
else
  # From a pipe, so the token never shows in a process list.
  fields+=(--from-literal=username="$GIT_USERNAME"
    --from-file=password=<(printf '%s' "$GIT_TOKEN"))
fi
kc -n argocd create secret generic "$name" "${fields[@]}" --dry-run=client -o yaml |
  kc label --local -f - argocd.argoproj.io/secret-type=repository -o yaml |
  kc apply -f - >/dev/null
echo "ok   $name for $repo_url"

# 4. Account passwords
step "Setting the account passwords"
accounts_file="$secrets/argocd-accounts.env"
fresh=0
if [[ ! -f "$accounts_file" ]]; then
  mkdir -p "$secrets"
  (
    umask 077
    printf 'DEVELOPER_PASSWORD=%s\nRELEASE_MANAGER_PASSWORD=%s\n' \
      "$(openssl rand -base64 18)" "$(openssl rand -base64 18)" >"$accounts_file"
  )
  fresh=1
  echo "set  new passwords saved in $accounts_file"
fi
# shellcheck source=/dev/null
source "$accounts_file"

# bcrypt via the pinned argocd image; the password goes in on stdin.
bcrypt() {
  # shellcheck disable=SC2016 # expanded by the shell inside the container
  docker run --rm -i --quiet --entrypoint sh "$ARGOCD_IMAGE" -c 'argocd account bcrypt --password "$(cat)"'
}
for account in developer release-manager; do
  current="$(kc -n argocd get secret argocd-secret -o jsonpath="{.data.accounts\.${account}\.password}")"
  if [[ -n "$current" && "$fresh" == 0 ]]; then
    echo "ok   $account already has its password"
    continue
  fi
  var="${account^^}_PASSWORD"
  var="${var//-/_}"
  hash="$(printf '%s' "${!var}" | bcrypt)"
  # shellcheck disable=SC2016 # a bcrypt hash starts with the literal text $2
  [[ "$hash" == '$2'* ]] || die "could not hash the $account password"
  patch="$(printf '{"stringData":{"accounts.%s.password":"%s","accounts.%s.passwordMtime":"%s"}}' \
    "$account" "$hash" "$account" "$(date -u +%Y-%m-%dT%H:%M:%SZ)")"
  kc -n argocd patch secret argocd-secret --type merge -p "$patch" >/dev/null
  echo "set  $account password"
done

# 5. Kargo's credentials, in namespaces Argo CD doesn't manage (no prune can touch
#    them): the admin account in kargo, Git and GHCR in kargo-shared-resources.
step "Writing Kargo's credentials"
for namespace in kargo kargo-shared-resources; do
  kc create namespace "$namespace" --dry-run=client -o yaml |
    kc label --local -f - pod-security.kubernetes.io/enforce=restricted -o yaml |
    kc apply -f - >/dev/null
done

kargo_admin_file="$secrets/kargo-admin.env"
fresh=0
if [[ ! -f "$kargo_admin_file" ]]; then
  (
    umask 077
    printf 'KARGO_ADMIN_PASSWORD=%s\nKARGO_TOKEN_SIGNING_KEY=%s\n' \
      "$(openssl rand -base64 18)" "$(openssl rand -hex 32)" >"$kargo_admin_file"
  )
  fresh=1
  echo "set  new Kargo admin password saved in $kargo_admin_file"
fi
# shellcheck source=/dev/null
source "$kargo_admin_file"
if kc -n kargo get secret kargo-admin >/dev/null 2>&1 && [[ "$fresh" == 0 ]]; then
  echo "ok   Kargo admin account already set"
else
  hash="$(printf '%s' "$KARGO_ADMIN_PASSWORD" | bcrypt)"
  # shellcheck disable=SC2016 # a bcrypt hash starts with the literal text $2
  [[ "$hash" == '$2'* ]] || die "could not hash the Kargo admin password"
  kc -n kargo create secret generic kargo-admin \
    --from-file=ADMIN_ACCOUNT_PASSWORD_HASH=<(printf '%s' "$hash") \
    --from-file=ADMIN_ACCOUNT_TOKEN_SIGNING_KEY=<(printf '%s' "$KARGO_TOKEN_SIGNING_KEY") \
    --dry-run=client -o yaml | kc apply -f - >/dev/null
  echo "set  Kargo admin account"
fi

kargo_credential() { # name, type, then the --from-* fields
  local name="$1" type="$2"
  shift 2
  kc -n kargo-shared-resources create secret generic "$name" "$@" --dry-run=client -o yaml |
    kc label --local -f - kargo.akuity.io/cred-type="$type" -o yaml |
    kc apply -f - >/dev/null
  echo "ok   $name ($type)"
}
if [[ -n "$kargo_app_id" ]]; then
  kargo_credential git "git" --from-literal=repoURL="$repo_url" \
    --from-literal=githubAppID="$kargo_app_id" \
    --from-literal=githubAppInstallationID="$kargo_installation_id" \
    --from-file=githubAppPrivateKey="$secrets/kargo-app.pem"
fi
if [[ -s "$secrets/ghcr-pull.token" ]]; then
  # Matches every image of this repo.
  owner_repo="$(sed -nE 's#^https://github.com/([^/]+/[^/]+)\.git$#\1#p' <<<"$repo_url")"
  kargo_credential ghcr "image" --from-literal=repoURL="^ghcr\.io/${owner_repo}/" \
    --from-literal=repoURLIsRegex=true \
    --from-literal=username="${GHCR_USERNAME:-${owner_repo%%/*}}" \
    --from-file=password=<(printf '%s' "$(cat "$secrets/ghcr-pull.token")")
fi

# 6. Projects and the root Application
step "Applying the projects and the root Application"
build gitops/argocd/projects | kc apply --server-side --force-conflicts -f - >/dev/null
kc apply -f gitops/argocd/root.yaml >/dev/null
echo "ok   root -> $repo_url"

step "Waiting for root to sync from Git"
status=""
for _ in $(seq 1 $((timeout / 5))); do
  status="$(kc -n argocd get application root -o jsonpath='{.status.sync.status} {.status.health.status}' 2>/dev/null || true)"
  [[ "$status" == "Synced Healthy" ]] && break
  sleep 5
done
if [[ "$status" != "Synced Healthy" ]]; then
  echo "root is still '${status:-unknown}' after ${timeout}s. Its conditions:" >&2
  kc -n argocd get application root -o jsonpath='{range .status.conditions[*]}  {.type}: {.message}{"\n"}{end}' >&2
  exit 1
fi
echo "ok   root is Synced and Healthy"

cat <<EOF

Argo CD now manages the cluster from $repo_url.
UI:        make argocd-ui, then https://localhost:8080 (self-signed certificate)
Accounts:  developer and release-manager; passwords in $accounts_file
Kargo:     make kargo-ui, then https://localhost:8081 as admin; password in $kargo_admin_file
EOF
