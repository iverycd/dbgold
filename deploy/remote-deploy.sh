#!/usr/bin/env bash
# deploy.sh 上传后执行的远程阶段；也可 source 以隔离测试。
set -euo pipefail

error() { echo "错误: $*" >&2; return 1; }

# 只读取指定键，.env 是应用数据，不能交给 shell 执行。
env_file_value() {
  local path=$1 key=$2
  [[ -f "$path" ]] || return 0
  awk -v key="$key" '
    {
      sub(/^[[:space:]]*(export[[:space:]]+)?/, "")
      if ($0 !~ ("^" key "[[:space:]]*=")) next
      sub(/^[^=]*=[[:space:]]*/, "")
      quote = substr($0, 1, 1)
      if (quote == "\"" || quote == "\047") {
        end = index(substr($0, 2), quote)
        if (!end) exit 1
        value = substr($0, 2, end - 1)
      } else {
        sub(/[[:space:]]+#.*$/, "")
        sub(/[[:space:]]+$/, "")
        value = $0
      }
    }
    END {print value}
  ' "$path"
}

instance_env_value() {
  local deploy_dir=$1 key=$2 pid entry previous pids
  pids=$(instance_pids "$deploy_dir") || return 1
  while IFS= read -r pid; do
    [[ -n "$pid" ]] || continue
    if [[ "$key" == PORT && -r "/proc/$pid/cmdline" ]]; then
      previous=''
      while IFS= read -r -d '' entry; do
        case "$previous" in -port|--port) printf '%s\n' "$entry"; return 0 ;; esac
        case "$entry" in -port=*|--port=*) printf '%s\n' "${entry#*=}"; return 0 ;; esac
        previous=$entry
      done < "/proc/$pid/cmdline"
    fi
    [[ -r "/proc/$pid/environ" ]] || continue
    while IFS= read -r -d '' entry; do
      if [[ "$entry" == "$key="* && -n "${entry#*=}" ]]; then
        printf '%s\n' "${entry#*=}"
        return 0
      fi
    done < "/proc/$pid/environ"
  done <<< "$pids"
}

configured_value() {
  local deploy_dir=$1 key=$2 value
  value=$(instance_env_value "$deploy_dir" "$key") || return 1
  if [[ -n "$value" ]]; then
    printf '%s\n' "$value"
  else
    env_file_value "$deploy_dir/.env" "$key"
  fi
}

select_java() {
  local deploy_dir=$1 override=$2 java_bin
  if [[ -n "$override" ]]; then
    [[ "$override" == /* ]] || { error "Java 路径必须是绝对路径。"; return 1; }
    java_bin=$override
  else
    java_bin=$(configured_value "$deploy_dir" OSCAR_JAVA_BIN) || return 1
    [[ -z "$java_bin" || "$java_bin" == /* ]] || java_bin="$deploy_dir/$java_bin"
  fi
  if [[ -z "$java_bin" && -x "$deploy_dir/runtime/bin/java" ]]; then
    java_bin="$deploy_dir/runtime/bin/java"
  elif [[ -z "$java_bin" ]]; then
    java_bin="$(command -v java)" || { error "远程服务器未找到 Java；请安装 Java 或使用 -j 指定路径。"; return 1; }
  fi
  [[ -f "$java_bin" && -x "$java_bin" ]] || { error "远程 Java 不可执行: $java_bin"; return 1; }
  readlink -f -- "$java_bin"
}

valid_port() {
  [[ "$1" =~ ^[0-9]{1,5}$ ]] && (( 10#$1 >= $2 && 10#$1 <= 65535 ))
}

# 该目录仅存本次上传的源码；编译产物的摘要供激活前再次校验。
prepare_bridge() {
  local stage=$1 java_bin=$2 sources="$1/jdbcbridge/java" jdk_bin
  if [[ ! -f "$sources/build.sh" ]]; then
    [[ -s "$stage/lib/dbgold-oscar-bridge.jar" ]] || { error "缺少 Oscar bridge JAR 或源码。"; return 1; }
    return
  fi
  if [[ -f "$stage/bridge-built.sha256" ]]; then
    (cd -- "$stage" && sha256sum -c bridge-built.sha256)
    return
  fi
  [[ -s "$sources/src/com/dbgold/oscar/BridgeMain.java" ]] || { error "缺少 BridgeMain.java。"; return 1; }
  jdk_bin=${java_bin%/*}
  if [[ -x "$jdk_bin/javac" && -x "$jdk_bin/jar" ]]; then
    local PATH="$jdk_bin:$PATH"
  fi
  command -v javac >/dev/null && command -v jar >/dev/null || {
    error "编译 Oscar bridge 需要可用的远程 JDK（javac、jar，版本 9 或以上）。"; return 1;
  }
  echo "在远程暂存目录编译 Oscar bridge。"
  sh "$sources/build.sh" || return 1
  [[ -s "$sources/build/dbgold-oscar-bridge.jar" ]] || { error "Oscar bridge 编译产物为空。"; return 1; }
  mv -- "$sources/build/dbgold-oscar-bridge.jar" "$stage/lib/dbgold-oscar-bridge.jar" || return 1
  (cd -- "$stage" && sha256sum lib/dbgold-oscar-bridge.jar > bridge-built.sha256)
}

check_destinations() {
  local deploy_dir=$1 stage=$2 path file pid pids
  [[ -w "$deploy_dir" && -x "$deploy_dir" ]] || { error "部署目录不可写: $deploy_dir"; return 1; }
  for path in "$deploy_dir/lib" "$deploy_dir/backups"; do
    [[ ! -L "$path" && ( ! -e "$path" || ( -d "$path" && -w "$path" && -x "$path" ) ) ]] || {
      error "目标目录不可写或类型错误: $path"; return 1;
    }
  done
  path="$deploy_dir/dist"
  [[ ! -L "$path" && ( ! -e "$path" || ( -d "$path" && -r "$path" && -x "$path" ) ) ]] || {
    error "现有前端目录不可读或类型错误: $path"; return 1;
  }
  for file in dbgold lib/dbgold-oscar-bridge.jar lib/oscarJDBC8.jar lib/OSCAR-JDBC-NOTICE.md lib/OSCAR-JDBC-LICENSE; do
    [[ "$file" != lib/OSCAR-JDBC-LICENSE || -f "$stage/$file" ]] || continue
    path="$deploy_dir/$file"
    [[ ! -L "$path" && ( ! -e "$path" || ( -f "$path" && -r "$path" ) ) ]] || {
      error "现有程序文件不能备份或类型错误: $path"; return 1;
    }
  done
  for path in "$deploy_dir/dbgold.pid" "$deploy_dir/dbgold.out"; do
    [[ ! -L "$path" && ( ! -e "$path" || ( -f "$path" && -w "$path" ) ) ]] || {
      error "无法写入启动文件: $path"; return 1;
    }
  done
  [[ ! -e "$deploy_dir/dbgold.out" || -r "$deploy_dir/dbgold.out" ]] || {
    error "无法读取启动日志: $deploy_dir/dbgold.out"; return 1;
  }
  [[ ! -e "$deploy_dir/.env" || ( -f "$deploy_dir/.env" && -r "$deploy_dir/.env" ) ]] || {
    error "远程配置文件不可读: $deploy_dir/.env"; return 1;
  }
  pids=$(instance_pids "$deploy_dir") || return 1
  for pid in $pids; do
    if ! kill -0 "$pid" 2>/dev/null; then
      if pid_is_instance "$pid" "$deploy_dir"; then
        error "无权管理现有 dbgold，PID: $pid"; return 1
      else
        [[ $? == 1 ]] || return 1
      fi
    fi
  done
  return 0
}

preflight() {
  local stage=$1 java_override=$2 port=${3:-} proxy_port=${4:-} deploy_dir file tool
  deploy_dir="$(cd -- "$stage/.." && pwd -P)"
  [[ "$deploy_dir" != / && "$(basename -- "$stage")" == .deploy.* ]] || { error "无效的部署暂存目录。"; return 1; }
  [[ "$(uname -s)" == Linux && "$(uname -m)" == x86_64 ]] || { error "此脚本只支持 Linux/amd64 服务器。"; return 1; }
  for tool in sha256sum readlink pgrep nohup timeout flock awk cp mv mktemp; do
    command -v "$tool" >/dev/null 2>&1 || { error "远程服务器缺少工具: $tool"; return 1; }
  done
  if [[ -n "$proxy_port" ]]; then
    valid_port "$proxy_port" 1 || { error "无效的前端代理端口: $proxy_port"; return 1; }
    command -v curl >/dev/null && command -v cmp >/dev/null || { error "验证前端代理需要 curl 和 cmp。"; return 1; }
  fi
  for file in dbgold dist/index.html lib/oscarJDBC8.jar lib/OSCAR-JDBC-NOTICE.md SHA256SUMS; do
    [[ -s "$stage/$file" ]] || { error "部署产物缺失或为空: $file"; return 1; }
  done
  (cd -- "$stage" && sha256sum -c SHA256SUMS) || return 1
  chmod +x "$stage/dbgold" || return 1
  (cd -- "$stage" && ./dbgold help >/dev/null) || { error "新 dbgold 无法在目标机器执行。"; return 1; }
  check_destinations "$deploy_dir" "$stage" || return 1
  if [[ -z "$port" ]]; then
    port=$(configured_value "$deploy_dir" PORT) || return 1
  fi
  port=${port:-18089}
  valid_port "$port" 1024 || { error "远程服务端口无效: $port"; return 1; }
  SELECTED_PORT=$((10#$port))
  SELECTED_JAVA="$(select_java "$deploy_dir" "$java_override")" || return 1
  echo "远程服务端口: ${SELECTED_PORT}，Java: $SELECTED_JAVA"
  prepare_bridge "$stage" "$SELECTED_JAVA" || return 1
  timeout 15s "$SELECTED_JAVA" -cp "$stage/lib/dbgold-oscar-bridge.jar:$stage/lib/oscarJDBC8.jar" \
    com.dbgold.oscar.BridgeMain </dev/null || { error "远程 Java 无法加载本次部署的 Oscar bridge/JDBC。"; return 1; }
}

pid_is_instance() {
  local pid=$1 deploy_dir=$2 proc_dir="${3:-/proc}/$1" executable stat name probe
  [[ "$pid" =~ ^[1-9][0-9]*$ ]] || return 1
  if executable=$(readlink -- "$proc_dir/exe" 2>/dev/null); then
    # 兼容旧部署曾直接删除运行中二进制的情形。
    [[ "${executable% (deleted)}" == "$deploy_dir/dbgold" ]]
    return
  fi
  # Linux 会先释放僵尸进程的 exe。stat 的第二列 comm 用括号包围，可包含空格。
  if [[ -r "$proc_dir/stat" ]] && IFS= read -r stat < "$proc_dir/stat"; then
    case "${stat##*) }" in [ZXx]' '*) return 1 ;; esac
  fi
  if [[ -r "$proc_dir/comm" ]] && IFS= read -r name < "$proc_dir/comm" && [[ "$name" != dbgold ]]; then
    return 1
  fi
  if ! probe=$(LC_ALL=C kill -0 "$pid" 2>&1) && [[ "$probe" == *"No such process"* ]]; then
    return 1
  fi
  # 返回 2 表示进程仍可能使用本目录，调用方不得视作已退出。
  echo "无法核实运行中进程 PID $pid 的可执行文件，请检查 /proc 权限。" >&2
  return 2
}

instance_pids() {
  local deploy_dir=$1 proc_root=${2:-/proc} candidates pid recorded status
  candidates=$(pgrep -x dbgold) || {
    status=$?
    [[ "$status" == 1 ]] || { error "pgrep 无法枚举 dbgold 进程 (状态 $status)。"; return 1; }
  }
  if [[ -f "$deploy_dir/dbgold.pid" ]]; then
    recorded=$(< "$deploy_dir/dbgold.pid") || { error "无法读取 dbgold.pid。"; return 1; }
    if [[ "$recorded" =~ ^[1-9][0-9]*$ && $'\n'"$candidates"$'\n' != *$'\n'"$recorded"$'\n'* ]]; then
      candidates+=$'\n'"$recorded"
    fi
  fi
  while IFS= read -r pid; do
    [[ -n "$pid" ]] || continue
    if pid_is_instance "$pid" "$deploy_dir" "$proc_root"; then
      printf '%s\n' "$pid"
    else
      [[ $? == 1 ]] || return 1
    fi
  done <<< "$candidates"
  return 0
}

stop_instance() {
  local deploy_dir=$1 pid deadline pids remaining
  pids=$(instance_pids "$deploy_dir") || return 1
  if [[ -z "$pids" ]]; then
    echo "当前部署目录没有运行中的 dbgold。"
    return
  fi
  echo "停止当前实例: ${pids//$'\n'/ }"
  for pid in $pids; do
    if pid_is_instance "$pid" "$deploy_dir"; then
      if ! kill -TERM "$pid" && pid_is_instance "$pid" "$deploy_dir"; then
        error "无法停止旧进程: $pid"
        return 1
      fi
    fi
  done
  deadline=$((SECONDS + 20))
  while (( SECONDS < deadline )); do
    remaining=$(instance_pids "$deploy_dir") || return 1
    [[ -n "$remaining" ]] || return 0
    sleep 1
  done
  for pid in $pids; do
    if pid_is_instance "$pid" "$deploy_dir"; then
      echo "优雅退出超时，强制停止当前实例: $pid"
      if ! kill -KILL "$pid" && pid_is_instance "$pid" "$deploy_dir"; then
        error "无法强制停止旧进程: $pid"
        return 1
      fi
    fi
  done
  # 强杀完成前不得替换正在使用的产物。
  for _ in 1 2 3 4 5; do
    remaining=$(instance_pids "$deploy_dir") || return 1
    [[ -n "$remaining" ]] || return 0
    sleep 1
  done
  error "旧实例仍未退出，停止替换产物。"
}

pid_alive() { kill -0 "$1" 2>/dev/null; }

# 从新进程持有的 socket 确定监听地址，尊重 .env 的 LISTEN_HOST，
# 并避免同端口的其他服务被误当成新实例。第三个参数仅用于隔离测试。
instance_listen_host() {
  local pid=$1 port=$2 proc_root=${3:-/proc} fd socket inodes=" " port_hex
  local address state inode
  printf -v port_hex '%04X' "$port"
  for fd in "$proc_root/$pid/fd/"*; do
    socket="$(readlink -- "$fd" 2>/dev/null)" || continue
    if [[ "$socket" =~ ^socket:\[([0-9]+)\]$ ]]; then
      inodes+="${BASH_REMATCH[1]} "
    fi
  done
  [[ -r "$proc_root/$pid/net/tcp" ]] || return 1
  # /proc/net/tcp 的第 2、4、10 列分别是本地地址、TCP 状态和 socket inode。
  while read -r _ address _ state _ _ _ _ _ inode _; do
    if [[ "$state" == 0A && "${address#*:}" == "$port_hex" && "$inodes" == *" $inode "* ]]; then
      address=${address%:*}
      if [[ "$address" == 00000000 ]]; then
        echo 127.0.0.1
      else
        # Linux/amd64 的 /proc/net/tcp 使用小端 IPv4 十六进制。
        printf '%d.%d.%d.%d\n' "$((16#${address:6:2}))" "$((16#${address:4:2}))" \
          "$((16#${address:2:2}))" "$((16#${address:0:2}))"
      fi
      return 0
    fi
  done < "$proc_root/$pid/net/tcp"
  return 1
}

startup_log() {
  local path=$1 offset=$2
  tail -c "+$((offset + 1))" "$path" | tail -n 50 >&2 || true
}

verify_ready() {
  local deploy_dir=$1 pid=$2 port=$3 offset=${4:-0} deadline listen_host
  deadline=$((SECONDS + 180))
  while (( SECONDS < deadline )); do
    if ! pid_alive "$pid"; then
      error "新 dbgold 进程已退出 (PID: $pid)。" || true
      startup_log "$deploy_dir/dbgold.out" "$offset"
      return 1
    fi
    # 异步启动后，PID 可能尚在执行 nohup；等待它 exec 为本实例再探测。
    if pid_is_instance "$pid" "$deploy_dir" && listen_host="$(instance_listen_host "$pid" "$port")"; then
      if NO_PROXY='*' no_proxy='*' "$deploy_dir/dbgold" healthcheck --url "http://$listen_host:$port/api/health/ready" --timeout 1s >/dev/null 2>&1; then
        if pid_alive "$pid" && pid_is_instance "$pid" "$deploy_dir"; then
          echo "dbgold 已就绪，PID: $pid"
          return 0
        fi
      fi
    fi
    sleep 1
  done
  error "新 dbgold 在 180 秒内未就绪 (PID: $pid)。" || true
  startup_log "$deploy_dir/dbgold.out" "$offset"
  return 1
}

verify_proxy() {
  local stage=$1 deploy_dir=$2 port=$3 base="http://127.0.0.1:$3" code body
  code=$(curl --noproxy '*' -fsS --max-time 5 -o "$stage/proxy-index" -w '%{http_code}' "$base/") || return 1
  [[ "$code" == 200 ]] && cmp -s "$stage/proxy-index" "$deploy_dir/dist/index.html" || {
    error "代理端口 $port 返回的首页与本次发布的 dist/index.html 不一致。"; return 1;
  }
  code=$(curl --noproxy '*' -fsS --max-time 5 -o "$stage/proxy-ready" -w '%{http_code}' "$base/api/health/ready") || return 1
  body=$(tr -d '[:space:]' < "$stage/proxy-ready") || return 1
  [[ "$code" == 200 && "$body" == '{"status":"ok"}' ]] || {
    error "代理端口 $port 的 /api/health/ready 就绪检查失败。"; return 1;
  }
  echo "前端代理已验证: $base/"
}

backup_program() {
  local stage=$1 deploy_dir=$2 backup=$3 file
  mkdir -p -- "$backup/lib" || return 1
  for file in dbgold dist lib/dbgold-oscar-bridge.jar lib/oscarJDBC8.jar lib/OSCAR-JDBC-NOTICE.md lib/OSCAR-JDBC-LICENSE; do
    if [[ -e "$stage/$file" && -e "$deploy_dir/$file" ]]; then
      cp -a -- "$deploy_dir/$file" "$backup/$file" || return 1
    fi
  done
}

activate() (
  local stage=$1 java_override=$2 port=${3:-} proxy_port=${4:-} deploy_dir pid file pending backup offset=0
  deploy_dir="$(cd -- "$stage/.." && pwd -P)"
  # 对部署目录本身加锁，无需创建锁文件；子进程启动前关闭锁描述符。
  exec 9< "$deploy_dir" || return 1
  flock -n 9 || { error "部署目录正在更新，未取得独占锁: $deploy_dir"; return 1; }
  # 紧邻停机再次验证，防止暂存文件或运行环境在两个 SSH 阶段间变化。
  preflight "$stage" "$java_override" "$port" "$proxy_port" || return 1
  port=${SELECTED_PORT:-$port}
  mkdir -p -- "$deploy_dir/backups" || return 1
  pending=$(mktemp -d "$deploy_dir/backups/.incomplete-$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX") || return 1
  backup="$deploy_dir/backups/${pending##*/.incomplete-}"
  backup_program "$stage" "$deploy_dir" "$pending" || {
    error "程序备份失败，旧服务尚未停止。未完成的备份: $pending"; return 1;
  }
  mv -- "$pending" "$backup" || return 1
  echo "升级前程序备份: $backup"
  trap 'if (( $? != 0 )); then echo "部署失败。程序备份保存在 ${backup}，可用于手工恢复。" >&2; fi' EXIT
  stop_instance "$deploy_dir" || return 1
  mkdir -p "$deploy_dir/lib" || return 1
  # 所有网络传输已完成；按文件替换 lib，保留其他驱动和运行数据。
  for file in dbgold-oscar-bridge.jar oscarJDBC8.jar OSCAR-JDBC-NOTICE.md; do
    mv -f -- "$stage/lib/$file" "$deploy_dir/lib/$file" || return 1
  done
  if [[ -f "$stage/lib/OSCAR-JDBC-LICENSE" ]]; then
    mv -f -- "$stage/lib/OSCAR-JDBC-LICENSE" "$deploy_dir/lib/OSCAR-JDBC-LICENSE" || return 1
  fi
  if [[ -d "$deploy_dir/dist" ]]; then
    mv -- "$deploy_dir/dist" "$stage/previous-dist" || return 1
  fi
  mv -- "$stage/dist" "$deploy_dir/dist" || return 1
  mv -f -- "$stage/dbgold" "$deploy_dir/dbgold" || return 1
  cd -- "$deploy_dir" || return 1
  if [[ -f dbgold.out ]]; then
    offset=$(wc -c < dbgold.out) || return 1
  fi
  PORT="$port" STATIC_DIR="$deploy_dir/dist" OSCAR_JAVA_BIN="$SELECTED_JAVA" \
    OSCAR_BRIDGE_JAR="$deploy_dir/lib/dbgold-oscar-bridge.jar" \
    OSCAR_JDBC_JAR="$deploy_dir/lib/oscarJDBC8.jar" \
    nohup "$deploy_dir/dbgold" >> "$deploy_dir/dbgold.out" 2>&1 </dev/null 9<&- &
  pid=$!
  printf '%s\n' "$pid" > "$deploy_dir/dbgold.pid" || return 1
  verify_ready "$deploy_dir" "$pid" "$port" "$offset" || return 1
  if [[ -n "$proxy_port" ]]; then
    verify_proxy "$stage" "$deploy_dir" "$proxy_port" || {
      startup_log "$deploy_dir/dbgold.out" "$offset"; return 1;
    }
  fi
  return 0
)

main() {
  [[ $# -ge 3 && $# -le 5 ]] || { error "用法: remote-deploy.sh preflight|activate STAGE JAVA [PORT [PROXY_PORT]]"; return 1; }
  case "$1" in
    preflight) shift; preflight "$@" ;;
    activate) shift; activate "$@" ;;
    *) error "未知远程部署阶段: $1" ;;
  esac
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
