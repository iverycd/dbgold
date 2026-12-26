#!/usr/bin/env bash
# Run only on a local Docker daemon. Each invocation gets private databases.
set -euo pipefail
cd "$(dirname "$0")/../../.."
work=$(mktemp -d "${TMPDIR:-/tmp}/dbgold-matrix.XXXXXXXX")
cleanup() {
    local file
    for file in "$work"/*.cid; do
        [[ -f "$file" ]] || continue
        if [[ -s "$file" ]]; then
            if ! docker rm -fv "$(cat "$file")" >/dev/null; then
                echo "Check test container ID in $file" >&2
                continue
            fi
        fi
        rm "$file"
    done
    rmdir "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

start() {
    local name=$1 port=$2
    shift 2
    docker run --pull=never --detach --cidfile "$work/$name.cid" \
        --publish "127.0.0.1::$port" "$@" >/dev/null
}
container() { cat "$work/$1.cid"; }
port() { docker port "$(container "$1")" "$2/tcp" | cut -d: -f2; }
ready() {
    case "$1" in
        mysql|file) docker exec "$(container "$1")" mysqladmin --protocol=tcp -h127.0.0.1 -uroot -prootpass ping >/dev/null 2>&1 ;;
        postgres) docker exec "$(container postgres)" pg_isready -h127.0.0.1 -U postgres -d cdc_target >/dev/null 2>&1 ;;
        *) [[ $(docker inspect --format '{{.State.Health.Status}}' "$(container "$1")") == healthy ]] ;;
    esac
}
secret() { printf 'DbG_8%s' "$(openssl rand -hex 8)"; }

mysql_args=(-e MYSQL_ROOT_PASSWORD=rootpass -e MYSQL_DATABASE=cdc_source
    -v "$PWD/datamigrate/cdc/testdata/mysql-init.sql:/docker-entrypoint-initdb.d/01-cdc.sql:ro"
    mysql:8.4 --log-bin=mysql-bin --binlog-format=ROW --binlog-row-image=FULL --binlog-expire-logs-seconds=604800)
start mysql 3306 "${mysql_args[@]}" --server-id=101 --gtid-mode=ON --enforce-gtid-consistency=ON
start file 3306 "${mysql_args[@]}" --server-id=102 --gtid-mode=OFF
start postgres 5432 -e POSTGRES_PASSWORD=postgrespass -e POSTGRES_DB=cdc_target postgres:16.6
dm_password=$(secret)
start dameng 5236 -e SYSDBA_PWD="$dm_password" -e SYSAUDITOR_PWD="$(secret)" -e CDC_PWD="$(secret)" \
    -e COMPATIBLE_MODE=4 -e BUFFER=256 dameng/dm8:20260930-arm64
CDC_GAUSSDB_PASSWORD=$(secret)
start gaussdb 5432 --shm-size=1g --memory=10g -e DB_PASSWORD="$CDC_GAUSSDB_PASSWORD" \
    -e CDC_PASSWORD="$CDC_GAUSSDB_PASSWORD" -e MAX_CONNECTIONS=128 -e GAUSS_MAX_PROCESS_MEMORY=8GB \
    -e GAUSS_FORCE_LOW_MEMORY=true gaussdb/gaussdb:505.2.1-spc0800-arm64

deadline=$((SECONDS+180))
for db in mysql file postgres dameng gaussdb; do
    until ready "$db"; do
        if (( SECONDS >= deadline )) || [[ $(docker inspect --format '{{.State.Running}}' "$(container "$db")") != true ]]; then
            echo "Fixture $db did not start" >&2
            exit 1
        fi
        sleep 1
    done
done
CDC_MYSQL_PORT=$(port mysql 3306)
CDC_MYSQL_FILE_PORT=$(port file 3306)
CDC_POSTGRES_PORT=$(port postgres 5432)
CDC_GAUSSDB_PORT=$(port gaussdb 5432)
export CDC_MYSQL_PORT CDC_MYSQL_FILE_PORT CDC_POSTGRES_PORT CDC_GAUSSDB_PORT CDC_GAUSSDB_PASSWORD
export CDC_DAMENG_DSN="dm://SYSDBA:$dm_password@127.0.0.1:$(port dameng 5236)"
export CDC_MYSQL_DSN="root:rootpass@tcp(127.0.0.1:$CDC_MYSQL_PORT)/?parseTime=true"
export DBGOLD_CDC_MYSQL_DSN="$CDC_MYSQL_DSN" DBGOLD_CDC_DM_DSN="$CDC_DAMENG_DSN"
export CDC_INTEGRATION=1 CDC_DAMENG_INTEGRATION=1 CDC_GAUSSDB_INTEGRATION=1 CDC_MATRIX_INTEGRATION=1
unset DBGOLD_CDC_PG_PREPARE DBGOLD_CDC_DM_PREPARE DBGOLD_CDC_PG_BATCH DBGOLD_CDC_MAX_TRANSACTION_BYTES
unset DBGOLD_MYSQLPG_SPATIAL_SOURCE_DSN DBGOLD_MYSQLPG_SPATIAL_TARGET_DSN

go test -p 1 -tags=integration ./datamigrate/cdc -count=1 -timeout=8m -v \
    -run '^Test(CDC|BootstrapCheckpoint|FullRowConflictPauseAndReplay|PostgresWire.*|PostgresCDCFKAndSequence|Dameng.*|ManagedCommitFault|PGSequenceScope|TargetValueGuards|UpsertCascadeScope|SourceGuardsMatrix)Integration$'
go test -p 1 -tags=integration ./api/handler -count=1 -timeout=14m -v \
    -run '^Test(IncrementalBootstrapJournal|IncrementalCutoverContentWaiver|ManagedCDCFullCopyAndSameSecondRecovery|IncrementalDameng.*|CDCStoreRecovery|CDCTransactionLimit|CDCReconnect|CDCMatrix)Integration$'
if [[ ${CDC_PERF_INTEGRATION:-0} == 1 ]]; then
    go test -p 1 -tags=integration ./api/handler -count=1 -timeout=10m -v -run '^TestCDCMixedLoadIntegration$'
fi
if [[ ${CDC_RACE_INTEGRATION:-0} == 1 ]]; then
    go test -race -p 1 -tags=integration ./api/handler -count=1 -timeout=14m -v -run '^TestCDCMatrixIntegration$'
fi
