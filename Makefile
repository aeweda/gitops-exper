# Entry points for the lab; `make` lists them. Targets only wrap scripts and tools.
SHELL := bash
.SHELLFLAGS := -euo pipefail -c
.DEFAULT_GOAL := help
MAKEFLAGS += --no-print-directory

include versions.env

CLUSTER ?= gitops-lab
# Every kubectl call names its context, so the lab never touches another cluster.
CONTEXT ?= k3d-$(CLUSTER)
# k3d from PATH, or from the image pinned in versions.env.
K3D ?= scripts/k3d.sh
KUBECTL ?= kubectl
# Credentials live here, never in the repo.
GITOPS_LAB_SECRETS ?= $(HOME)/.config/gitops-lab
# GHCR user the nodes pull as (with ghcr-pull.token); defaults to the repo owner.
GHCR_USERNAME ?= $(shell sed -nE 's#^ *repoURL: https://github.com/([^/]+)/.*#\1#p' gitops/argocd/root.yaml)

.PHONY: help up down cluster bootstrap argocd-ui kargo-ui port-forward lab-ca nodes test test-arbitrary-uid load chat-load lint

help: ## List the targets
	@grep -hE '^[a-z-]+:.*## ' Makefile | awk -F':.*## ' '{printf "  %-10s %s\n", $$1, $$2}'

up: cluster bootstrap ## Create the local cluster, then hand it to Argo CD

cluster: ## Create the k3d cluster: 1 server, 3 agents, env labels, prod taint, registry login
	@if $(K3D) cluster get $(CLUSTER) >/dev/null 2>&1; then \
	  echo "Cluster $(CLUSTER) already exists."; \
	else \
	  token="$(GITOPS_LAB_SECRETS)/ghcr-pull.token"; \
	  [[ -s "$$token" ]] || { echo "error: no $$token (a classic token with only read:packages; GHCR accepts no other kind)" >&2; exit 1; }; \
	  [[ -n "$(GHCR_USERNAME)" ]] || { echo "error: set GHCR_USERNAME" >&2; exit 1; }; \
	  GHCR_USERNAME="$(GHCR_USERNAME)" GHCR_TOKEN="$$(cat "$$token")" \
	    $(K3D) cluster create $(CLUSTER) --config gitops/cluster/k3d.yaml --image "$(K3S_IMAGE)"; \
	fi
	$(KUBECTL) --context $(CONTEXT) wait --for=condition=Ready nodes --all --timeout=180s
	@# k3s installs Traefik through a Helm job, so its Deployment appears a little
	@# later. Ports 80 and 443 answer only once it is rolled out.
	@echo "Waiting for Traefik to serve ports 80 and 443..."
	@for i in $$(seq 1 60); do \
	  $(KUBECTL) --context $(CONTEXT) -n kube-system get deployment traefik >/dev/null 2>&1 && break; \
	  sleep 5; \
	done
	$(KUBECTL) --context $(CONTEXT) -n kube-system rollout status deployment traefik --timeout=300s
	@$(MAKE) nodes

bootstrap: ## Install Argo CD on CONTEXT and hand over control
	scripts/bootstrap.sh $(CONTEXT)

argocd-ui: ## Open the Argo CD UI on https://localhost:8080
	@echo "Argo CD: https://localhost:8080 (https; self-signed certificate). Ctrl-C to stop."
	@$(MAKE) port-forward NAMESPACE=argocd SERVICE=argocd-server PORTS=8080:443

kargo-ui: ## Open the Kargo UI on https://localhost:8081 (user admin)
	@echo "Kargo: https://localhost:8081 (https; self-signed certificate). User admin, password in $(GITOPS_LAB_SECRETS)/kargo-admin.env. Ctrl-C to stop."
	@$(MAKE) port-forward NAMESPACE=kargo SERVICE=kargo-api PORTS=8081:443

# kubectl drops the tunnel when one connection resets (e.g. http:// instead of
# https://), so it restarts until Ctrl-C.
port-forward:
	@while :; do \
	  $(KUBECTL) --context $(CONTEXT) -n $(NAMESPACE) port-forward svc/$(SERVICE) $(PORTS) || true; \
	  echo "Tunnel to $(SERVICE) dropped; reconnecting. (Use https://, not http://.)"; \
	  sleep 1; \
	done

lab-ca: ## Save the lab CA certificate, to trust https://web.<env>.localtest.me
	@$(KUBECTL) --context $(CONTEXT) -n cert-manager get secret lab-root-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > $(GITOPS_LAB_SECRETS)/lab-ca.crt
	@echo "Saved $(GITOPS_LAB_SECRETS)/lab-ca.crt. Try: curl --cacert $(GITOPS_LAB_SECRETS)/lab-ca.crt https://web.staging.localtest.me"

nodes: ## Show each node's environment label and taint
	@$(KUBECTL) --context $(CONTEXT) get nodes \
	  -o custom-columns='NAME:.metadata.name,ENV:.metadata.labels.lab\.smartcube\.io/env,TAINTS:.spec.taints[*].effect,VERSION:.status.nodeInfo.kubeletVersion'

down: ## Delete the local cluster
	$(K3D) cluster delete $(CLUSTER)

test: ## Unit tests, then the read-only arbitrary-UID smoke test of the images
	src/smoke.sh

test-arbitrary-uid: ## Run staging's services under an OpenShift-style arbitrary UID
	scripts/test-arbitrary-uid.sh $(CONTEXT)

load: ## Queue jobs in ENV (default staging) to watch KEDA scale the worker
	CONTEXT=$(CONTEXT) scripts/load.sh $(or $(ENV),staging) $(or $(JOBS),200)

chat-load: ## Keep ENV's model busy (CHATS at once, DURATION seconds) to watch KEDA scale it
	CONTEXT=$(CONTEXT) scripts/chat-load.sh $(or $(ENV),staging) $(or $(CHATS),6) $(or $(DURATION),150)

lint: ## Manifests, secrets, workflows and scripts (same as CI)
	scripts/lint.sh
