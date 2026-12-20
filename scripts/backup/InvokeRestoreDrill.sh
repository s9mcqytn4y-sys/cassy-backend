#!/usr/bin/env bash
# ==============================================================================
# Cassy by AzureDevID
# InvokeRestoreDrill.sh
#
# Automated PostgreSQL disaster recovery verification.
#
# Workflow:
#   1. Create an isolated PostgreSQL 18 container.
#   2. Initialize database roles using InitCassyRoles.sh.
#   3. Restore an encrypted Cloudflare R2 backup.
#   4. Optionally apply candidate database migrations.
#   5. Verify restored schema, runtime permissions, and ledger RLS.
#   6. Compare restored database metadata with the source database.
#   7. Remove all disposable containers and anonymous volumes.
#   8. Publish restore drill freshness metrics after successful verification.
#
# Safety:
#   - Never restores into the source database.
#   - No published database ports.
#   - Disposable database credentials.
#   - Isolated container networking.
#   - Read-only source database queries.
#   - No automatic repair of restored grants or RLS policies.
#   - Exactly one RESULT line on normal completion or handled failure.
#
# Required environment:
#   Same backup credentials required by RestoreFromR2.sh.
#
# Optional environment:
#   BACKUP_OBJECT
#   SOURCE_CONTAINER
#   SOURCE_DB
#   SOURCE_DB_USER
#   PG_IMAGE
#   INIT_SCRIPT
#   MIGRATION_IMAGE
#   DRILL_STARTUP_TIMEOUT_S
#   DRILL_RESTORE_TIMEOUT_S
#   DRILL_MIGRATION_TIMEOUT_S
#   DRILL_QUERY_TIMEOUT_S
#   DRILL_REQUIRE_SOURCE
#   DRILL_STRICT_ROW_COUNTS
#   METRICS_TEXTFILE_DIR
#
# Usage:
#   ./scripts/backup/InvokeRestoreDrill.sh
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


# ==============================================================================
# Configuration
# ==============================================================================

readonly SCRIPT_DIR="$(
    cd "$(dirname "${BASH_SOURCE[0]}")" &&
        pwd -P
)"

readonly RESTORE_SCRIPT="${SCRIPT_DIR}/RestoreFromR2.sh"

readonly PG_IMAGE="${PG_IMAGE:-docker.io/library/postgres:18-alpine}"

readonly SOURCE_CONTAINER="${SOURCE_CONTAINER:-CassyPostgresProd}"
readonly SOURCE_DB="${SOURCE_DB:-${DB_NAME:-cassy_prod}}"
readonly SOURCE_DB_USER="${SOURCE_DB_USER:-cassy_backup}"

readonly BACKUP_OBJECT="${BACKUP_OBJECT:-latest}"
readonly MIGRATION_IMAGE="${MIGRATION_IMAGE:-}"

readonly DRILL_DB="cassy_drill"

readonly DRILL_ADMIN_USER="postgres"
readonly DRILL_MIGRATOR_USER="cassy_migrator"
readonly DRILL_APP_USER="cassy_app"
readonly DRILL_BACKUP_USER="cassy_backup"

readonly DRILL_ID="cassy-restore-drill-$$-${RANDOM}"

readonly DRILL_CONTAINER="${DRILL_ID}-postgres"
readonly MIGRATION_CONTAINER="${DRILL_ID}-migrate"

readonly DRILL_LABEL="com.azuredevid.cassy.restore-drill=${DRILL_ID}"

readonly STARTUP_TIMEOUT_S="${DRILL_STARTUP_TIMEOUT_S:-120}"
readonly RESTORE_TIMEOUT_S="${DRILL_RESTORE_TIMEOUT_S:-3600}"
readonly MIGRATION_TIMEOUT_S="${DRILL_MIGRATION_TIMEOUT_S:-600}"
readonly QUERY_TIMEOUT_S="${DRILL_QUERY_TIMEOUT_S:-60}"

readonly REQUIRE_SOURCE="${DRILL_REQUIRE_SOURCE:-true}"
readonly STRICT_ROW_COUNTS="${DRILL_STRICT_ROW_COUNTS:-false}"

readonly METRICS_DIR="${METRICS_TEXTFILE_DIR:-/var/lib/cassy/metrics}"

readonly IDENTIFIER_RE='^[a-zA-Z_][a-zA-Z0-9_]{0,62}$'
readonly DIGEST_IMAGE_RE='^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[a-f0-9]{64}$'

readonly STARTED_AT="${SECONDS}"

WORK_DIR=""
RESOLVED_INIT_SCRIPT=""
METRICS_TEMP_FILE=""

DRILL_CONTAINER_CREATED=false
MIGRATION_CONTAINER_CREATED=false

STATUS="FAIL"
FAILURE_STAGE="initialization"
SOURCE_COMPARISON="NOT_RUN"
ROW_COUNT_COMPARISON="NOT_RUN"

RESTORED_MIGRATIONS=0
RESTORED_STORES=0
RESTORED_ORDERS=0
RESTORED_PAYMENTS=0
RESTORED_AUDIT_LOGS=0

SOURCE_MIGRATIONS=0
SOURCE_STORES=0
SOURCE_ORDERS=0
SOURCE_PAYMENTS=0
SOURCE_AUDIT_LOGS=0

RESTORED_MIGRATION_FINGERPRINT=""
SOURCE_MIGRATION_FINGERPRINT=""

ADMIN_PASSWORD=""
MIGRATOR_PASSWORD=""
APP_PASSWORD=""

declare -a RESTORED_COUNTS=()
declare -a SOURCE_COUNTS=()


# ==============================================================================
# Logging
# ==============================================================================

log() {
    printf '[DRILL] %s\n' "$*"
}

warn() {
    printf '[DRILL WARNING] %s\n' "$*" >&2
}

die() {
    printf '[DRILL ERROR] %s\n' "$*" >&2
    exit 1
}

stage() {
    FAILURE_STAGE="$1"

    log "Stage: ${FAILURE_STAGE}"
}


# ==============================================================================
# Container ownership and cleanup
# ==============================================================================

owns_container() {
    local container="$1"
    local actual_label

    actual_label="$(
        "${CASSY_BACKUP_ENGINE}" inspect \
            --format '{{index .Config.Labels "com.azuredevid.cassy.restore-drill"}}' \
            "${container}" 2>/dev/null
    )" || return 1

    [[ "${actual_label}" == "${DRILL_ID}" ]]
}

remove_owned_container() {
    local container="$1"

    if ! "${CASSY_BACKUP_ENGINE}" inspect "${container}" >/dev/null 2>&1; then
        return 0
    fi

    owns_container "${container}" ||
        return 1

    # Remove anonymous PostgreSQL volumes containing restored data.
    "${CASSY_BACKUP_ENGINE}" rm \
        --force \
        --volumes \
        "${container}" >/dev/null
}

cleanup_resources() {
    local cleanup_failed=false

    if [[ "${MIGRATION_CONTAINER_CREATED}" == "true" ]]; then
        if remove_owned_container "${MIGRATION_CONTAINER}"; then
            MIGRATION_CONTAINER_CREATED=false
        else
            warn "Unable to remove disposable migration container."
            cleanup_failed=true
        fi
    fi

    if [[ "${DRILL_CONTAINER_CREATED}" == "true" ]]; then
        if remove_owned_container "${DRILL_CONTAINER}"; then
            DRILL_CONTAINER_CREATED=false
        else
            warn "Unable to remove disposable PostgreSQL container."
            cleanup_failed=true
        fi
    fi

    if [[ -n "${METRICS_TEMP_FILE}" ]]; then
        rm -f -- "${METRICS_TEMP_FILE}" ||
            cleanup_failed=true
    fi

    if [[ -n "${WORK_DIR}" &&
          -d "${WORK_DIR}" &&
          "${WORK_DIR##*/}" == cassy-restore-drill.* ]]; then
        if rm -rf -- "${WORK_DIR}"; then
            WORK_DIR=""
        else
            warn "Unable to remove temporary drill workspace."
            cleanup_failed=true
        fi
    fi

    unset ADMIN_PASSWORD
    unset MIGRATOR_PASSWORD
    unset APP_PASSWORD

    [[ "${cleanup_failed}" == "false" ]]
}

print_result() {
    local duration=$(( SECONDS - STARTED_AT ))

    printf \
        'RESULT %s at=%s object=%s duration_s=%s migrations=%s orders=%s source_comparison=%s row_counts=%s stage=%s\n' \
        "${STATUS}" \
        "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" \
        "${BACKUP_OBJECT}" \
        "${duration}" \
        "${RESTORED_MIGRATIONS}" \
        "${RESTORED_ORDERS}" \
        "${SOURCE_COMPARISON}" \
        "${ROW_COUNT_COMPARISON}" \
        "${FAILURE_STAGE}"
}

on_exit() {
    local exit_code=$?

    trap - EXIT

    set +e

    if (( exit_code != 0 )); then
        STATUS="FAIL"

        warn "Restore drill failed during ${FAILURE_STAGE}."
    fi

    if ! cleanup_resources; then
        STATUS="FAIL"
        FAILURE_STAGE="cleanup"
        exit_code=1
    fi

    if [[ "${STATUS}" == "PASS" ]]; then
        exit_code=0
    elif (( exit_code == 0 )); then
        exit_code=1
    fi

    print_result

    exit "${exit_code}"
}

trap on_exit EXIT
trap 'exit 130' INT
trap 'exit 143' TERM


# ==============================================================================
# Preflight validation
# ==============================================================================

require_commands() {
    local executable

    for executable in \
        "${CASSY_BACKUP_ENGINE}" \
        aws \
        gpg \
        sha256sum \
        openssl \
        timeout \
        mktemp \
        chmod \
        stat \
        date \
        sleep \
        awk \
        grep \
        cat \
        rm \
        mv \
        bash
    do
        command -v "${executable}" >/dev/null 2>&1 ||
            die "Required command not found: ${executable}"
    done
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

validate_environment() {
    [[ "${SOURCE_DB}" =~ ${IDENTIFIER_RE} ]] ||
        die "Invalid source database name."

    [[ "${SOURCE_DB_USER}" =~ ${IDENTIFIER_RE} ]] ||
        die "Invalid source database role."

    [[ "${SOURCE_CONTAINER}" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ ]] ||
        die "Invalid source container name."

    [[ "${SOURCE_CONTAINER}" != "${DRILL_CONTAINER}" ]] ||
        die "Source and restore target containers must differ."

    [[ "${SOURCE_DB}" != "${DRILL_DB}" ]] ||
        die "Source database must not use the reserved drill database name."

    [[ "${BACKUP_OBJECT}" =~ ^[a-zA-Z0-9_./-]+$ ]] ||
        die "Invalid backup object identifier."

    [[ "${BACKUP_OBJECT}" != -* &&
       "${BACKUP_OBJECT}" != *".."* ]] ||
        die "Unsafe backup object identifier."

    [[ -n "${R2_ENDPOINT:-}" ]] ||
        die "R2_ENDPOINT is required."

    [[ -n "${AWS_ACCESS_KEY_ID:-}" ]] ||
        die "AWS_ACCESS_KEY_ID is required."

    [[ -n "${AWS_SECRET_ACCESS_KEY:-}" ]] ||
        die "AWS_SECRET_ACCESS_KEY is required."

    [[ -n "${BACKUP_ENCRYPTION_PASSPHRASE:-}" ]] ||
        die "BACKUP_ENCRYPTION_PASSPHRASE is required."

    validate_timeout \
        "DRILL_STARTUP_TIMEOUT_S" \
        "${STARTUP_TIMEOUT_S}" \
        600

    validate_timeout \
        "DRILL_RESTORE_TIMEOUT_S" \
        "${RESTORE_TIMEOUT_S}" \
        14400

    validate_timeout \
        "DRILL_MIGRATION_TIMEOUT_S" \
        "${MIGRATION_TIMEOUT_S}" \
        3600

    validate_timeout \
        "DRILL_QUERY_TIMEOUT_S" \
        "${QUERY_TIMEOUT_S}" \
        600

    validate_boolean \
        "DRILL_REQUIRE_SOURCE" \
        "${REQUIRE_SOURCE}"

    validate_boolean \
        "DRILL_STRICT_ROW_COUNTS" \
        "${STRICT_ROW_COUNTS}"

    if [[ -n "${MIGRATION_IMAGE}" ]]; then
        [[ "${MIGRATION_IMAGE}" =~ ${DIGEST_IMAGE_RE} ]] ||
            die "MIGRATION_IMAGE must be pinned by SHA-256 digest."
    fi
}

validate_container_runtime() {

    validate_local_container_runtime

    "${CASSY_BACKUP_ENGINE}" info >/dev/null 2>&1 ||
        die "Container engine is unavailable."
}

resolve_source_files() {
    [[ -f "${RESTORE_SCRIPT}" && -r "${RESTORE_SCRIPT}" ]] ||
        die "RestoreFromR2.sh is missing or unreadable."

    bash -n "${RESTORE_SCRIPT}" ||
        die "RestoreFromR2.sh contains invalid Bash syntax."

    if [[ -n "${INIT_SCRIPT:-}" ]]; then
        RESOLVED_INIT_SCRIPT="${INIT_SCRIPT}"
    else
        RESOLVED_INIT_SCRIPT="${SCRIPT_DIR}/../../../Docker/Postgres/InitCassyRoles.sh"
    fi

    [[ -f "${RESOLVED_INIT_SCRIPT}" &&
       -r "${RESOLVED_INIT_SCRIPT}" ]] ||
        die "InitCassyRoles.sh is missing or unreadable."

    # Do not synthesize replacement database grants.
    # The drill must exercise the actual production role contract.

    log "Using the configured PostgreSQL role initialization script."
}

validate_source_database() {
    local running

    if ! "${CASSY_BACKUP_ENGINE}" inspect "${SOURCE_CONTAINER}" >/dev/null 2>&1; then
        if [[ "${REQUIRE_SOURCE}" == "true" ]]; then
            die "Required source database container was not found."
        fi

        SOURCE_COMPARISON="SKIPPED"

        warn "Source database comparison explicitly optional."

        return 0
    fi

    running="$(
        "${CASSY_BACKUP_ENGINE}" inspect \
            --format '{{.State.Running}}' \
            "${SOURCE_CONTAINER}"
    )"

    [[ "${running}" == "true" ]] ||
        die "Source database container is not running."
}


# ==============================================================================
# Disposable workspace and credentials
# ==============================================================================

initialize_workspace() {
    WORK_DIR="$(
        mktemp -d "${TMPDIR:-/tmp}/cassy-restore-drill.XXXXXXXX"
    )"

    chmod 0700 -- "${WORK_DIR}"

    ADMIN_PASSWORD="$(openssl rand -hex 32)"
    MIGRATOR_PASSWORD="$(openssl rand -hex 32)"
    APP_PASSWORD="$(openssl rand -hex 32)"

    [[ "${#ADMIN_PASSWORD}" == "64" &&
       "${#MIGRATOR_PASSWORD}" == "64" &&
       "${#APP_PASSWORD}" == "64" ]] ||
        die "Unable to generate disposable database credentials."

    log "Disposable restore workspace initialized."
}

prepare_images() {
    "${CASSY_BACKUP_ENGINE}" image inspect "${PG_IMAGE}" >/dev/null 2>&1 ||
        "${CASSY_BACKUP_ENGINE}" pull --quiet "${PG_IMAGE}" >/dev/null

    if [[ -n "${MIGRATION_IMAGE}" ]]; then
        "${CASSY_BACKUP_ENGINE}" image inspect "${MIGRATION_IMAGE}" >/dev/null 2>&1 ||
            "${CASSY_BACKUP_ENGINE}" pull --quiet "${MIGRATION_IMAGE}" >/dev/null
    fi
}


# ==============================================================================
# Disposable PostgreSQL container
# ==============================================================================

create_drill_container() {
    local env_file="${WORK_DIR}/postgres.env"
    local init_file="${WORK_DIR}/00-init-roles.sh"

    cat > "${env_file}" <<EOF
POSTGRES_USER=${DRILL_ADMIN_USER}
POSTGRES_PASSWORD=${ADMIN_PASSWORD}
POSTGRES_DB=${DRILL_DB}
POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256
DB_MIGRATOR_USER=${DRILL_MIGRATOR_USER}
DB_MIGRATOR_PASSWORD=${MIGRATOR_PASSWORD}
DB_APP_USER=${DRILL_APP_USER}
DB_APP_PASSWORD=${APP_PASSWORD}
DB_BACKUP_USER=${DRILL_BACKUP_USER}
EOF

    chmod 0600 -- "${env_file}"

    cat "${RESOLVED_INIT_SCRIPT}" > "${init_file}"

    chmod 0755 -- "${init_file}"

    "${CASSY_BACKUP_ENGINE}" create \
        --name "${DRILL_CONTAINER}" \
        --label "${DRILL_LABEL}" \
        --network none \
        --restart no \
        --env-file "${env_file}" \
        --security-opt no-new-privileges:true \
        "${PG_IMAGE}" >/dev/null

    DRILL_CONTAINER_CREATED=true

    rm -f -- "${env_file}"

    "${CASSY_BACKUP_ENGINE}" cp \
        "${init_file}" \
        "${DRILL_CONTAINER}:/docker-entrypoint-initdb.d/00-init-roles.sh"

    "${CASSY_BACKUP_ENGINE}" start "${DRILL_CONTAINER}" >/dev/null

    log "Disposable PostgreSQL container started."
}

assert_drill_target() {
    [[ "${DRILL_CONTAINER_CREATED}" == "true" ]] ||
        die "Restore target container has not been created."

    owns_container "${DRILL_CONTAINER}" ||
        die "Restore target ownership verification failed."

    local source_id=""
    local target_id

    target_id="$(
        "${CASSY_BACKUP_ENGINE}" inspect \
            --format '{{.Id}}' \
            "${DRILL_CONTAINER}"
    )"

    if "${CASSY_BACKUP_ENGINE}" inspect "${SOURCE_CONTAINER}" >/dev/null 2>&1; then
        source_id="$(
            "${CASSY_BACKUP_ENGINE}" inspect \
                --format '{{.Id}}' \
                "${SOURCE_CONTAINER}"
        )"

        [[ "${target_id}" != "${source_id}" ]] ||
            die "Restore target resolves to the source database container."
    fi

    [[ "${DRILL_DB}" == "cassy_drill" ]] ||
        die "Unexpected restore target database."
}

wait_for_postgres() {
    local deadline=$(( SECONDS + STARTUP_TIMEOUT_S ))
    local running
    local logs

    while (( SECONDS < deadline )); do
        running="$(
            "${CASSY_BACKUP_ENGINE}" inspect \
                --format '{{.State.Running}}' \
                "${DRILL_CONTAINER}"
        )" || die "Unable to inspect disposable PostgreSQL."

        [[ "${running}" == "true" ]] ||
            die "Disposable PostgreSQL exited during initialization."

        logs="$("${CASSY_BACKUP_ENGINE}" logs "${DRILL_CONTAINER}" 2>&1)" ||
            die "Unable to read PostgreSQL startup status."

        if [[ "${logs}" == *"PostgreSQL init process complete"* ]] &&
            "${CASSY_BACKUP_ENGINE}" exec \
                "${DRILL_CONTAINER}" \
                pg_isready \
                    --quiet \
                    --host=127.0.0.1 \
                    --username="${DRILL_MIGRATOR_USER}" \
                    --dbname="${DRILL_DB}"
        then
            log "PostgreSQL initialization completed."

            return 0
        fi

        sleep 1
    done

    die "Disposable PostgreSQL did not become ready before timeout."
}


# ==============================================================================
# Read-only database queries
# ==============================================================================

query() {
    local container="$1"
    local user="$2"
    local database="$3"
    local sql="$4"

    timeout \
        --signal=TERM \
        --kill-after=10s \
        "${QUERY_TIMEOUT_S}s" \
        "${CASSY_BACKUP_ENGINE}" exec \
            --env "PGOPTIONS=-c default_transaction_read_only=on -c statement_timeout=$(( QUERY_TIMEOUT_S * 1000 )) -c lock_timeout=5000" \
            --env PGCONNECT_TIMEOUT=5 \
            "${container}" \
            psql \
                --no-psqlrc \
                --quiet \
                --tuples-only \
                --no-align \
                --no-password \
                --set=ON_ERROR_STOP=1 \
                --username="${user}" \
                --dbname="${database}" \
                --command="${sql}"
}

drill_query() {
    local user="$1"
    local sql="$2"

    assert_drill_target

    query \
        "${DRILL_CONTAINER}" \
        "${user}" \
        "${DRILL_DB}" \
        "${sql}"
}

source_query() {
    local sql="$1"

    query \
        "${SOURCE_CONTAINER}" \
        "${SOURCE_DB_USER}" \
        "${SOURCE_DB}" \
        "${sql}"
}

runtime_query() {
    local sql="$1"

    assert_drill_target

    # Exercise actual TCP authentication as the runtime role.
    # Local socket authentication alone does not prove the API can log in.

    timeout \
        --signal=TERM \
        --kill-after=10s \
        "${QUERY_TIMEOUT_S}s" \
        "${CASSY_BACKUP_ENGINE}" exec \
            --env "PGOPTIONS=-c default_transaction_read_only=on -c statement_timeout=$(( QUERY_TIMEOUT_S * 1000 )) -c lock_timeout=5000" \
            --env PGCONNECT_TIMEOUT=5 \
            "${DRILL_CONTAINER}" \
            sh -ec '
                export PGPASSWORD="${DB_APP_PASSWORD:?}"

                exec psql \
                    --no-psqlrc \
                    --quiet \
                    --tuples-only \
                    --no-align \
                    --no-password \
                    --set=ON_ERROR_STOP=1 \
                    --host=127.0.0.1 \
                    --username="$1" \
                    --dbname="$2" \
                    --command="$3"
            ' sh \
            "${DRILL_APP_USER}" \
            "${DRILL_DB}" \
            "${sql}"
}

verify_postgres_version() {
    local version

    version="$(
        drill_query \
            "${DRILL_ADMIN_USER}" \
            "SHOW server_version_num"
    )"

    [[ "${version}" =~ ^[0-9]+$ ]] ||
        die "Invalid PostgreSQL server version response."

    (( version >= 180000 && version < 190000 )) ||
        die "Restore drill requires PostgreSQL major version 18."

    log "PostgreSQL 18 runtime verified."
}


# ==============================================================================
# Restore encrypted R2 backup
# ==============================================================================

restore_backup() {
    assert_drill_target

    log "Restoring encrypted backup into disposable PostgreSQL."

    # Explicitly override every known target selector.
    # Remove inherited database URLs to avoid accidental source connections.

    (
        unset DATABASE_URL
        unset DATABASE_MIGRATION_URL
        unset DATABASE_MIGRATOR_URL
        unset DATABASE_ADMIN_URL

        unset PGHOST
        unset PGPORT
        unset PGDATABASE
        unset PGUSER
        unset PGPASSWORD
        unset PGSERVICE
        unset PGSERVICEFILE

        export APP_ENV=drill

        export BACKUP_OBJECT

        export DB_CONTAINER="${DRILL_CONTAINER}"
        export DB_NAME="${DRILL_DB}"

        export DB_USER="${DRILL_MIGRATOR_USER}"
        export DB_MIGRATOR_USER="${DRILL_MIGRATOR_USER}"
        export DB_MIGRATOR_PASSWORD="${MIGRATOR_PASSWORD}"

        export DB_APP_USER="${DRILL_APP_USER}"
        export DB_APP_PASSWORD="${APP_PASSWORD}"

        export DB_BACKUP_USER="${DRILL_BACKUP_USER}"

        timeout \
            --signal=TERM \
            --kill-after=30s \
            "${RESTORE_TIMEOUT_S}s" \
            bash "${RESTORE_SCRIPT}"
    ) || die "Encrypted backup restoration failed."

    assert_drill_target

    log "Backup restoration completed."
}


# ==============================================================================
# Optional candidate migrations
# ==============================================================================

apply_candidate_migrations() {
    if [[ -z "${MIGRATION_IMAGE}" ]]; then
        log "Candidate migration step skipped."

        return 0
    fi

    assert_drill_target

    local env_file="${WORK_DIR}/migration.env"
    local migration_url

    migration_url="postgres://${DRILL_MIGRATOR_USER}:${MIGRATOR_PASSWORD}@127.0.0.1:5432/${DRILL_DB}?sslmode=disable"

    cat > "${env_file}" <<EOF
APP_ENV=test
DATABASE_URL=${migration_url}
DATABASE_MIGRATOR_URL=${migration_url}
DATABASE_MIGRATION_URL=${migration_url}
DB_MIGRATOR_USER=${DRILL_MIGRATOR_USER}
DB_MIGRATOR_PASSWORD=${MIGRATOR_PASSWORD}
DB_APP_USER=${DRILL_APP_USER}
DB_APP_PASSWORD=${APP_PASSWORD}
DB_NAME=${DRILL_DB}
EOF

    chmod 0600 -- "${env_file}"

    log "Applying pinned candidate migrations."

    "${CASSY_BACKUP_ENGINE}" create \
        --name "${MIGRATION_CONTAINER}" \
        --label "${DRILL_LABEL}" \
        --network "container:${DRILL_CONTAINER}" \
        --restart no \
        --env-file "${env_file}" \
        --security-opt no-new-privileges:true \
        --entrypoint /app/cassy-migrate \
        "${MIGRATION_IMAGE}" \
        -action=up >/dev/null

    MIGRATION_CONTAINER_CREATED=true

    rm -f -- "${env_file}"

    unset migration_url

    # Suppress candidate logs because migration errors may contain
    # database connection strings or restored data.

    timeout \
        --signal=TERM \
        --kill-after=30s \
        "${MIGRATION_TIMEOUT_S}s" \
        "${CASSY_BACKUP_ENGINE}" start \
            --attach \
            "${MIGRATION_CONTAINER}" >/dev/null 2>&1 ||
        die "Candidate migration execution failed."

    local exit_code

    exit_code="$(
        "${CASSY_BACKUP_ENGINE}" inspect \
            --format '{{.State.ExitCode}}' \
            "${MIGRATION_CONTAINER}"
    )"

    [[ "${exit_code}" == "0" ]] ||
        die "Candidate migration exited unsuccessfully."

    remove_owned_container "${MIGRATION_CONTAINER}" ||
        die "Unable to remove completed migration container."

    MIGRATION_CONTAINER_CREATED=false

    log "Candidate migrations completed."
}


# ==============================================================================
# Restored runtime security verification
# ==============================================================================

verify_runtime_role() {
    local result

    result="$(
        runtime_query "
            SELECT
                current_user = 'cassy_app'
                AND session_user = 'cassy_app'
                AND rolcanlogin
                AND NOT rolsuper
                AND NOT rolbypassrls
                AND NOT rolcreatedb
                AND NOT rolcreaterole
                AND NOT rolreplication
            FROM pg_roles
            WHERE rolname = current_user
        "
    )"

    [[ "${result}" == "t" ]] ||
        die "Runtime role has unexpected PostgreSQL privileges."

    result="$(
        runtime_query "
            SELECT
                NOT pg_has_role(
                    current_user,
                    'cassy_migrator',
                    'MEMBER'
                )
                AND NOT pg_has_role(
                    current_user,
                    'cassy_backup',
                    'MEMBER'
                )
        "
    )"

    [[ "${result}" == "t" ]] ||
        die "Runtime role has privileged role membership."

    log "Runtime TCP authentication and role privileges verified."
}

verify_runtime_grants() {
    local result

    result="$(
        runtime_query "
            SELECT
                has_schema_privilege(
                    current_user,
                    'public',
                    'USAGE'
                )
                AND has_table_privilege(
                    current_user,
                    'public.orders',
                    'SELECT'
                )
                AND has_table_privilege(
                    current_user,
                    'public.payments',
                    'SELECT'
                )
        "
    )"

    [[ "${result}" == "t" ]] ||
        die "Required runtime schema or ledger grants are missing."

    log "Runtime schema and ledger read permissions verified."
}

verify_ledger_rls() {
    local result

    result="$(
        drill_query \
            "${DRILL_ADMIN_USER}" \
            "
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

    result="$(
        runtime_query "
            SELECT
                row_security_active('public.orders'::regclass)
                AND row_security_active('public.payments'::regclass)
        "
    )"

    [[ "${result}" == "t" ]] ||
        die "Ledger RLS is not active for the runtime role."

    result="$(
        runtime_query "
            SELECT
                (SELECT count(*) FROM public.orders) = 0
                AND
                (SELECT count(*) FROM public.payments) = 0
        "
    )"

    [[ "${result}" == "t" ]] ||
        die "Unbound runtime session can read tenant ledger rows."

    log "Ledger RLS and unbound runtime isolation verified."
}

verify_restored_security() {
    verify_runtime_role
    verify_runtime_grants
    verify_ledger_rls
}


# ==============================================================================
# Schema migration and row count verification
# ==============================================================================

readonly COUNT_SQL="
    SELECT
        (SELECT count(*) FROM public.schema_migrations)
        || ' ' ||
        (SELECT count(*) FROM public.stores)
        || ' ' ||
        (SELECT count(*) FROM public.orders)
        || ' ' ||
        (SELECT count(*) FROM public.payments)
        || ' ' ||
        (SELECT count(*) FROM public.audit_logs)
"

readonly MIGRATION_FINGERPRINT_SQL="
    SELECT
        encode(
            sha256(
                convert_to(
                    COALESCE(
                        string_agg(
                            row_data,
                            E'\n'
                            ORDER BY row_data COLLATE \"C\"
                        ),
                        ''
                    ),
                    'UTF8'
                )
            ),
            'hex'
        )
    FROM (
        SELECT
            to_jsonb(migration_row)::text AS row_data
        FROM public.schema_migrations AS migration_row
    ) AS migration_records
"

validate_counts() {
    local value="$1"

    [[ "${value}" =~ ^[0-9]+(\ [0-9]+){4}$ ]] ||
        die "Unexpected database row count response."
}

collect_restored_metadata() {
    local counts

    counts="$(
        drill_query \
            "${DRILL_ADMIN_USER}" \
            "${COUNT_SQL}"
    )"

    validate_counts "${counts}"

    read -r -a RESTORED_COUNTS <<< "${counts}"

    RESTORED_MIGRATIONS="${RESTORED_COUNTS[0]}"
    RESTORED_STORES="${RESTORED_COUNTS[1]}"
    RESTORED_ORDERS="${RESTORED_COUNTS[2]}"
    RESTORED_PAYMENTS="${RESTORED_COUNTS[3]}"
    RESTORED_AUDIT_LOGS="${RESTORED_COUNTS[4]}"

    (( RESTORED_MIGRATIONS > 0 )) ||
        die "Restored migration ledger is empty."

    RESTORED_MIGRATION_FINGERPRINT="$(
        drill_query \
            "${DRILL_ADMIN_USER}" \
            "${MIGRATION_FINGERPRINT_SQL}"
    )"

    [[ "${RESTORED_MIGRATION_FINGERPRINT}" =~ ^[a-f0-9]{64}$ ]] ||
        die "Invalid restored migration fingerprint."

    log "Restored database metadata collected."
}

collect_source_metadata() {
    local counts

    counts="$(source_query "${COUNT_SQL}")" ||
        die "Unable to collect read-only source database counts."

    validate_counts "${counts}"

    read -r -a SOURCE_COUNTS <<< "${counts}"

    SOURCE_MIGRATIONS="${SOURCE_COUNTS[0]}"
    SOURCE_STORES="${SOURCE_COUNTS[1]}"
    SOURCE_ORDERS="${SOURCE_COUNTS[2]}"
    SOURCE_PAYMENTS="${SOURCE_COUNTS[3]}"
    SOURCE_AUDIT_LOGS="${SOURCE_COUNTS[4]}"

    SOURCE_MIGRATION_FINGERPRINT="$(
        source_query "${MIGRATION_FINGERPRINT_SQL}"
    )" || die "Unable to collect source migration fingerprint."

    [[ "${SOURCE_MIGRATION_FINGERPRINT}" =~ ^[a-f0-9]{64}$ ]] ||
        die "Invalid source migration fingerprint."

    log "Source database metadata collected using read-only queries."
}

compare_row_count() {
    local table="$1"
    local restored="$2"
    local source="$3"

    if (( restored > source )); then
        warn "${table}: restored=${restored}, source=${source}"

        ROW_COUNT_COMPARISON="WARNING"

        if [[ "${STRICT_ROW_COUNTS}" == "true" ]]; then
            die "${table}: restored row count exceeds source row count."
        fi
    fi
}

compare_source_database() {
    if [[ "${SOURCE_COMPARISON}" == "SKIPPED" ]]; then
        ROW_COUNT_COMPARISON="SKIPPED"

        return 0
    fi

    collect_source_metadata

    SOURCE_COMPARISON="FAIL"
    ROW_COUNT_COMPARISON="PASS"

    if [[ -z "${MIGRATION_IMAGE}" ]]; then
        [[ "${RESTORED_MIGRATIONS}" == "${SOURCE_MIGRATIONS}" ]] ||
            die "Restored migration count differs from source."

        [[ "${RESTORED_MIGRATION_FINGERPRINT}" == "${SOURCE_MIGRATION_FINGERPRINT}" ]] ||
            die "Restored migration records differ from source."
    else
        # Candidate migrations may legitimately advance the schema
        # beyond the currently deployed source database.

        (( RESTORED_MIGRATIONS >= SOURCE_MIGRATIONS )) ||
            die "Candidate migration ledger is behind the source database."

        if [[ "${RESTORED_MIGRATION_FINGERPRINT}" != "${SOURCE_MIGRATION_FINGERPRINT}" ]]; then
            warn "Candidate migration ledger differs from live schema."
        fi
    fi

    compare_row_count \
        stores \
        "${RESTORED_STORES}" \
        "${SOURCE_STORES}"

    compare_row_count \
        orders \
        "${RESTORED_ORDERS}" \
        "${SOURCE_ORDERS}"

    compare_row_count \
        payments \
        "${RESTORED_PAYMENTS}" \
        "${SOURCE_PAYMENTS}"

    compare_row_count \
        audit_logs \
        "${RESTORED_AUDIT_LOGS}" \
        "${SOURCE_AUDIT_LOGS}"

    SOURCE_COMPARISON="PASS"

    log "Source database comparison completed."
}

print_database_summary() {
    printf '\n'

    printf '%-18s %12s %12s\n' \
        "TABLE" \
        "RESTORED" \
        "SOURCE"

    printf '%s\n' \
        '--------------------------------------------'

    local -a tables=(
        schema_migrations
        stores
        orders
        payments
        audit_logs
    )

    local index
    local source_value

    for index in "${!tables[@]}"; do
        source_value="N/A"

        if [[ "${SOURCE_COMPARISON}" != "SKIPPED" ]]; then
            source_value="${SOURCE_COUNTS[index]}"
        fi

        printf '%-18s %12s %12s\n' \
            "${tables[index]}" \
            "${RESTORED_COUNTS[index]}" \
            "${source_value}"
    done

    printf '\n'

    log "Restored migration fingerprint: ${RESTORED_MIGRATION_FINGERPRINT}"
    log "Source comparison: ${SOURCE_COMPARISON}"
    log "Row count comparison: ${ROW_COUNT_COMPARISON}"
}


# ==============================================================================
# Prometheus freshness metrics
# ==============================================================================

write_success_metrics() {
    if [[ ! -d "${METRICS_DIR}" ]]; then
        warn "Metrics directory does not exist; publication skipped."

        return 0
    fi

    [[ ! -L "${METRICS_DIR}" ]] ||
        die "Metrics directory must not be a symbolic link."

    [[ -w "${METRICS_DIR}" ]] ||
        die "Metrics directory is not writable."

    local destination="${METRICS_DIR}/restore_drill.prom"
    local completed_at
    local duration
    local source_verified=0

    [[ ! -L "${destination}" ]] ||
        die "Restore drill metrics destination is a symbolic link."

    if [[ -e "${destination}" ]]; then
        [[ -f "${destination}" ]] ||
            die "Restore drill metrics destination is not a regular file."
    fi

    if [[ "${SOURCE_COMPARISON}" == "PASS" ]]; then
        source_verified=1
    fi

    completed_at="$(date -u '+%s')"
    duration=$(( SECONDS - STARTED_AT ))

    METRICS_TEMP_FILE="$(
        mktemp "${METRICS_DIR}/.restore-drill.prom.XXXXXXXX"
    )"

    cat > "${METRICS_TEMP_FILE}" <<EOF
# HELP cassy_restore_drill_last_success_timestamp_seconds Unix timestamp of the last successful restore drill.
# TYPE cassy_restore_drill_last_success_timestamp_seconds gauge
cassy_restore_drill_last_success_timestamp_seconds ${completed_at}
# HELP cassy_restore_drill_last_duration_seconds Duration of the last successful restore drill.
# TYPE cassy_restore_drill_last_duration_seconds gauge
cassy_restore_drill_last_duration_seconds ${duration}
# HELP cassy_restore_drill_last_migrations Number of restored migration records.
# TYPE cassy_restore_drill_last_migrations gauge
cassy_restore_drill_last_migrations ${RESTORED_MIGRATIONS}
# HELP cassy_restore_drill_last_source_verified Whether the source comparison was performed successfully.
# TYPE cassy_restore_drill_last_source_verified gauge
cassy_restore_drill_last_source_verified ${source_verified}
EOF

    chmod 0644 -- "${METRICS_TEMP_FILE}"

    mv -fT -- \
        "${METRICS_TEMP_FILE}" \
        "${destination}"

    METRICS_TEMP_FILE=""

    log "Restore drill freshness metrics published."
}


# ==============================================================================
# Application entry point
# ==============================================================================

main() {
    (( $# == 0 )) ||
        die "InvokeRestoreDrill.sh does not accept positional arguments."

    stage "preflight"

    require_commands
    validate_environment
    validate_container_runtime
    resolve_source_files
    validate_source_database

    stage "workspace"

    initialize_workspace

    stage "image_preparation"

    prepare_images

    stage "postgres_initialization"

    create_drill_container
    wait_for_postgres
    assert_drill_target
    verify_postgres_version

    stage "restore"

    restore_backup

    stage "candidate_migrations"

    apply_candidate_migrations

    stage "runtime_security"

    verify_restored_security

    stage "restored_metadata"

    collect_restored_metadata

    stage "source_comparison"

    compare_source_database
    print_database_summary

    stage "cleanup"

    cleanup_resources ||
        die "Disposable restore resources could not be fully removed."

    stage "metrics"

    # A drill without a source comparison must not advance the
    # production restore drill freshness clock.

    if [[ "${SOURCE_COMPARISON}" == "PASS" ]]; then
        write_success_metrics
    else
        warn "Source comparison skipped; freshness metrics unchanged."
    fi

    FAILURE_STAGE="completed"
    STATUS="PASS"
}

main "$@"
