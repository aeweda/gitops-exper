#!/usr/bin/env bash
# Runs k3d: the installed binary, or the pinned image (Docker is enough).
# It runs as you, and mounts ~/.kube and ~/.config/k3d at the same paths, because
# Docker bind-mounts k3d's files from there into the nodes.
set -euo pipefail

if command -v k3d >/dev/null 2>&1; then
  exec k3d "$@"
fi

root="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=versions.env
source "$root/versions.env"
export K3D_IMAGE_TOOLS K3D_IMAGE_LOADBALANCER

socket=/var/run/docker.sock
socket_gid="$(stat -c %g "$socket" 2>/dev/null || stat -f %g "$socket")"
mkdir -p "$HOME/.kube" "$HOME/.config/k3d"

# A writable /tmp for non-root, and the GHCR login as environment variables.
exec docker run --rm -i \
  --user "$(id -u):$socket_gid" \
  --tmpfs /tmp:mode=1777 \
  -e HOME="$HOME" \
  -e K3D_IMAGE_TOOLS -e K3D_IMAGE_LOADBALANCER \
  -e GHCR_USERNAME -e GHCR_TOKEN \
  -v "$socket:$socket" \
  -v "$HOME/.kube:$HOME/.kube" \
  -v "$HOME/.config/k3d:$HOME/.config/k3d" \
  -v "$PWD:$PWD" -w "$PWD" \
  "$K3D_IMAGE" "$@"
