#!/usr/bin/env bash

# Legacy cron hosts can explicitly select Docker during cutover.
readonly CASSY_BACKUP_ENGINE="${CASSY_BACKUP_ENGINE:-podman}"

validate_local_container_runtime() {
  case "${CASSY_BACKUP_ENGINE}" in
    podman)
      [[ -z "${CONTAINER_HOST:-}" && -z "${CONTAINER_CONNECTION:-}" ]] ||
        die "Remote Podman connections are not allowed."
      [[ "$(podman info --format '{{.Host.ServiceIsRemote}}')" == false ]] ||
        die "A local Podman engine is required."
      ;;
    docker)
      [[ -z "${DOCKER_HOST:-}" && -z "${DOCKER_CONTEXT:-}" ]] ||
        die "Docker endpoint overrides are not allowed."
      local context
      context="$(docker context show)" || die "Cannot determine Docker context."
      [[ "$(docker context inspect "${context}" --format '{{.Endpoints.docker.Host}}')" == "unix:///var/run/docker.sock" ]] ||
        die "A local Docker engine is required."
      ;;
    *) die "CASSY_BACKUP_ENGINE must be podman or docker." ;;
  esac
}
