#!/usr/bin/env bash
# ==============================================================================
# Cassy by AzureDevID
# RestoreFromR2.sh
#
# Encrypted PostgreSQL 18 disaster recovery from private Cloudflare R2 storage.
#
# Restore pipeline:
#   1. Validate configuration and destructive restore authorization.
#   2. Resolve a complete encrypted archive and SHA-256 manifest.
#   3. Download and verify encrypted backup integrity.
#   4. Decrypt using GPG and verify archive structure.
#   5. Validate target PostgreSQL version and database roles.
#   6. Restore within a single database transaction.
#   7. Verify restored schema availability.
#   8. Remove temporary encrypted and plaintext artifacts.
#
# Supports:
#   - Docker PostgreSQL 18 using local socket authentication.
#   - Host PostgreSQL 18 using explicit TCP authentication.
#   - Disposable restore drills.
#   - Explicitly authorized disaster recovery.
#   - Hourly, daily, and monthly backup tiers.
#
# Security:
#   - No credentials passed as command-line arguments to GPG.
#   - Strict SHA-256 manifest parsing.
#   - Private temporary directories.
#   - Existing database ACLs restored from the archive.
#   - PostgreSQL extension ownership preserved.
#   - No automatic privilege repair.
#   - No remote backup deletion.
#
# Usage:
#   BACKUP_OBJECT=latest ./scripts/backup/RestoreFromR2.sh
#
#   BACKUP_OBJECT="daily/backup_cassy_prod_20261028_190000Z.dump.gpg" \
#       ./scripts/backup/RestoreFromR2.sh
#
# Production restore requires:
#   CONFIRM_DESTRUCTIVE_RESTORE=true
#   CONFIRM_RESTORE_DATABASE=<exact target database name>
#
# Runbook:
#   docs/Setup/BackupAndRestore.md
# ==============================================================================

set -Eeuo pipefail

# shellcheck source=ContainerRuntime.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/ContainerRuntime.sh"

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

readonly APP_ENV="${APP_ENV:-unknown}"

readonly DB_CONTAINER="${DB_CONTAINER:-}"
readonly DB_HOST="${DB_HOST:-}"
readonly DB_PORT="${DB_PORT:-5432}"

readonly DB_NAME="${DB_NAME:-}"
readonly DB_MIGRATOR_USER="${DB_MIGRATOR_USER:-cassy_migrator}"
readonly DB_APP_USER="${DB_APP_USER:-cassy_app}"
readonly DB_BACKUP_USER="${DB_BACKUP_USER:-cassy_backup}"

readonly R2_ENDPOINT="${R2_ENDPOINT:-}"
readonly R2_BACKUP_BUCKET="${R2_BACKUP_BUCKET:-cassy-backups}"
readonly R2_BACKUP_PREFIX="${R2_BACKUP_PREFIX:-backups}"

readonly BACKUP_OBJECT="${BACKUP_OBJECT:-latest}"

# Optional filter when resolving the newest backup.
# Useful when multiple source databases share the same backup prefix.
readonly BACKUP_SOURCE_DB="${BACKUP_SOURCE_DB:-}"

readonly CONFIRM_DESTRUCTIVE_RESTORE="${CONFIRM_DESTRUCTIVE_RESTORE:-false}"
readonly CONFIRM_RESTORE_DATABASE="${CONFIRM_RESTORE_DATABASE:-}"

readonly ALLOW_INSECURE_ENDPOINT="${BACKUP_ALLOW_INSECURE_ENDPOINT:-false}"

readonly AWS_TIMEOUT_S="${RESTORE_AWS_TIMEOUT_S:-600}"
readonly DECRYPT_TIMEOUT_S="${RESTORE_DECRYPT_TIMEOUT_S:-1800}"
readonly RESTORE_TIMEOUT_S="${RESTORE_TIMEOUT_S:-3600}"
readonly QUERY_TIMEOUT_S="${RESTORE_QUERY_TIMEOUT_S:-60}"

readonly MIN_ARCHIVE_BYTES=64
readonly MAX_MANIFEST_BYTES=1024

readonly IDENTIFIER_RE='^[a-zA-Z_][a-zA-Z0-9_]{0,62}$'
readonly SHA256_RE='^[a-fA-F0-9]{64}$'

readonly OBJECT_RE='^(hourly|daily|monthly)/backup_[a-zA-Z_][a-zA-Z0-9_]*_[0-9]{8}_[0-9]{6}Z\.dump\.gpg$'

readonly STARTED_AT="${SECONDS}"

WORK_DIR=""
GPG_HOME=""

ENC_FILE=""
SHA_FILE=""
DUMP_FILE=""
LIST_FILE=""
FILTERED_LIST_FILE=""

RESOLVED_OBJECT=""
ARCHIVE_NAME=""
EXPECTED_SHA256=""
ARCHIVE_SIZE=0

TARGET_CONTAINER_ID=""
CONTAINER_WORK_DIR=""

RESTORE_MODE=""
RESTORE_COMPLETED=false

FAILURE_STAGE="initialization"

declare -a RESTORE_ARGS=()
declare -a CONNECTION_ARGS=()


# ==============================================================================
# Logging and lifecycle
# ==============================================================================

log() {
    printf '[RESTORE] %s\n' "$*"
}

warn() {
    printf '[RESTORE WARNING] %s\n' "$*" >&2
}

die() {
    printf '[RESTORE ERROR] %s\n' "$*" >&2
    exit 1
}

stage() {
    FAILURE_STAGE="$1"

    log "Stage: ${FAILURE_STAGE}"
}

cleanup() {
    local exit_code=$?
    local cleanup_failed=false

    trap - EXIT

    set +e

    if [[ -n "${CONTAINER_WORK_DIR}" &&
          -n "${TARGET_CONTAINER_ID}" ]]; then

        if [[ "${CONTAINER_WORK_DIR}" =~ ^/tmp/cassy-restore\.[a-zA-Z0-9]+$ ]]; then
            if ! "${CASSY_BACKUP_ENGINE}" exec \
                "${TARGET_CONTAINER_ID}" \
                rm -rf -- "${CONTAINER_WORK_DIR}" >/dev/null 2>&1
            then
                warn "Unable to remove temporary container restore files."
                cleanup_failed=true
            fi
        else
            warn "Unexpected container workspace path; cleanup refused."
            cleanup_failed=true
        fi
    fi

    if [[ -n "${GPG_HOME}" && -d "${GPG_HOME}" ]]; then
        if command -v gpgconf >/dev/null 2>&1; then
            gpgconf \
                --homedir "${GPG_HOME}" \
                --kill gpg-agent >/dev/null 2>&1 || true
        fi
    fi

    if [[ -n "${WORK_DIR}" &&
          -d "${WORK_DIR}" &&
          "${WORK_DIR##*/}" == cassy-restore.* ]]; then

        if ! rm -rf -- "${WORK_DIR}"; then
            warn "Unable to remove temporary restore workspace."
            cleanup_failed=true
        fi
    fi

    unset BACKUP_ENCRYPTION_PASSPHRASE
    unset DB_MIGRATOR_PASSWORD

    if [[ "${cleanup_failed}" == "true" ]]; then
        exit_code=1
    fi

    if (( exit_code != 0 )); then
        warn "Restore failed during ${FAILURE_STAGE}."

        if [[ "${RESTORE_COMPLETED}" == "true" ]]; then
            warn "Database restore transaction committed before a later failure."
            warn "Inspect the target database before retrying."
        else
            warn "Successful database restoration was not confirmed."
        fi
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

    local -a required=(
        aws
        gpg
        sha256sum
        timeout
        mktemp
        chmod
        mkdir
        stat
        date
        awk
        grep
        sort
        tr
        rm
        cat
    )

    if [[ -n "${DB_CONTAINER}" ]]; then
        required+=("${CASSY_BACKUP_ENGINE}")
    else
        required+=(pg_restore psql)
    fi

    for executable in "${required[@]}"; do
        command -v "${executable}" >/dev/null 2>&1 ||
            die "Required command not found: ${executable}"
    done
}

require_environment() {
    local name

    local -a required=(
        DB_NAME
        DB_MIGRATOR_USER
        R2_ENDPOINT
        R2_BACKUP_BUCKET
        AWS_ACCESS_KEY_ID
        AWS_SECRET_ACCESS_KEY
        BACKUP_ENCRYPTION_PASSPHRASE
    )

    if [[ -z "${DB_CONTAINER}" ]]; then
        required+=(
            DB_HOST
            DB_PORT
            DB_MIGRATOR_PASSWORD
        )
    fi

    for name in "${required[@]}"; do
        [[ -n "${!name:-}" ]] ||
            die "Required environment variable is missing: ${name}"
    done
}

validate_identifier() {
    local name="$1"
    local value="$2"

    [[ "${value}" =~ ${IDENTIFIER_RE} ]] ||
        die "Invalid PostgreSQL identifier: ${name}"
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

validate_timeout() {
    local name="$1"
    local value="$2"
    local maximum="$3"

    [[ "${value}" =~ ^[1-9][0-9]{0,5}$ ]] ||
        die "${name} must be a positive integer."

    (( value <= maximum )) ||
        die "${name} exceeds the permitted maximum."
}

validate_endpoint() {
    if [[ "${R2_ENDPOINT}" =~ ^https://[a-fA-F0-9]{32}\.r2\.cloudflarestorage\.com/?$ ]]; then
        return 0
    fi

    # Explicit exception for isolated S3Mock integration tests.
    if [[ "${ALLOW_INSECURE_ENDPOINT}" == "true" &&
          "${R2_ENDPOINT}" =~ ^http://(127\.0\.0\.1|localhost):[0-9]{1,5}/?$ ]]; then

        warn "Using an insecure loopback S3 endpoint."

        return 0
    fi

    die "R2_ENDPOINT must be an HTTPS Cloudflare R2 account endpoint."
}

validate_environment() {
    require_environment

    validate_identifier DB_NAME "${DB_NAME}"
    validate_identifier DB_MIGRATOR_USER "${DB_MIGRATOR_USER}"
    validate_identifier DB_APP_USER "${DB_APP_USER}"
    validate_identifier DB_BACKUP_USER "${DB_BACKUP_USER}"

    if [[ -n "${BACKUP_SOURCE_DB}" ]]; then
        validate_identifier BACKUP_SOURCE_DB "${BACKUP_SOURCE_DB}"
    fi

    [[ "${DB_MIGRATOR_USER}" != "${DB_APP_USER}" &&
       "${DB_MIGRATOR_USER}" != "${DB_BACKUP_USER}" &&
       "${DB_APP_USER}" != "${DB_BACKUP_USER}" ]] ||
        die "Database migrator, application, and backup roles must differ."

    [[ "${R2_BACKUP_BUCKET}" =~ ^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$ ]] ||
        die "Invalid R2 backup bucket name."

    case "${R2_BACKUP_BUCKET}" in
        cassy-media | mycaffe-media)
            die "Public media buckets are not valid backup sources."
            ;;
    esac

    [[ "${R2_BACKUP_PREFIX}" =~ ^[a-zA-Z0-9_-]+(/[a-zA-Z0-9_-]+)*$ ]] ||
        die "Invalid R2 backup prefix."

    [[ "${BACKUP_ENCRYPTION_PASSPHRASE}" != *$'\n'* &&
       "${BACKUP_ENCRYPTION_PASSPHRASE}" != *$'\r'* ]] ||
        die "Backup passphrase must not contain line breaks."

    validate_boolean \
        CONFIRM_DESTRUCTIVE_RESTORE \
        "${CONFIRM_DESTRUCTIVE_RESTORE}"

    validate_boolean \
        BACKUP_ALLOW_INSECURE_ENDPOINT \
        "${ALLOW_INSECURE_ENDPOINT}"

    validate_timeout \
        RESTORE_AWS_TIMEOUT_S \
        "${AWS_TIMEOUT_S}" \
        3600

    validate_timeout \
        RESTORE_DECRYPT_TIMEOUT_S \
        "${DECRYPT_TIMEOUT_S}" \
        14400

    validate_timeout \
        RESTORE_TIMEOUT_S \
        "${RESTORE_TIMEOUT_S}" \
        28800

    validate_timeout \
        RESTORE_QUERY_TIMEOUT_S \
        "${QUERY_TIMEOUT_S}" \
        600

    validate_endpoint

    if [[ "${BACKUP_OBJECT}" != "latest" ]]; then
        [[ "${BACKUP_OBJECT}" =~ ${OBJECT_RE} ]] ||
            die "Invalid backup object path."
    fi

    # Prevent passphrase and database password inheritance by unrelated
    # child processes.
    export -n BACKUP_ENCRYPTION_PASSPHRASE

    if [[ -n "${DB_MIGRATOR_PASSWORD:-}" ]]; then
        export -n DB_MIGRATOR_PASSWORD
    fi
}


# ==============================================================================
# Destructive restore protection
# ==============================================================================

is_disposable_database() {
    [[ "${DB_NAME}" =~ ^cassy_(test|temp|drill|recovery|disposable)(_[a-zA-Z0-9_]+)?$ ]]
}

is_disposable_environment() {
    case "${APP_ENV}" in
        test | drill)
            return 0
            ;;

        *)
            return 1
            ;;
    esac
}

authorize_restore() {
    if is_disposable_database && is_disposable_environment; then
        log "Disposable database restore authorized."

        return 0
    fi

    [[ "${CONFIRM_DESTRUCTIVE_RESTORE}" == "true" ]] ||
        die "Destructive restore requires CONFIRM_DESTRUCTIVE_RESTORE=true."

    [[ "${CONFIRM_RESTORE_DATABASE}" == "${DB_NAME}" ]] ||
        die "CONFIRM_RESTORE_DATABASE must match the exact target database."

    warn "Explicitly authorized destructive database restore."
    warn "Target database: ${DB_NAME}"
    warn "Application environment: ${APP_ENV}"
}


# ==============================================================================
# Target connection configuration
# ==============================================================================

configure_container_target() {
    local running

    [[ "${DB_CONTAINER}" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ ]] ||
        die "Invalid database container identifier."

    validate_local_container_runtime

    TARGET_CONTAINER_ID="$(
        "${CASSY_BACKUP_ENGINE}" inspect \
            --format '{{.Id}}' \
            "${DB_CONTAINER}"
    )" || die "Target database container was not found."

    [[ "${TARGET_CONTAINER_ID}" =~ ^[a-f0-9]{64}$ ]] ||
        die "Invalid target container identity."

    running="$(
        "${CASSY_BACKUP_ENGINE}" inspect \
            --format '{{.State.Running}}' \
            "${TARGET_CONTAINER_ID}"
    )"

    [[ "${running}" == "true" ]] ||
        die "Target PostgreSQL container is not running."

    RESTORE_MODE="container"

    CONNECTION_ARGS=(
        --username="${DB_MIGRATOR_USER}"
        --dbname="${DB_NAME}"
        --no-password
    )

    log "Docker restore target resolved: ${DB_CONTAINER}"
}

configure_host_target() {
    [[ "${DB_HOST}" =~ ^[a-zA-Z0-9][a-zA-Z0-9.:-]*$ ]] ||
        die "Invalid PostgreSQL host."

    [[ "${DB_PORT}" =~ ^[1-9][0-9]{0,4}$ ]] ||
        die "Invalid PostgreSQL port."

    (( DB_PORT <= 65535 )) ||
        die "PostgreSQL port exceeds 65535."

    RESTORE_MODE="host"

    CONNECTION_ARGS=(
        --host="${DB_HOST}"
        --port="${DB_PORT}"
        --username="${DB_MIGRATOR_USER}"
        --dbname="${DB_NAME}"
        --no-password
    )

    log "TCP restore target resolved: ${DB_HOST}:${DB_PORT}"
}

configure_target() {
    # Prevent inherited libpq configuration from silently redirecting
    # the restore to a different database or authentication service.
    unset PGHOST
    unset PGHOSTADDR
    unset PGPORT
    unset PGDATABASE
    unset PGUSER
    unset PGPASSWORD
    unset PGSERVICE
    unset PGSERVICEFILE
    unset PGOPTIONS
    unset PGPASSFILE

    export PGCONNECT_TIMEOUT=10

    if [[ -n "${DB_CONTAINER}" ]]; then
        configure_container_target
    else
        configure_host_target
    fi
}

assert_target_identity() {
    if [[ "${RESTORE_MODE}" != "container" ]]; then
        return 0
    fi

    local current_id

    current_id="$(
        "${CASSY_BACKUP_ENGINE}" inspect \
            --format '{{.Id}}' \
            "${DB_CONTAINER}"
    )" || die "Target database container is unavailable."

    [[ "${current_id}" == "${TARGET_CONTAINER_ID}" ]] ||
        die "Target container identity changed during restore."
}


# ==============================================================================
# PostgreSQL command helpers
# ==============================================================================

pg_tool() {
    local tool="$1"

    shift

    case "${RESTORE_MODE}" in
        container)
            assert_target_identity

            "${CASSY_BACKUP_ENGINE}" exec \
                "${TARGET_CONTAINER_ID}" \
                "${tool}" "$@"
            ;;

        host)
            "${tool}" "$@"
            ;;

        *)
            die "Restore connection mode has not been initialized."
            ;;
    esac
}

target_query() {
    local sql="$1"

    local -a query_args=(
        "${CONNECTION_ARGS[@]}"
        --no-psqlrc
        --quiet
        --tuples-only
        --no-align
        --set=ON_ERROR_STOP=1
        --command="${sql}"
    )

    if [[ "${RESTORE_MODE}" == "container" ]]; then
        assert_target_identity

        timeout \
            --signal=TERM \
            --kill-after=10s \
            "${QUERY_TIMEOUT_S}s" \
            "${CASSY_BACKUP_ENGINE}" exec \
                --env "PGOPTIONS=-c default_transaction_read_only=on -c statement_timeout=$(( QUERY_TIMEOUT_S * 1000 )) -c lock_timeout=5000" \
                "${TARGET_CONTAINER_ID}" \
                psql "${query_args[@]}"
    else
        PGPASSWORD="${DB_MIGRATOR_PASSWORD}" \
        PGOPTIONS="-c default_transaction_read_only=on -c statement_timeout=$(( QUERY_TIMEOUT_S * 1000 )) -c lock_timeout=5000" \
            timeout \
                --signal=TERM \
                --kill-after=10s \
                "${QUERY_TIMEOUT_S}s" \
                psql "${query_args[@]}"
    fi
}

verify_postgres_version() {
    local client_version
    local server_version

    client_version="$(pg_tool pg_restore --version)" ||
        die "Unable to determine pg_restore version."

    [[ "${client_version}" =~ ^pg_restore\ \(PostgreSQL\)\ 18([.\ ]|$) ]] ||
        die "Restore requires pg_restore major version 18."

    server_version="$(target_query 'SHOW server_version_num')" ||
        die "Unable to determine target PostgreSQL version."

    [[ "${server_version}" =~ ^[0-9]+$ ]] ||
        die "Invalid PostgreSQL server version."

    (( server_version >= 180000 && server_version < 190000 )) ||
        die "Target database must use PostgreSQL major version 18."

    log "PostgreSQL 18 client and server verified."
}

verify_target_roles() {
    local result

    result="$(
        target_query "
            SELECT
                current_database() = '${DB_NAME}'
                AND current_user = '${DB_MIGRATOR_USER}'
                AND NOT pg_is_in_recovery()
        "
    )"

    [[ "${result}" == "t" ]] ||
        die "Unexpected target database identity or recovery state."

    result="$(
        target_query "
            SELECT
                count(*) = 3
            FROM pg_roles
            WHERE rolname IN (
                '${DB_MIGRATOR_USER}',
                '${DB_APP_USER}',
                '${DB_BACKUP_USER}'
            )
        "
    )"

    [[ "${result}" == "t" ]] ||
        die "Required Cassy database roles are missing."

    result="$(
        target_query "
            SELECT
                rolcanlogin
                AND NOT rolsuper
                AND NOT rolbypassrls
                AND NOT rolcreatedb
                AND NOT rolcreaterole
            FROM pg_roles
            WHERE rolname = '${DB_APP_USER}'
        "
    )"

    [[ "${result}" == "t" ]] ||
        die "Application database role has unexpected privileges."

    log "Target database identity and required roles verified."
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

remote_object_size() {
    local key="$1"

    s3api head-object \
        --bucket "${R2_BACKUP_BUCKET}" \
        --key "${key}" \
        --query ContentLength \
        --output text
}

object_key() {
    printf '%s/%s\n' \
        "${R2_BACKUP_PREFIX}" \
        "$1"
}


# ==============================================================================
# Backup object resolution
# ==============================================================================

resolve_latest_backup() {
    local prefix="${R2_BACKUP_PREFIX}/hourly/"
    local listing
    local sorted_listing

    local key
    local modified
    local relative_key
    local filename

    listing="$(
        s3api list-objects-v2 \
            --bucket "${R2_BACKUP_BUCKET}" \
            --prefix "${prefix}" \
            --query 'Contents[].[LastModified,Key]' \
            --output text
    )" || die "Unable to list hourly backup objects."

    [[ -n "${listing}" && "${listing}" != "None" ]] ||
        die "No hourly backups were found."

    sorted_listing="$(
        printf '%s\n' "${listing}" |
            sort -r
    )"

    # Select the newest archive that has a corresponding manifest.
    # Incomplete uploads without a manifest are not restore candidates.
    while IFS=$'\t' read -r modified key; do
        [[ -n "${modified}" && -n "${key}" ]] ||
            continue

        [[ "${key}" == "${prefix}"* ]] ||
            continue

        relative_key="${key#${R2_BACKUP_PREFIX}/}"

        [[ "${relative_key}" =~ ${OBJECT_RE} ]] ||
            continue

        filename="${relative_key##*/}"

        if [[ -n "${BACKUP_SOURCE_DB}" ]]; then
            [[ "${filename}" =~ ^backup_${BACKUP_SOURCE_DB}_[0-9]{8}_[0-9]{6}Z\.dump\.gpg$ ]] ||
                continue
        fi

        if ! awk \
            -F '\t' \
            -v expected="${key}.sha256" \
            '$2 == expected { found = 1 }
             END { exit !found }' \
            <<< "${listing}"
        then
            warn "Skipping incomplete backup: ${relative_key}"

            continue
        fi

        RESOLVED_OBJECT="${relative_key}"

        return 0
    done <<< "${sorted_listing}"

    die "No complete hourly backup archive and manifest pair was found."
}

resolve_backup_object() {
    if [[ "${BACKUP_OBJECT}" == "latest" ]]; then
        resolve_latest_backup
    else
        RESOLVED_OBJECT="${BACKUP_OBJECT}"
    fi

    [[ "${RESOLVED_OBJECT}" =~ ${OBJECT_RE} ]] ||
        die "Resolved backup object path is invalid."

    ARCHIVE_NAME="${RESOLVED_OBJECT##*/}"

    if [[ -n "${BACKUP_SOURCE_DB}" ]]; then
        [[ "${ARCHIVE_NAME}" =~ ^backup_${BACKUP_SOURCE_DB}_[0-9]{8}_[0-9]{6}Z\.dump\.gpg$ ]] ||
            die "Selected backup does not match BACKUP_SOURCE_DB."
    fi

    log "Resolved backup object: ${RESOLVED_OBJECT}"
}


# ==============================================================================
# Private restore workspace
# ==============================================================================

initialize_workspace() {
    WORK_DIR="$(
        mktemp -d "${TMPDIR:-/tmp}/cassy-restore.XXXXXXXX"
    )"

    chmod 0700 -- "${WORK_DIR}"

    GPG_HOME="${WORK_DIR}/gnupg"

    mkdir -m 0700 -- "${GPG_HOME}"

    ENC_FILE="${WORK_DIR}/${ARCHIVE_NAME}"
    SHA_FILE="${ENC_FILE}.sha256"

    DUMP_FILE="${WORK_DIR}/restored.dump"
    LIST_FILE="${WORK_DIR}/archive.list"
    FILTERED_LIST_FILE="${WORK_DIR}/restore.list"

    log "Private restore workspace initialized."
}


# ==============================================================================
# Download and encrypted archive verification
# ==============================================================================

download_backup() {
    local archive_key
    local manifest_key

    local expected_archive_size
    local expected_manifest_size

    local actual_archive_size
    local actual_manifest_size

    archive_key="$(object_key "${RESOLVED_OBJECT}")"
    manifest_key="${archive_key}.sha256"

    expected_archive_size="$(
        remote_object_size "${archive_key}"
    )" || die "Unable to inspect remote encrypted archive."

    expected_manifest_size="$(
        remote_object_size "${manifest_key}"
    )" || die "Unable to inspect remote checksum manifest."

    [[ "${expected_archive_size}" =~ ^[0-9]+$ &&
       "${expected_manifest_size}" =~ ^[0-9]+$ ]] ||
        die "Invalid remote object size."

    (( expected_archive_size > MIN_ARCHIVE_BYTES )) ||
        die "Remote encrypted archive is unexpectedly small."

    (( expected_manifest_size > 64 &&
       expected_manifest_size <= MAX_MANIFEST_BYTES )) ||
        die "Remote checksum manifest has an unexpected size."

    log "Downloading checksum manifest."

    s3 cp \
        "s3://${R2_BACKUP_BUCKET}/${manifest_key}" \
        "${SHA_FILE}" \
        --only-show-errors ||
        die "Checksum manifest download failed."

    log "Downloading encrypted PostgreSQL archive."

    s3 cp \
        "s3://${R2_BACKUP_BUCKET}/${archive_key}" \
        "${ENC_FILE}" \
        --only-show-errors ||
        die "Encrypted archive download failed."

    chmod 0600 -- \
        "${ENC_FILE}" \
        "${SHA_FILE}"

    actual_archive_size="$(stat -c '%s' -- "${ENC_FILE}")"
    actual_manifest_size="$(stat -c '%s' -- "${SHA_FILE}")"

    [[ "${actual_archive_size}" == "${expected_archive_size}" ]] ||
        die "Downloaded encrypted archive size mismatch."

    [[ "${actual_manifest_size}" == "${expected_manifest_size}" ]] ||
        die "Downloaded checksum manifest size mismatch."

    ARCHIVE_SIZE="${actual_archive_size}"

    log "Encrypted archive downloaded: ${ARCHIVE_SIZE} bytes."
}

verify_checksum_manifest() {
    local manifest_line
    local manifest_filename
    local actual_sha256

    local -a manifest_lines=()

    mapfile -t manifest_lines < "${SHA_FILE}"

    (( ${#manifest_lines[@]} == 1 )) ||
        die "Checksum manifest must contain exactly one entry."

    manifest_line="${manifest_lines[0]}"

    # Accept the standard GNU sha256sum format:
    #
    #   <64 hexadecimal characters><space><space><filename>
    #   <64 hexadecimal characters><space>*<filename>
    #
    # Never execute sha256sum -c directly against an untrusted manifest.
    # A manipulated manifest could reference unrelated local files.

    [[ "${manifest_line}" =~ ^([a-fA-F0-9]{64})[[:space:]][\ \*](.+)$ ]] ||
        die "Checksum manifest format is invalid."

    EXPECTED_SHA256="${BASH_REMATCH[1],,}"
    manifest_filename="${BASH_REMATCH[2]}"

    [[ "${EXPECTED_SHA256}" =~ ${SHA256_RE} ]] ||
        die "Invalid SHA-256 digest."

    [[ "${manifest_filename}" == "${ARCHIVE_NAME}" ]] ||
        die "Checksum manifest does not reference the selected archive."

    actual_sha256="$(
        sha256sum -- "${ENC_FILE}" |
            awk '{ print $1 }'
    )"

    [[ "${actual_sha256}" == "${EXPECTED_SHA256}" ]] ||
        die "Encrypted archive SHA-256 verification failed."

    log "Encrypted archive SHA-256 integrity verified."
}


# ==============================================================================
# GPG decryption
# ==============================================================================

decrypt_backup() {
    log "Decrypting authenticated PostgreSQL backup."

    timeout \
        --signal=TERM \
        --kill-after=15s \
        "${DECRYPT_TIMEOUT_S}s" \
        gpg \
            --homedir "${GPG_HOME}" \
            --batch \
            --yes \
            --no-tty \
            --pinentry-mode loopback \
            --no-symkey-cache \
            --passphrase-fd 3 \
            --output "${DUMP_FILE}" \
            --decrypt "${ENC_FILE}" \
            3<<<"${BACKUP_ENCRYPTION_PASSPHRASE}" ||
        die "GPG decryption or archive integrity verification failed."

    [[ -f "${DUMP_FILE}" &&
       ! -L "${DUMP_FILE}" &&
       -s "${DUMP_FILE}" ]] ||
        die "Decrypted PostgreSQL archive is missing or empty."

    chmod 0600 -- "${DUMP_FILE}"

    # No further decryption is required.
    unset BACKUP_ENCRYPTION_PASSPHRASE

    log "GPG decryption completed."
}


# ==============================================================================
# PostgreSQL archive preparation
# ==============================================================================

prepare_container_workspace() {
    assert_target_identity

    CONTAINER_WORK_DIR="$(
        "${CASSY_BACKUP_ENGINE}" exec \
            "${TARGET_CONTAINER_ID}" \
            mktemp -d /tmp/cassy-restore.XXXXXXXX
    )" || die "Unable to create private container restore workspace."

    [[ "${CONTAINER_WORK_DIR}" =~ ^/tmp/cassy-restore\.[a-zA-Z0-9]+$ ]] ||
        die "Unexpected container restore workspace path."

    "${CASSY_BACKUP_ENGINE}" exec \
        "${TARGET_CONTAINER_ID}" \
        chmod 0700 "${CONTAINER_WORK_DIR}"

    "${CASSY_BACKUP_ENGINE}" cp \
        "${DUMP_FILE}" \
        "${TARGET_CONTAINER_ID}:${CONTAINER_WORK_DIR}/restored.dump" ||
        die "Unable to copy PostgreSQL archive into target container."

    "${CASSY_BACKUP_ENGINE}" exec \
        "${TARGET_CONTAINER_ID}" \
        chmod 0600 "${CONTAINER_WORK_DIR}/restored.dump"

    log "Private container restore workspace initialized."
}

generate_archive_list() {
    log "Validating PostgreSQL custom-format archive."

    if [[ "${RESTORE_MODE}" == "container" ]]; then
        prepare_container_workspace

        timeout \
            --signal=TERM \
            --kill-after=15s \
            "${DECRYPT_TIMEOUT_S}s" \
            "${CASSY_BACKUP_ENGINE}" exec \
                "${TARGET_CONTAINER_ID}" \
                pg_restore \
                    --list \
                    "${CONTAINER_WORK_DIR}/restored.dump" \
            > "${LIST_FILE}" ||
            die "Unable to read PostgreSQL archive table of contents."
    else
        timeout \
            --signal=TERM \
            --kill-after=15s \
            "${DECRYPT_TIMEOUT_S}s" \
            pg_restore \
                --list \
                "${DUMP_FILE}" \
            > "${LIST_FILE}" ||
            die "Unable to read PostgreSQL archive table of contents."
    fi

    [[ -s "${LIST_FILE}" ]] ||
        die "PostgreSQL archive table of contents is empty."

    log "PostgreSQL archive table of contents validated."
}

verify_required_extensions() {
    local extension
    local result

    local -a extensions=()

    mapfile -t extensions < <(
        awk '
            /^[0-9]+;/ &&
            $4 == "EXTENSION" &&
            $5 == "-" {
                print $6
            }
        ' "${LIST_FILE}" |
            sort -u
    )

    for extension in "${extensions[@]}"; do
        [[ "${extension}" =~ ^[a-zA-Z0-9_-]+$ ]] ||
            die "Unsupported extension identifier in backup archive."

        result="$(
            target_query "
                SELECT EXISTS (
                    SELECT 1
                    FROM pg_extension
                    WHERE extname = '${extension}'
                )
            "
        )"

        [[ "${result}" == "t" ]] ||
            die "Required PostgreSQL extension is missing: ${extension}"

        log "Required extension available: ${extension}"
    done
}

filter_archive_list() {
    # Preserve extension objects initialized by InitCassyRoles.sh.
    #
    # Skip only:
    #   EXTENSION entries
    #   COMMENT entries attached to extensions
    #
    # Keep:
    #   Table definitions
    #   Table data
    #   Sequences
    #   Indexes
    #   Constraints
    #   Functions
    #   Triggers
    #   Policies
    #   Row security configuration
    #   ACLs and default ACLs
    #
    # Avoid broad substring filtering that could accidentally exclude
    # unrelated archive objects.

    awk '
        /^[0-9]+;/ {
            if ($4 == "EXTENSION") {
                next
            }

            if (
                $4 == "COMMENT" &&
                $5 == "-" &&
                $6 == "EXTENSION"
            ) {
                next
            }
        }

        {
            print
        }
    ' "${LIST_FILE}" > "${FILTERED_LIST_FILE}"

    [[ -s "${FILTERED_LIST_FILE}" ]] ||
        die "Filtered PostgreSQL archive list is empty."

    grep -Eq '^[0-9]+;' "${FILTERED_LIST_FILE}" ||
        die "No restorable objects remain in the archive."

    chmod 0600 -- "${FILTERED_LIST_FILE}"

    if [[ "${RESTORE_MODE}" == "container" ]]; then
        "${CASSY_BACKUP_ENGINE}" cp \
            "${FILTERED_LIST_FILE}" \
            "${TARGET_CONTAINER_ID}:${CONTAINER_WORK_DIR}/restore.list" ||
            die "Unable to copy filtered restore list into target container."

        "${CASSY_BACKUP_ENGINE}" exec \
            "${TARGET_CONTAINER_ID}" \
            chmod 0600 "${CONTAINER_WORK_DIR}/restore.list"
    fi

    log "Archive restore list prepared."
}


# ==============================================================================
# Transactional database restoration
# ==============================================================================

configure_restore_arguments() {
    RESTORE_ARGS=(
        "${CONNECTION_ARGS[@]}"

        --clean
        --if-exists

        --no-owner

        --single-transaction
        --exit-on-error
    )

    # Intentionally preserve archive privileges.
    #
    # Do not add:
    #   --no-privileges
    #   --no-acl
    #
    # Do not use parallel restore jobs with --single-transaction.
    # Do not use --create, which can redirect restoration to the
    # database name recorded in the original archive.
}

restore_database() {
    assert_target_identity

    verify_target_roles

    configure_restore_arguments

    log "Starting transactional PostgreSQL restore."
    log "Target database: ${DB_NAME}"
    log "Restore role: ${DB_MIGRATOR_USER}"
    log "Restore mode: ${RESTORE_MODE}"

    if [[ "${RESTORE_MODE}" == "container" ]]; then
        timeout \
            --signal=TERM \
            --kill-after=30s \
            "${RESTORE_TIMEOUT_S}s" \
            "${CASSY_BACKUP_ENGINE}" exec \
                --env "PGOPTIONS=-c lock_timeout=30000 -c statement_timeout=$(( RESTORE_TIMEOUT_S * 1000 ))" \
                "${TARGET_CONTAINER_ID}" \
                pg_restore \
                    "${RESTORE_ARGS[@]}" \
                    --use-list="${CONTAINER_WORK_DIR}/restore.list" \
                    "${CONTAINER_WORK_DIR}/restored.dump" ||
            die "PostgreSQL container restore failed."
    else
        PGPASSWORD="${DB_MIGRATOR_PASSWORD}" \
        PGOPTIONS="-c lock_timeout=30000 -c statement_timeout=$(( RESTORE_TIMEOUT_S * 1000 ))" \
            timeout \
                --signal=TERM \
                --kill-after=30s \
                "${RESTORE_TIMEOUT_S}s" \
                pg_restore \
                    "${RESTORE_ARGS[@]}" \
                    --use-list="${FILTERED_LIST_FILE}" \
                    "${DUMP_FILE}" ||
            die "PostgreSQL host restore failed."
    fi

    RESTORE_COMPLETED=true

    log "PostgreSQL restore transaction committed."
}


# ==============================================================================
# Post-restore verification
# ==============================================================================

verify_restored_schema() {
    local result

    result="$(
        target_query "
            SELECT
                to_regclass('public.schema_migrations') IS NOT NULL
                AND to_regclass('public.stores') IS NOT NULL
                AND to_regclass('public.orders') IS NOT NULL
                AND to_regclass('public.payments') IS NOT NULL
                AND to_regclass('public.audit_logs') IS NOT NULL
        "
    )"

    [[ "${result}" == "t" ]] ||
        die "Restored database is missing required Cassy tables."

    result="$(
        target_query "
            SELECT count(*) > 0
            FROM public.schema_migrations
        "
    )"

    [[ "${result}" == "t" ]] ||
        die "Restored schema migration ledger is empty."

    log "Required Cassy schema and migration ledger verified."
}

verify_restored_ledger_rls() {
    local result

    result="$(
        target_query "
            SELECT
                count(*) = 2
                AND COALESCE(
                    bool_and(relrowsecurity),
                    false
                )
            FROM pg_class
            WHERE oid IN (
                'public.orders'::regclass,
                'public.payments'::regclass
            )
        "
    )"

    [[ "${result}" == "t" ]] ||
        die "Restored ledger tables do not have RLS enabled."

    log "Restored order and payment RLS configuration verified."
}

verify_restored_grants() {
    local result

    result="$(
        target_query "
            SELECT
                has_schema_privilege(
                    '${DB_APP_USER}',
                    'public',
                    'USAGE'
                )
                AND has_table_privilege(
                    '${DB_APP_USER}',
                    'public.orders',
                    'SELECT'
                )
                AND has_table_privilege(
                    '${DB_APP_USER}',
                    'public.payments',
                    'SELECT'
                )
        "
    )"

    if [[ "${result}" != "t" ]]; then
        # Historical backups may still reference mycaffe_app.
        # InvokeRestoreDrill.sh can apply a pinned candidate migration
        # before performing its final runtime permission assertions.
        if [[ "${APP_ENV}" == "drill" &&
              -n "${MIGRATION_IMAGE:-}" ]]; then

            warn "Current application grants are incomplete."
            warn "Final grant verification is deferred to candidate migrations."

            return 0
        fi

        die "Required application grants were not restored."
    fi

    log "Required application schema and ledger grants verified."
}

verify_restored_database() {
    assert_target_identity

    verify_target_roles

    verify_restored_schema
    verify_restored_ledger_rls
    verify_restored_grants
}


# ==============================================================================
# Explicit successful cleanup
# ==============================================================================

remove_restore_artifacts() {
    if [[ -n "${CONTAINER_WORK_DIR}" ]]; then
        assert_target_identity

        "${CASSY_BACKUP_ENGINE}" exec \
            "${TARGET_CONTAINER_ID}" \
            rm -rf -- "${CONTAINER_WORK_DIR}" ||
            die "Unable to remove plaintext container restore artifacts."

        CONTAINER_WORK_DIR=""
    fi

    if [[ -n "${GPG_HOME}" &&
          -d "${GPG_HOME}" ]] &&
        command -v gpgconf >/dev/null 2>&1
    then
        gpgconf \
            --homedir "${GPG_HOME}" \
            --kill gpg-agent >/dev/null 2>&1 || true
    fi

    if [[ -n "${WORK_DIR}" &&
          -d "${WORK_DIR}" &&
          "${WORK_DIR##*/}" == cassy-restore.* ]]; then

        rm -rf -- "${WORK_DIR}" ||
            die "Unable to remove temporary restore workspace."

        WORK_DIR=""
        GPG_HOME=""
    fi

    log "Temporary restore artifacts removed."
}


# ==============================================================================
# Final reporting
# ==============================================================================

print_summary() {
    local duration=$(( SECONDS - STARTED_AT ))

    printf '\n'
    printf '%s\n' '================================================================'
    printf '%s\n' 'CASSY DATABASE RESTORE SUMMARY'
    printf '%s\n' '================================================================'

    printf 'Result          : SUCCESS\n'
    printf 'Database        : %s\n' "${DB_NAME}"
    printf 'Restore mode    : %s\n' "${RESTORE_MODE}"
    printf 'Backup bucket   : %s\n' "${R2_BACKUP_BUCKET}"
    printf 'Backup object   : %s\n' "${RESOLVED_OBJECT}"
    printf 'Encrypted bytes : %s\n' "${ARCHIVE_SIZE}"
    printf 'SHA-256         : %s\n' "${EXPECTED_SHA256}"
    printf 'Transaction     : COMMITTED\n'
    printf 'Schema          : VERIFIED\n'
    printf 'Ledger RLS      : ENABLED\n'
    printf 'Duration        : %ss\n' "${duration}"
    printf 'Completed at    : %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')"

    printf '%s\n' '================================================================'

    printf '[RESTORE SUCCESS] Database %s restored from %s.\n' \
        "${DB_NAME}" \
        "${RESOLVED_OBJECT}"
}


# ==============================================================================
# Application entry point
# ==============================================================================

main() {
    (( $# == 0 )) ||
        die "RestoreFromR2.sh does not accept positional arguments."

    stage "preflight"

    require_commands
    validate_environment
    authorize_restore

    stage "target_validation"

    configure_target
    verify_postgres_version
    verify_target_roles

    stage "backup_resolution"

    resolve_backup_object
    initialize_workspace

    stage "download"

    download_backup

    stage "checksum_verification"

    verify_checksum_manifest

    stage "decryption"

    decrypt_backup

    stage "archive_validation"

    generate_archive_list
    verify_required_extensions
    filter_archive_list

    stage "database_restore"

    restore_database

    stage "post_restore_verification"

    verify_restored_database

    stage "cleanup"

    remove_restore_artifacts

    FAILURE_STAGE="completed"

    print_summary
}

main "$@"
