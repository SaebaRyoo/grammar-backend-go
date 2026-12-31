#!/usr/bin/env bash
# Run on the Mac. Only this script and the database archive travel over SSH.
set -euo pipefail
umask 077

die() { echo "错误：$*" >&2; exit 1; }
usage() {
  cat <<'HELP'
用法（在 grammar-backend 目录执行）
  ./scripts/db-sync.sh --check [用户@主机]     只读检查，不指定主机时仅检查本机
  ./scripts/db-sync.sh 用户@主机               本机全量导入服务器，需确认
  ./scripts/db-sync.sh --rollback 批次 用户@主机  切回指定批次保留的旧库，需确认
可选环境变量：SSH_KEY、SERVER_PORT、DEPLOY_PATH。也可直接使用 SSH 配置中的主机别名。
HELP
}

# A single query gives consistent counts, including guest activity. Seed tables
# and login tokens are intentionally absent from the business data summary.
counts_sql="SELECT
  (SELECT count(*) FROM app_users), (SELECT count(*) FROM admin_members),
  (SELECT count(*) FROM training_sessions), (SELECT count(*) FROM training_attempts),
  (SELECT count(*) FROM question_library), (SELECT count(*) FROM vocabulary_practices),
  (SELECT count(*) FROM billing_ledger), (SELECT count(*) FROM analytics_web_events),
  (SELECT count(*) FROM lesson_check_attempts), (SELECT count(*) FROM expression_practices),
  (SELECT count(*) FROM vocabulary_answers), (SELECT count(*) FROM question_library_uses),
  (SELECT count(*) FROM training_questions), (SELECT count(*) FROM featured_rules),
  (SELECT count(*) FROM billing_quotes), (SELECT count(*) FROM billing_runs),
  (SELECT count(*) FROM billing_usage), (SELECT count(*) FROM ai_jobs),
  (SELECT count(*) FROM billing_prices WHERE created_by IS NOT NULL),
  (SELECT count(*) FROM ai_jobs WHERE state IN ('queued','running'))"
psql_args=(-X -qAtw -F , -v ON_ERROR_STOP=1)

summary() {
  local -a n
  [[ $2 =~ ^([0-9]+,){19}[0-9]+$ ]] || die "$1 数据检查结果异常"
  IFS=, read -r -a n <<< "$2"
  echo "$1　用户 ${n[0]}（管理员 ${n[1]}）　训练 ${n[2]}　答题 ${n[3]}　题库 ${n[4]}　词汇练习 ${n[5]}　积分流水 ${n[6]}　访问事件 ${n[7]}　待处理 AI 任务 ${n[19]}"
  [[ ${n[19]} == 0 ]] || die "请等 $1 的 AI 任务结束后再试"
}

# Read only the five local settings. Never evaluate a dotenv file as shell code.
local_pg() (
  local line key val
  unset PGHOSTADDR PGSERVICE PGOPTIONS PGHOST PGUSER PGPASSWORD PGDATABASE
  export PGPORT=5432 PGCONNECT_TIMEOUT=8
  while IFS= read -r line || [[ -n $line ]]; do
    line=${line%$'\r'}
    [[ $line =~ ^[[:space:]]*(export[[:space:]]+)?POSTGRES_(HOST|PORT|USER|PASSWORD|DATABASE)[[:space:]]*=[[:space:]]*(.*)$ ]] || continue
    key=${BASH_REMATCH[2]}
    val=${BASH_REMATCH[3]}
    if [[ $val =~ ^\'([^\']*)\'[[:space:]]*(#.*)?$ || $val =~ ^\"([^\"]*)\"[[:space:]]*(#.*)?$ ]]; then
      val=${BASH_REMATCH[1]}
    else
      val=${val%%[[:space:]]#*}
      val=${val%"${val##*[![:space:]]}"}
    fi
    export "PG$key=$val"
  done < "$root/.env"
  case "${PGHOST:-}" in localhost|127.0.0.1|::1) ;; *) die "本机 .env 的 POSTGRES_HOST 必须指向本机" ;; esac
  [[ $PGPORT =~ ^[0-9]+$ && -n ${PGUSER:-} && -n ${PGPASSWORD:-} && ${PGDATABASE:-} =~ ^[a-zA-Z0-9_-]+$ ]] ||
    die "请检查本机 .env 中的 POSTGRES_* 配置"
  case "$1" in
    check)
      echo "本机源库 $PGHOST:$PGPORT/$PGDATABASE" >&2
      psql "${psql_args[@]}" -c "$counts_sql" ;;
    dump)
      pg_dump -w -Fc --exclude-table-data=public.auth_sessions -f "$2" ;;
  esac
)

# Server side. Use the existing Compose containers, including their credentials.
compose() { docker compose -f compose.production.yaml "$@"; }
pg() {
  compose exec -T postgres sh -ec '
    export PGUSER="$POSTGRES_USER" PGPASSWORD="$POSTGRES_PASSWORD"
    exec "$@"
  ' sh "$@"
}
query() { pg psql "${psql_args[@]}" -d "$1" -c "$2"; }
counts() { query "$1" "$counts_sql"; }

# The two renames must both succeed. An open client connection aborts the swap.
swap() {
  pg psql "${psql_args[@]}" -d postgres --single-transaction \
    -c "ALTER DATABASE \"$live\" RENAME TO \"$2\"" \
    -c "ALTER DATABASE \"$1\" RENAME TO \"$live\""
}

start_app() {
  local service
  for service in api cleanup; do
    compose up -d --no-deps --no-build --no-recreate --pull never --wait --wait-timeout 120 "$service" || return 1
  done
}

# On failure after stopping the app, inspect the actual database names in case
# SSH disconnected just as PostgreSQL committed the transaction.
recover() {
  local rc=$?
  trap - EXIT
  trap '' HUP INT TERM
  rm -f "$work/local.dump" || echo "请检查 $work/local.dump" >&2
  if [[ $stopped == yes ]]; then
    echo "切换未完成，正在恢复原有服务…" >&2
    local exists
    exists=$(query postgres "SELECT count(*) FROM pg_database WHERE datname='$old'") ||
      die "无法检查旧库 ${old}，请检查 PostgreSQL 和服务状态"
    if [[ $exists == 1 ]]; then
      created=no
      compose stop cleanup api && swap "$old" "$stage" ||
        die "自动回切失败，请保留 $old 和 $work/production.dump 并检查数据库连接"
    fi
    start_app || die "请检查原库和 api、cleanup 的启动日志"
    echo "已恢复原库和服务。" >&2
  fi
  if [[ $created == yes ]]; then
    pg dropdb --if-exists "$stage" || echo "请检查临时库 $stage" >&2
  fi
  exit "$rc"
}

server() {
  mode=$1
  local rollback=$2 current incoming cid service port
  [[ -f .env && -f compose.production.yaml ]] || die "请检查服务器部署目录 $PWD"
  command -v flock >/dev/null || die "服务器需要 flock"
  live=$(pg printenv POSTGRES_DB)
  port=$(pg printenv PGPORT)
  [[ $live =~ ^[a-z_][a-z0-9_]{0,27}$ && $live != postgres && $live != template[01] ]] || die "生产库名称无效"
  for service in api cleanup; do
    cid=$(compose ps -q "$service")
    [[ -n $cid ]] || die "请先确认 $service 正在运行"
    docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$cid" |
      awk -v db="$live" -v port="$port" '
        $0=="POSTGRES_HOST=postgres" {h=1}
        $0=="POSTGRES_PORT=" port {p=1}
        $0=="POSTGRES_DATABASE=" db {d=1}
        END {exit !(h && p && d)}' || die "$service 与 postgres 容器的数据库配置不一致"
  done
  [[ $(query postgres "SELECT rolcreatedb OR rolsuper FROM pg_roles WHERE rolname=current_user") == t ]] ||
    die "服务器 PostgreSQL 用户缺少建库权限"
  if [[ $rollback != none ]]; then
    [[ $rollback =~ ^[0-9]{14}_[0-9]+$ ]] || die "无效的回滚批次"
    stage=${live}_old_$rollback
    incoming=$(counts "$stage")
  else
    incoming=none
  fi
  current=$(counts "$live")
  if [[ $mode == check ]]; then
    echo "$live|$current|$incoming"
    return
  fi

  local batch=$3 expected=$4 source=$5 checksum=$6
  [[ $mode == apply && $batch =~ ^[0-9]{14}_[0-9]+$ ]] || die "无效的迁移批次"
  work="$HOME/grammar-backups/$batch"
  old=${live}_old_$batch
  stopped=no
  created=no
  trap recover EXIT
  trap 'exit 1' HUP INT TERM
  mkdir -p "$HOME/grammar-backups"
  exec 9>"$HOME/grammar-backups/.lock"
  flock -n 9 || die "服务器正在执行其他数据库迁移"
  [[ $live,$current == "$expected" ]] || die "线上数据库或记录数已变化，请重新检查"
  [[ $(query postgres "SELECT count(*) FROM pg_database WHERE datname='$old'") == 0 ]] ||
    die "备份库 $old 已存在"
  if [[ $rollback == none ]]; then
    stage=${live}_import_$batch
    [[ $checksum =~ ^[a-f0-9]{64}$ ]] || die "校验码格式错误"
    local actual
    actual=$(sha256sum < "$work/local.dump")
    [[ ${actual%% *} == "$checksum" ]] || die "上传文件校验失败"
    echo "正在恢复至临时库 ${stage}，线上服务继续运行…"
    pg createdb --template=template0 --encoding=UTF8 "$stage"
    created=yes
    pg pg_restore --single-transaction --no-owner --no-privileges --no-tablespaces \
      -d "$stage" < "$work/local.dump"
    rm -f "$work/local.dump"
    [[ $(counts "$stage") == "$source" && $(query "$stage" 'SELECT count(*) FROM auth_sessions') == 0 ]] ||
      die "恢复后的数据与本机不符，请暂停本地写入后重试"
    compose run --rm --no-deps -T -e POSTGRES_HOST=postgres -e "POSTGRES_PORT=$port" \
      -e "POSTGRES_DATABASE=$stage" migrate
  else
    [[ $incoming == "$source" ]] || die "回滚库记录数已变化"
    mkdir "$work"
  fi

  local versions="SELECT string_agg(name, ',' ORDER BY name) FROM grammar_schema_migrations"
  local ledger checked
  ledger=$(query "$live" "$versions")
  [[ -n $ledger && $(query "$stage" "$versions") == "$ledger" ]] || die "两库 SQL 版本不一致，请先核对后端版本"
  checked=$(counts "$stage")
  summary "待切换库 $stage" "$checked"

  echo "即将暂停 api 和 cleanup，备份线上库…"
  stopped=yes
  compose stop cleanup api
  [[ $(counts "$live") == "$current" ]] || die "确认后线上记录数已变化，本次取消切换"
  pg pg_dump -w -Fc -d "$live" > "$work/production.dump.partial"
  pg pg_restore -f /dev/null < "$work/production.dump.partial"
  mv "$work/production.dump.partial" "$work/production.dump"
  echo "线上备份 $work/production.dump"
  swap "$stage" "$old"
  created=no  # A failed health check may leave new writes. Preserve both DBs.
  start_app
  stopped=no
  trap - EXIT HUP INT TERM
  echo "切换成功，已保留原库 ${old}。"
}

remote() {
  ssh "${ssh_args[@]}" "$target" "cd '$deploy' && bash -s -- --server $*" < "$script"
}

cleanup() {
  if [[ $upload == yes ]]; then
    ssh "${ssh_args[@]}" "$target" "cd && rm -f grammar-backups/$batch/local.dump" </dev/null ||
      echo "请检查服务器 ~/grammar-backups/$batch/local.dump 是否已清理" >&2
  fi
  if [[ -n $temp ]]; then
    rm -f "$temp/local.dump"
    rmdir "$temp"
  fi
}

client() {
  root=$(cd "$(dirname "$0")/.." && pwd)
  script="$root/scripts/db-sync.sh"
  local mode=apply rollback=none incoming=none state current live confirm answer checksum=none
  case ${1:-} in
    -h|--help) usage; exit 0 ;;
    --check) mode=check; shift ;;
    --rollback)
      rollback=${2:-}
      [[ $rollback =~ ^[0-9]{14}_[0-9]+$ ]] || die "请指定有效的回滚批次"
      shift 2 ;;
  esac
  if (( $# > 1 )) || [[ $# == 0 && $mode != check ]]; then usage >&2; exit 2; fi
  if [[ $rollback == none ]]; then
    [[ -f "$root/.env" ]] || die "缺少本机 $root/.env"
    for cmd in psql pg_dump pg_restore shasum; do
      command -v "$cmd" >/dev/null || die "请先安装 $cmd"
    done
    incoming=$(local_pg check)
    summary 本机 "$incoming"
  fi
  if (( $# == 0 )); then return; fi

  target=$1
  deploy=${DEPLOY_PATH:-/home/deploy/apps/grammar-backend}
  [[ $target =~ ^[a-zA-Z0-9_][a-zA-Z0-9_.@-]*$ && $deploy =~ ^/[a-zA-Z0-9_./-]+$ ]] || die "SSH 目标或部署目录不合法"
  ssh_args=(-T -o ConnectTimeout=15 -o ServerAliveInterval=15 -o ServerAliveCountMax=4)
  if [[ -n ${SERVER_PORT:-} ]]; then ssh_args+=(-p "$SERVER_PORT"); fi
  if [[ -n ${SSH_KEY:-} ]]; then ssh_args+=(-i "$SSH_KEY" -o IdentitiesOnly=yes); fi
  echo "检查服务器 ${target}　$deploy"
  state=$(remote check "$rollback")
  [[ $state != *$'\n'* ]] || die "服务器检查返回了额外输出"
  IFS='|' read -r live current previous <<< "$state"
  [[ $live =~ ^[a-z_][a-z0-9_]{0,27}$ ]] || die "无法确认目标库"
  summary "线上 $live" "$current"
  if [[ $mode == check ]]; then return; fi
  if [[ $rollback != none ]]; then
    incoming=$previous
    summary "回滚批次 $rollback" "$incoming"
    confirm=ROLLBACK
  else
    [[ $incoming =~ [1-9] ]] || die "本机无业务数据，已停止"
    confirm=MIGRATE
    if [[ $current =~ [1-9] ]]; then confirm=REPLACE; fi
  fi

  echo "即将整库替换 $target 上的 ${live}，不合并线上记录。将备份原库，切换期间 API 短暂停服。"
  read -r -p "输入 $confirm 继续，其他输入取消 > " answer || die "未确认，已取消"
  [[ $answer == "$confirm" ]] || die "已取消，未写入服务器"
  batch="$(date -u +%Y%m%d%H%M%S)_$RANDOM"
  temp=
  upload=no
  trap cleanup EXIT
  if [[ $rollback == none ]]; then
    temp=$(mktemp -d)
    echo "正在导出本机数据库（不含登录会话）…"
    local_pg dump "$temp/local.dump"
    pg_restore --list "$temp/local.dump" >/dev/null
    checksum=$(shasum -a 256 "$temp/local.dump" | awk '{print $1}')
    [[ $checksum =~ ^[a-f0-9]{64}$ ]] || die "无法计算校验码"
    echo "正在通过 SSH 上传，批次 ${batch}…"
    upload=yes
    ssh "${ssh_args[@]}" "$target" \
      "cd && umask 077 && mkdir -p grammar-backups && mkdir grammar-backups/$batch && cat > grammar-backups/$batch/local.dump" \
      < "$temp/local.dump"
  fi
  remote apply "$rollback" "$batch" "$live,$current" "$incoming" "$checksum"
  upload=no
  echo "如需回切，请执行 ./scripts/db-sync.sh --rollback $batch $target"
}

# bash -s reads the program on stdin. Do not let Compose consume its contents.
if [[ ${1:-} == --server ]]; then
  shift
  server "$@" </dev/null
else
  client "$@"
fi
