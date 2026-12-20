#!/usr/bin/env bash
# ==============================================================================
# Cassy by AzureDevID
# BackupToR2.sh
#
# Automated encrypted PostgreSQL backups to private Cloudflare R2 storage.
#
# Backup pipeline:
#   PostgreSQL custom-format dump
#   -> GPG symmetric encryption
#   -> SHA-256 integrity manifest
#   -> R2 hourly backup
#   -> Remote object verification
#   -> Daily/monthly retention promotion
#   -> Prometheus freshness metrics
#
# Security:
#   - No unencrypted database dump is written to disk.
#   - AES256 encryption with iterated and salted SHA512 S2K.
#   - GPG Modification Detection Code (MDC).
#   - Private temporary working directory.
#   - Passphrase passed through a dedicated file descriptor.
#   - Explicit private backup bucket.
#   - TLS verification enabled.
#
# Retention:
#   hourly/  : Every successful backup.
#   daily/   : First complete backup for each UTC day.
#   monthly/ : First complete backup for each UTC month.
#
# Retention expiration is managed by R2 lifecycle rules.
# This script does not delete remote backup objects.
#
# Required environment:
#   R2_ENDPOINT
#   AWS_ACCESS_KEY_ID
#   AWS_SECRET_ACCESS_KEY
#   BACKUP_ENCRYPTION_PASSPHRASE
#
# Optional environment:
#   DB_CONTAINER
#   DB_USER
#   DB_NAME
#   R2_BACKUP_BUCKET
#   R2_BACKUP_PREFIX
#   BACKUP_TIMEOUT_S
#   BACKUP_AWS_TIMEOUT_S
#   BACKUP_LOCK_TIMEOUT_S
#   BACKUP_LOCK_HELD
#   BACKUP_LOCK_FILE
#   METRICS_TEXTFILE_DIR
#   BACKUP_ALLOW_INSECURE_ENDPOINT
#
# Runbook:
#   docs/Setup/BackupAndRestore.md
# ==============================================================================

set -Eeuo pipefail

# shellcheck source=ContainerRuntime.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/ContainerRuntime.sh"

# Disable shell tracing before processing credentials.
set +x

umask 077

export LC_ALL=C
export TZ=UTC

export AWS_PAGER=""
export AWS_CLI_AUTO_PROMPT=off
export AWS_EC2_METADATA_DISABLED=true

export AWS_RETRY_MODE=standard
export AWS_MAX_ATTEMPTS=5

export AWS_DEFAULT_REGION="${AWS_DEFAULT_REGION:-auto}"

unset AWS_ENDPOINT_URL
unset AWS_ENDPOINT_URL_S3


# ==============================================================================
# Configuration
# ==============================================================================

readonly DB_CONTAINER="${DB_CONTAINER:-CassyPostgresProd}"
readonly DB_USER="${DB_USER:-cassy_backup}"
readonly DB_NAME="${DB_NAME:-cassy_prod}"

readonly R2_BACKUP_BUCKET="${R2_BACKUP_BUCKET:-cassy-backups}"
readonly R2_BACKUP_PREFIX="${R2_BACKUP_PREFIX:-backups}"
readonly R2_ENDPOINT="${R2_ENDPOINT:-}"

readonly BACKUP_TIMEOUT_S="${BACKUP_TIMEOUT_S:-1800}"
readonly AWS_TIMEOUT_S="${BACKUP_AWS_TIMEOUT_S:-600}"

readonly LOCK_TIMEOUT_S="${BACKUP_LOCK_TIMEOUT_S:-300}"
readonly LOCK_FILE="${BACKUP_LOCK_FILE:-/tmp/cassy-backup.lock}"
readonly LOCK_HELD="${BACKUP_LOCK_HELD:-false}"

readonly ALLOW_INSECURE_ENDPOINT="${BACKUP_ALLOW_INSECURE_ENDPOINT:-false}"

readonly METRICS_DIR="${METRICS_TEXTFILE_DIR:-/var/lib/cassy/metrics}"

readonly MIN_BACKUP_BYTES=64

readonly GPG_CIPHER="AES256"
readonly GPG_DIGEST="SHA512"
readonly GPG_S2K_COUNT=65011712

readonly SHA256_RE='^[a-f0-9]{64}$'
readonly IDENTIFIER_RE='^[a-zA-Z_][a-zA-Z0-9_]{0,62}$'

BACKUP_DIR=""
BACKUP_FILE=""
CHECKSUM_FILE=""
GPG_HOME=""
METRICS_TEMP_FILE=""

TIMESTAMP=""
BACKUP_NAME=""
BACKUP_SIZE=0
BACKUP_SHA256=""

BASE_URI=""
HOURLY_KEY=""
CHECKSUM_KEY=""

BACKUP_STARTED_AT="${SECONDS}"


# ==============================================================================
# Logging and lifecycle
# ==============================================================================

log() {
    printf '[BACKUP] %s\n' "$*"
}

warn() {
    printf '[BACKUP WARNING] %s\n' "$*" >&2
}

die() {
    printf '[BACKUP ERROR] %s\n' "$*" >&2
    exit 1
}

cleanup() {
    local exit_code=$?

    trap - EXIT

    set +e

    if [[ -n "${GPG_HOME}" && -d "${GPG_HOME}" ]]; then
        if command -v gpgconf >/dev/null 2>&1; then
            gpgconf \
                --homedir "${GPG_HOME}" \
                --kill gpg-agent >/dev/null 2>&1 || true
        fi
    fi

    if [[ -n "${METRICS_TEMP_FILE}" ]]; then
        rm -f -- "${METRICS_TEMP_FILE}" || true
    fi

    if [[ -n "${BACKUP_DIR}" &&
          -d "${BACKUP_DIR}" &&
          "${BACKUP_DIR##*/}" == cassy-backup.* ]]; then
        rm -rf -- "${BACKUP_DIR}" ||
            warn "Unable to remove temporary backup directory."
    fi

    if (( exit_code != 0 )); then
        warn "Backup operation failed."
        warn "Remote objects may be incomplete."
        warn "Success metrics were not intentionally advanced."
    fi

    exit "${exit_code}"
}

trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM


# ==============================================================================
# Preflight validation
# ==============================================================================

require_commands() {
    local executable

    for executable in \
        "${CASSY_BACKUP_ENGINE}" \
        gpg \
        aws \
        flock \
        timeout \
        mktemp \
        sha256sum \
        stat \
        date \
        chmod \
        mkdir \
        rm \
        mv \
        awk \
        grep
    do
        command -v "${executable}" >/dev/null 2>&1 ||
            die "Required command not found: ${executable}"
    done
}

validate_positive_integer() {
    local name="$1"
    local value="$2"
    local maximum="$3"

    [[ "${value}" =~ ^[1-9][0-9]{0,5}$ ]] ||
        die "${name} must be a positive integer."

    (( value <= maximum )) ||
        die "${name} exceeds maximum allowed value."
}

validate_boolean() {
    local name="$1"
    local value="$2"

    case "${value}" in
        true | false)
            ;;

        *)
            die "${name} must be true or false."
            ;;
    esac
}

validate_environment() {
    [[ "${DB_NAME}" =~ ${IDENTIFIER_RE} ]] ||
        die "Invalid PostgreSQL database name."

    [[ "${DB_USER}" =~ ${IDENTIFIER_RE} ]] ||
        die "Invalid PostgreSQL backup role."

    [[ "${DB_CONTAINER}" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ ]] ||
        die "Invalid database container name."

    [[ "${R2_BACKUP_BUCKET}" =~ ^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$ ]] ||
        die "Invalid R2 backup bucket name."

    case "${R2_BACKUP_BUCKET}" in
        cassy-media | mycaffe-media)
            die "Database backups must not use a public media bucket."
            ;;
    esac

    [[ "${R2_BACKUP_PREFIX}" =~ ^[a-zA-Z0-9_-]+(/[a-zA-Z0-9_-]+)*$ ]] ||
        die "Invalid R2 backup prefix."

    [[ -n "${AWS_ACCESS_KEY_ID:-}" ]] ||
        die "AWS_ACCESS_KEY_ID is required."

    [[ -n "${AWS_SECRET_ACCESS_KEY:-}" ]] ||
        die "AWS_SECRET_ACCESS_KEY is required."

    [[ -n "${BACKUP_ENCRYPTION_PASSPHRASE:-}" ]] ||
        die "BACKUP_ENCRYPTION_PASSPHRASE is required."

    (( ${#BACKUP_ENCRYPTION_PASSPHRASE} >= 32 )) ||
        die "Backup encryption passphrase must contain at least 32 characters."

    [[ "${BACKUP_ENCRYPTION_PASSPHRASE}" != *$'\n'* &&
       "${BACKUP_ENCRYPTION_PASSPHRASE}" != *$'\r'* ]] ||
        die "Backup encryption passphrase must not contain line breaks."

    validate_positive_integer \
        "BACKUP_TIMEOUT_S" \
        "${BACKUP_TIMEOUT_S}" \
        14400

    validate_positive_integer \
        "BACKUP_AWS_TIMEOUT_S" \
        "${AWS_TIMEOUT_S}" \
        3600

    validate_positive_integer \
        "BACKUP_LOCK_TIMEOUT_S" \
        "${LOCK_TIMEOUT_S}" \
        3600

    validate_boolean \
        "BACKUP_LOCK_HELD" \
        "${LOCK_HELD}"

    validate_boolean \
        "BACKUP_ALLOW_INSECURE_ENDPOINT" \
        "${ALLOW_INSECURE_ENDPOINT}"

    validate_endpoint

    # Do not expose the encryption passphrase through child-process
    # environment variables. GPG receives it through file descriptor 3.
    export -n BACKUP_ENCRYPTION_PASSPHRASE
}

validate_endpoint() {
    if [[ "${R2_ENDPOINT}" =~ ^https://[a-fA-F0-9]{32}\.r2\.cloudflarestorage\.com/?$ ]]; then
        return 0
    fi

    # Explicit exception for isolated CI S3Mock environments.
    if [[ "${ALLOW_INSECURE_ENDPOINT}" == "true" &&
          "${R2_ENDPOINT}" =~ ^http://(127\.0\.0\.1|localhost):[0-9]{1,5}/?$ ]]; then
        warn "Using an insecure loopback S3 endpoint for testing."
        return 0
    fi

    die "R2_ENDPOINT must be an HTTPS Cloudflare R2 account endpoint."
}

validate_container_runtime() {
    local running

    validate_local_container_runtime

    running="$(
        "${CASSY_BACKUP_ENGINE}" inspect \
            --format '{{.State.Running}}' \
            "${DB_CONTAINER}"
    )" || die "Database container is unavailable."

    [[ "${running}" == "true" ]] ||
        die "Database container is not running."
}


# ==============================================================================
# Backup concurrency
# ==============================================================================

acquire_backup_lock() {
    if [[ "${LOCK_HELD}" == "true" ]]; then
        log "Using externally managed backup lock."
        return 0
    fi

    [[ ! -L "${LOCK_FILE}" ]] ||
        die "Backup lock must not be a symbolic link."

    if [[ -e "${LOCK_FILE}" ]]; then
        [[ -f "${LOCK_FILE}" ]] ||
            die "Backup lock must be a regular file."

        [[ "$(stat -c '%h' -- "${LOCK_FILE}")" == "1" ]] ||
            die "Backup lock has unexpected hard links."

        [[ "$(stat -c '%u' -- "${LOCK_FILE}")" == "$(id -u)" ]] ||
            die "Backup lock belongs to another user."
    fi

    exec 9>>"${LOCK_FILE}"

    flock \
        --exclusive \
        --timeout "${LOCK_TIMEOUT_S}" \
        9 ||
        die "Another backup operation is running."

    log "Backup lock acquired."
}


# ==============================================================================
# Temporary filesystem
# ==============================================================================

initialize_workspace() {
    BACKUP_DIR="$(
        mktemp -d "${TMPDIR:-/tmp}/cassy-backup.XXXXXXXX"
    )"

    chmod 0700 -- "${BACKUP_DIR}"

    GPG_HOME="${BACKUP_DIR}/gnupg"

    mkdir -m 0700 -- "${GPG_HOME}"

    TIMESTAMP="$(date -u '+%Y%m%d_%H%M%SZ')"

    # Preserve the existing backup filename contract.
    BACKUP_NAME="backup_${DB_NAME}_${TIMESTAMP}.dump.gpg"

    BACKUP_FILE="${BACKUP_DIR}/${BACKUP_NAME}"
    CHECKSUM_FILE="${BACKUP_FILE}.sha256"

    BASE_URI="s3://${R2_BACKUP_BUCKET}/${R2_BACKUP_PREFIX}"

    HOURLY_KEY="${R2_BACKUP_PREFIX}/hourly/${BACKUP_NAME}"
    CHECKSUM_KEY="${HOURLY_KEY}.sha256"

    log "Private temporary backup workspace initialized."
}


# ==============================================================================
# AWS CLI helpers
# ==============================================================================

aws_r2() {
    timeout \
        --signal=TERM \
        --kill-after=15s \
        "${AWS_TIMEOUT_S}s" \
        aws \
            --endpoint-url "${R2_ENDPOINT}" \
            --cli-connect-timeout 10 \
            --cli-read-timeout 60 \
            "$@"
}

s3() {
    aws_r2 s3 "$@"
}

s3api() {
    aws_r2 s3api "$@"
}

validate_bucket_access() {
    s3api list-objects-v2 \
        --bucket "${R2_BACKUP_BUCKET}" \
        --prefix "${R2_BACKUP_PREFIX}/" \
        --max-keys 1 \
        --query 'KeyCount' \
        --output text >/dev/null ||
        die "Unable to access the configured backup bucket."

    log "Backup bucket access verified."
}


# ==============================================================================
# PostgreSQL dump and encryption
# ==============================================================================

create_encrypted_backup() {
    log "Starting PostgreSQL custom-format backup."
    log "Database container: ${DB_CONTAINER}"
    log "Database name: ${DB_NAME}"
    log "Timestamp: ${TIMESTAMP}"

    # pg_dump writes directly into GPG through a pipe.
    #
    # pipefail ensures a failed pg_dump cannot be treated as a
    # successful encrypted database backup.
    #
    # No plaintext dump is persisted on the host.

    if ! timeout \
        --signal=TERM \
        --kill-after=30s \
        "${BACKUP_TIMEOUT_S}s" \
        "${CASSY_BACKUP_ENGINE}" exec \
            "${DB_CONTAINER}" \
            pg_dump \
                --username="${DB_USER}" \
                --dbname="${DB_NAME}" \
                --format=custom \
                --no-password \
                --lock-wait-timeout=30000 \
        | timeout \
            --signal=TERM \
            --kill-after=30s \
            "${BACKUP_TIMEOUT_S}s" \
            gpg \
                --homedir "${GPG_HOME}" \
                --batch \
                --yes \
                --no-tty \
                --pinentry-mode loopback \
                --no-symkey-cache \
                --symmetric \
                --cipher-algo "${GPG_CIPHER}" \
                --s2k-cipher-algo "${GPG_CIPHER}" \
                --s2k-digest-algo "${GPG_DIGEST}" \
                --s2k-mode 3 \
                --s2k-count "${GPG_S2K_COUNT}" \
                --force-mdc \
                --compress-algo none \
                --passphrase-fd 3 \
                --output "${BACKUP_FILE}" \
                3<<<"${BACKUP_ENCRYPTION_PASSPHRASE}"
    then
        die "PostgreSQL dump or GPG encryption failed."
    fi

    [[ -f "${BACKUP_FILE}" && ! -L "${BACKUP_FILE}" ]] ||
        die "Encrypted backup file was not created."

    chmod 0600 -- "${BACKUP_FILE}"

    BACKUP_SIZE="$(stat -c '%s' -- "${BACKUP_FILE}")"

    [[ "${BACKUP_SIZE}" =~ ^[0-9]+$ ]] ||
        die "Unable to determine encrypted backup size."

    (( BACKUP_SIZE > MIN_BACKUP_BYTES )) ||
        die "Encrypted backup is unexpectedly small."

    log "Encrypted backup created: ${BACKUP_SIZE} bytes."
}


# ==============================================================================
# Local integrity verification
# ==============================================================================

verify_encrypted_backup() {
    log "Verifying encrypted archive and PostgreSQL dump structure."

    # Decrypt and inspect the custom-format archive through a pipe.
    # Plaintext database contents are not written to disk.
    #
    # pg_restore --list validates the archive table of contents.
    # Drain the rest so GPG can verify the full archive.

    if ! timeout \
        --signal=TERM \
        --kill-after=15s \
        "${BACKUP_TIMEOUT_S}s" \
        gpg \
            --homedir "${GPG_HOME}" \
            --batch \
            --no-tty \
            --pinentry-mode loopback \
            --no-symkey-cache \
            --passphrase-fd 3 \
            --decrypt "${BACKUP_FILE}" \
            3<<<"${BACKUP_ENCRYPTION_PASSPHRASE}" \
        | timeout \
            --signal=TERM \
            --kill-after=15s \
            "${BACKUP_TIMEOUT_S}s" \
            "${CASSY_BACKUP_ENGINE}" exec \
                --interactive \
                "${DB_CONTAINER}" \
                sh -c 'pg_restore --list >/dev/null; status=$?; cat >/dev/null; exit "$status"'
    then
        die "Encrypted archive or PostgreSQL archive validation failed."
    fi

    log "Local encrypted archive verification completed."
}

create_checksum_manifest() {
    (
        cd "${BACKUP_DIR}"

        sha256sum \
            "${BACKUP_NAME}" > "${BACKUP_NAME}.sha256"

        sha256sum \
            --check \
            --strict \
            "${BACKUP_NAME}.sha256" >/dev/null
    ) || die "Unable to create or verify SHA-256 manifest."

    chmod 0600 -- "${CHECKSUM_FILE}"

    BACKUP_SHA256="$(
        awk 'NR == 1 { print $1 }' "${CHECKSUM_FILE}"
    )"

    [[ "${BACKUP_SHA256}" =~ ${SHA256_RE} ]] ||
        die "Invalid backup SHA-256 checksum."

    log "SHA-256 integrity manifest verified."
}


# ==============================================================================
# Remote object verification
# ==============================================================================

remote_object_size() {
    local key="$1"

    s3api head-object \
        --bucket "${R2_BACKUP_BUCKET}" \
        --key "${key}" \
        --query 'ContentLength' \
        --output text
}

verify_remote_object_size() {
    local key="$1"
    local expected_size="$2"
    local actual_size

    actual_size="$(remote_object_size "${key}")" ||
        return 1

    [[ "${actual_size}" =~ ^[0-9]+$ ]] ||
        return 1

    [[ "${actual_size}" == "${expected_size}" ]]
}

verify_remote_archive() {
    local key="$1"
    local expected_sha256="$2"
    local actual_sha256

    # Stream the encrypted object back from R2 and calculate its hash.
    # This verifies the uploaded bytes, rather than relying on ETag
    # semantics that differ for multipart uploads.

    actual_sha256="$(
        s3 cp \
            "s3://${R2_BACKUP_BUCKET}/${key}" \
            - \
            --only-show-errors |
            sha256sum |
            awk '{ print $1 }'
    )" || return 1

    [[ "${actual_sha256}" == "${expected_sha256}" ]]
}

verify_remote_manifest() {
    local key="$1"
    local expected_manifest
    local actual_manifest

    expected_manifest="$(<"${CHECKSUM_FILE}")"

    actual_manifest="$(
        s3 cp \
            "s3://${R2_BACKUP_BUCKET}/${key}" \
            - \
            --only-show-errors
    )" || return 1

    [[ "${actual_manifest}" == "${expected_manifest}" ]]
}

verify_remote_pair() {
    local archive_key="$1"
    local manifest_key="${archive_key}.sha256"
    local manifest_size

    manifest_size="$(stat -c '%s' -- "${CHECKSUM_FILE}")" ||
        return 1

    verify_remote_object_size \
        "${archive_key}" \
        "${BACKUP_SIZE}" ||
        return 1

    verify_remote_object_size \
        "${manifest_key}" \
        "${manifest_size}" ||
        return 1

    verify_remote_archive \
        "${archive_key}" \
        "${BACKUP_SHA256}" ||
        return 1

    verify_remote_manifest \
        "${manifest_key}" ||
        return 1
}


# ==============================================================================
# Hourly backup upload
# ==============================================================================

assert_hourly_key_available() {
    local count

    count="$(
        s3api list-objects-v2 \
            --bucket "${R2_BACKUP_BUCKET}" \
            --prefix "${HOURLY_KEY}" \
            --max-keys 1 \
            --query 'KeyCount' \
            --output text
    )" || die "Unable to check existing backup object keys."

    [[ "${count}" =~ ^[0-9]+$ ]] ||
        die "Unexpected R2 object listing response."

    (( count == 0 )) ||
        die "Backup object key already exists. Refusing to overwrite it."
}

upload_hourly_backup() {
    assert_hourly_key_available

    log "Uploading encrypted hourly backup."

    s3 cp \
        "${BACKUP_FILE}" \
        "${BASE_URI}/hourly/${BACKUP_NAME}" \
        --only-show-errors \
        --content-type application/octet-stream \
        --cache-control "private, no-store" ||
        die "Hourly backup archive upload failed."

    # Verify the archive before publishing its checksum manifest.
    # The manifest serves as the backup completion indicator.

    verify_remote_object_size \
        "${HOURLY_KEY}" \
        "${BACKUP_SIZE}" ||
        die "Hourly backup object size verification failed."

    verify_remote_archive \
        "${HOURLY_KEY}" \
        "${BACKUP_SHA256}" ||
        die "Hourly backup remote SHA-256 verification failed."

    s3 cp \
        "${CHECKSUM_FILE}" \
        "${BASE_URI}/hourly/${BACKUP_NAME}.sha256" \
        --only-show-errors \
        --content-type text/plain \
        --cache-control "private, no-store" ||
        die "Hourly checksum manifest upload failed."

    verify_remote_manifest "${CHECKSUM_KEY}" ||
        die "Hourly checksum manifest verification failed."

    log "Hourly backup and checksum manifest verified in R2."
}


# ==============================================================================
# Retention promotion
# ==============================================================================

period_has_complete_backup() {
    local tier="$1"
    local period="$2"

    local prefix="${R2_BACKUP_PREFIX}/${tier}/backup_${DB_NAME}_${period}"
    local keys
    local key
    local archive_key
    local archive_size
    local manifest_size

    # Exit codes:
    #   0 = a complete archive/manifest pair exists
    #   1 = no complete pair exists
    #   2 = listing or inspection failed

    keys="$(
        s3api list-objects-v2 \
            --bucket "${R2_BACKUP_BUCKET}" \
            --prefix "${prefix}" \
            --query 'Contents[].Key' \
            --output text
    )" || return 2

    [[ -n "${keys}" && "${keys}" != "None" ]] ||
        return 1

    while IFS= read -r key; do
        [[ "${key}" == "${prefix}"*".dump.gpg.sha256" ]] ||
            continue

        archive_key="${key%.sha256}"

        # Both objects must appear in the successful listing.
        # A manifest without its archive is not a complete backup.
        if ! grep -Fxq -- "${archive_key}" <<< "$(
            printf '%s\n' "${keys}" | tr '\t' '\n'
        )"; then
            continue
        fi

        archive_size="$(remote_object_size "${archive_key}")" ||
            return 2

        manifest_size="$(remote_object_size "${key}")" ||
            return 2

        [[ "${archive_size}" =~ ^[0-9]+$ &&
           "${manifest_size}" =~ ^[0-9]+$ ]] ||
            return 2

        if (( archive_size > MIN_BACKUP_BYTES &&
              manifest_size > 64 )); then
            return 0
        fi
    done < <(printf '%s\n' "${keys}" | tr '\t' '\n')

    return 1
}

promote_backup() {
    local tier="$1"
    local period="$2"
    local result=0

    case "${tier}" in
        daily | monthly)
            ;;

        *)
            die "Unsupported backup retention tier."
            ;;
    esac

    if period_has_complete_backup "${tier}" "${period}"; then
        log "Retention tier ${tier}/ already contains a complete backup."
        return 0
    else
        result=$?
    fi

    (( result == 1 )) ||
        die "Unable to inspect ${tier}/ retention state."

    local destination_key="${R2_BACKUP_PREFIX}/${tier}/${BACKUP_NAME}"

    log "Promoting hourly backup to ${tier}/."

    # R2 performs the archive copy server-side.
    s3 cp \
        "${BASE_URI}/hourly/${BACKUP_NAME}" \
        "${BASE_URI}/${tier}/${BACKUP_NAME}" \
        --only-show-errors ||
        die "Unable to promote archive to ${tier}/."

    verify_remote_object_size \
        "${destination_key}" \
        "${BACKUP_SIZE}" ||
        die "${tier}/ archive size verification failed."

    verify_remote_archive \
        "${destination_key}" \
        "${BACKUP_SHA256}" ||
        die "${tier}/ archive SHA-256 verification failed."

    # Publish the completion manifest only after archive verification.
    s3 cp \
        "${BASE_URI}/hourly/${BACKUP_NAME}.sha256" \
        "${BASE_URI}/${tier}/${BACKUP_NAME}.sha256" \
        --only-show-errors ||
        die "Unable to promote checksum manifest to ${tier}/."

    verify_remote_manifest "${destination_key}.sha256" ||
        die "${tier}/ checksum manifest verification failed."

    log "Retention tier ${tier}/ verified."
}

apply_retention_tiers() {
    promote_backup \
        daily \
        "${TIMESTAMP:0:8}"

    promote_backup \
        monthly \
        "${TIMESTAMP:0:6}"
}


# ==============================================================================
# Prometheus textfile metrics
# ==============================================================================

write_success_metrics() {
    if [[ ! -d "${METRICS_DIR}" ]]; then
        warn "Metrics directory does not exist; metrics publication skipped."
        return 0
    fi

    [[ ! -L "${METRICS_DIR}" ]] ||
        die "Metrics directory must not be a symbolic link."

    [[ -w "${METRICS_DIR}" ]] ||
        die "Metrics directory is not writable."

    local destination="${METRICS_DIR}/backup.prom"
    local completed_at
    local duration

    [[ ! -L "${destination}" ]] ||
        die "Backup metrics destination must not be a symbolic link."

    if [[ -e "${destination}" ]]; then
        [[ -f "${destination}" ]] ||
            die "Backup metrics destination must be a regular file."
    fi

    completed_at="$(date -u '+%s')"
    duration=$(( SECONDS - BACKUP_STARTED_AT ))

    METRICS_TEMP_FILE="$(
        mktemp "${METRICS_DIR}/.backup.prom.XXXXXXXX"
    )"

    cat > "${METRICS_TEMP_FILE}" <<EOF
# HELP cassy_backup_last_success_timestamp_seconds Unix timestamp of the last fully verified backup.
# TYPE cassy_backup_last_success_timestamp_seconds gauge
cassy_backup_last_success_timestamp_seconds ${completed_at}
# HELP cassy_backup_last_size_bytes Size of the last verified encrypted backup.
# TYPE cassy_backup_last_size_bytes gauge
cassy_backup_last_size_bytes ${BACKUP_SIZE}
# HELP cassy_backup_last_duration_seconds Duration of the last successful backup operation.
# TYPE cassy_backup_last_duration_seconds gauge
cassy_backup_last_duration_seconds ${duration}
EOF

    # Alloy may run with a different UID.
    # Metrics contain operational metadata only, not credentials.
    chmod 0644 -- "${METRICS_TEMP_FILE}"

    mv -fT -- \
        "${METRICS_TEMP_FILE}" \
        "${destination}"

    METRICS_TEMP_FILE=""

    log "Backup freshness metrics published."
}


# ==============================================================================
# Final reporting
# ==============================================================================

print_summary() {
    local duration=$(( SECONDS - BACKUP_STARTED_AT ))

    printf '\n'
    printf '%s\n' '================================================================'
    printf '%s\n' 'CASSY DATABASE BACKUP SUMMARY'
    printf '%s\n' '================================================================'
    printf 'Result          : SUCCESS\n'
    printf 'Database        : %s\n' "${DB_NAME}"
    printf 'Archive         : %s\n' "${BACKUP_NAME}"
    printf 'Encrypted bytes : %s\n' "${BACKUP_SIZE}"
    printf 'Encryption      : GPG AES256 + SHA512 S2K + MDC\n'
    printf 'SHA-256         : %s\n' "${BACKUP_SHA256}"
    printf 'Bucket          : %s\n' "${R2_BACKUP_BUCKET}"
    printf 'Object key      : %s\n' "${HOURLY_KEY}"
    printf 'Integrity       : REMOTE SHA-256 VERIFIED\n'
    printf 'Retention       : HOURLY / DAILY / MONTHLY\n'
    printf 'Duration        : %ss\n' "${duration}"
    printf 'Completed at    : %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')"
    printf '%s\n' '================================================================'
}


# ==============================================================================
# Application entry point
# ==============================================================================

main() {
    (( $# == 0 )) ||
        die "BackupToR2.sh does not accept positional arguments."

    require_commands

    validate_environment
    validate_container_runtime

    acquire_backup_lock
    initialize_workspace

    validate_bucket_access

    create_encrypted_backup
    verify_encrypted_backup
    create_checksum_manifest

    upload_hourly_backup
    apply_retention_tiers

    write_success_metrics
    print_summary
}

main "$@"
