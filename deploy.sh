#!/usr/bin/env bash
# 从当前工作区构建前后端，上传到 Linux/amd64 服务器并更新指定实例。
set -euo pipefail

ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
host=s208
remote_user=root
deploy_dir=/opt/dbgold
ssh_port=
password=
service_port=
remote_java=
check_only=0
work_dir=
remote_stage=

usage() {
  cat <<'EOF'
用法：./deploy.sh [--check] [-h 主机] [-u 账号] [-P SSH端口] [-p 密码]
                 [-d 部署目录] [-r 后端端口] [-j 远程Java绝对路径]

  默认通过 SSH 互信部署到 root@s208 的 /opt/dbgold。
  --check  构建、上传并预检，完成后清理暂存文件，旧服务持续运行。
  -r       指定后端端口；默认沿用目标实例的端口。
  -p       兼容密码登录，需要 sshpass。SSH 互信时省略此项。
  --help   显示帮助。
EOF
}

fail() { echo "错误: $*" >&2; exit 1; }

while (($#)); do
  case "$1" in
    --help) usage; exit 0 ;;
    --check) check_only=1; shift; continue ;;
    -h|-u|-P|-p|-d|-r|-j)
      [[ $# -ge 2 && -n "$2" ]] || fail "$1 需要参数。"
      case "$1" in
        -h) host=$2 ;;
        -u) remote_user=$2 ;;
        -P) ssh_port=$2 ;;
        -p) password=$2 ;;
        -d) deploy_dir=$2 ;;
        -r) service_port=$2 ;;
        -j) remote_java=$2 ;;
      esac
      shift 2 ;;
    *) usage >&2; fail "未知参数: $1" ;;
  esac
done

[[ "$host" =~ ^[[:alnum:]][[:alnum:].:_-]*$ ]] || fail "无效的 SSH 主机名。"
[[ "$remote_user" =~ ^[[:alnum:]_][[:alnum:]_.-]*$ ]] || fail "无效的 SSH 账号。"
[[ "$deploy_dir" == /* && "$deploy_dir" != / && "$deploy_dir" != *$'\n'* ]] || fail "部署目录必须是非根目录的绝对路径。"
[[ -z "$remote_java" || "$remote_java" == /* ]] || fail "远程 Java 必须是绝对路径。"
for port in "$ssh_port" "$service_port"; do
  [[ -z "$port" ]] && continue
  [[ "$port" =~ ^[0-9]{1,5}$ ]] && ((10#$port >= 1 && 10#$port <= 65535)) || fail "无效的端口: $port"
done
if [[ -n "$service_port" ]]; then
  service_port=$((10#$service_port))
  ((service_port >= 1024)) || fail "后端端口必须在 1024–65535 范围内。"
fi
proxy_port=
if [[ "$host" == s208 ]]; then proxy_port=81; fi

GO_BIN=${GO_BIN:-$(command -v go || true)}
GO_BIN=${GO_BIN:-$HOME/sdk/go1.27.4/bin/go}
command -v "$GO_BIN" >/dev/null || fail "需要 Go 1.27.4，可通过 GO_BIN 指定路径。"
for tool in npm ssh tar shasum; do
  command -v "$tool" >/dev/null || fail "未找到本机工具: $tool"
done
ssh_cmd=(ssh -o StrictHostKeyChecking=yes -o ConnectTimeout=10)
if [[ -n "$ssh_port" ]]; then ssh_cmd+=(-p "$((10#$ssh_port))"); fi
if [[ -n "$password" ]]; then
  command -v sshpass >/dev/null || fail "使用 -p 需要本机安装 sshpass。"
  ssh_cmd=(sshpass -e "${ssh_cmd[@]}")
else
  ssh_cmd+=(-o BatchMode=yes)
fi

# SSH 会把命令参数重新拼接；逐个单引号转义，保留远程路径及空参数。
remote_run() {
  local arg command_text='' quote="'"
  for arg in "$@"; do
    command_text+="'"
    while [[ "$arg" == *"$quote"* ]]; do
      command_text+="${arg%%"$quote"*}'\\''"
      arg=${arg#*"$quote"}
    done
    command_text+="$arg' "
  done
  SSHPASS="$password" "${ssh_cmd[@]}" "$remote_user@$host" "$command_text"
}

cleanup() {
  local status=$?
  trap - EXIT
  if [[ -n "$remote_stage" ]]; then
    remote_run rm -rf -- "$remote_stage" || { echo "未能清理远程暂存目录: $remote_stage" >&2; status=1; }
  fi
  if [[ -n "$work_dir" ]]; then rm -rf -- "$work_dir"; fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

cd -- "$ROOT"
bridge_source=jdbcbridge/java
for file in frontend/package-lock.json "$bridge_source/build.sh" "$bridge_source/src/com/dbgold/oscar/BridgeMain.java" \
            third_party/oscar/oscarJDBC8.jar third_party/oscar/README.md deploy/remote-deploy.sh; do
  [[ -s "$file" ]] || fail "缺少构建文件: $file"
done
work_dir=$(mktemp -d)
bundle="$work_dir/bundle"
mkdir -p "$bundle/lib" "$work_dir/frontend"
export COPYFILE_DISABLE=1

echo "==> 构建 Linux/amd64 后端"
version=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
commit=$(git rev-parse --short HEAD 2>/dev/null || echo unknown)
build_time=$(date -u +%Y-%m-%dT%H:%M:%SZ)
pkg=dbgold/api/handler
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 "$GO_BIN" build -trimpath \
  -ldflags "-s -w -X $pkg.Version=$version -X $pkg.GitCommit=$commit -X $pkg.BuildTime=$build_time" -o "$bundle/dbgold" .
[[ -s "$bundle/dbgold" ]] || fail "后端构建产物为空。"

echo "==> 安装锁定的前端依赖并构建"
tar -C frontend --exclude=node_modules --exclude=dist --exclude=.DS_Store -cf - . | tar -xf - -C "$work_dir/frontend"
(
  cd -- "$work_dir/frontend"
  npm ci --prefer-offline --no-audit --no-fund
  npm run build
)
[[ -s "$work_dir/frontend/dist/index.html" ]] || fail "前端构建缺少 dist/index.html。"
mv "$work_dir/frontend/dist" "$bundle/dist"

echo "==> 准备 Oscar 桥接程序与 JDBC 驱动"
if javac --version >/dev/null 2>&1 && jar --version >/dev/null 2>&1; then
  java_dir="$work_dir/java"
else
  echo "本机缺少可用的 JDK，将在目标机器的暂存目录中编译 Oscar bridge。"
  java_dir="$bundle/$bridge_source"
fi
mkdir -p "$java_dir"
cp "$bridge_source/build.sh" "$java_dir/"
cp -R "$bridge_source/src" "$java_dir/"
if [[ "$java_dir" == "$work_dir/java" ]]; then
  sh "$java_dir/build.sh"
  [[ -s "$java_dir/build/dbgold-oscar-bridge.jar" ]] || fail "Oscar bridge 构建产物为空。"
  mv "$java_dir/build/dbgold-oscar-bridge.jar" "$bundle/lib/"
fi
cp third_party/oscar/oscarJDBC8.jar "$bundle/lib/"
cp third_party/oscar/README.md "$bundle/lib/OSCAR-JDBC-NOTICE.md"
if [[ -f third_party/oscar/LICENSE ]]; then cp third_party/oscar/LICENSE "$bundle/lib/OSCAR-JDBC-LICENSE"; fi
cp deploy/remote-deploy.sh "$bundle/"
(
  cd -- "$bundle"
  chmod 0700 .
  find . -name .DS_Store -type f -delete
  # dist 也由目标 Nginx 读取，部署权限应独立于构建账号的 umask。
  find dist lib -type d -exec chmod 0755 {} +
  find dist lib -type f -exec chmod 0644 {} +
  chmod 0755 dbgold
  find . -type f -print0 | xargs -0 shasum -a 256 > "$work_dir/SHA256SUMS"
  mv "$work_dir/SHA256SUMS" .
  tar -czf "$work_dir/bundle.tar.gz" .
)

echo "==> 上传到 $remote_user@$host 的暂存目录"
stage=$(remote_run bash -c 'set -eu; cd -- "$1"; test "$(pwd -P)" != /; mktemp -d "$(pwd -P)/.deploy.XXXXXX"' bash "$deploy_dir")
[[ "$stage" =~ ^/.*/\.deploy\.[[:alnum:]]{6}$ && "$stage" != *$'\n'* ]] || fail "无效的远程暂存目录。"
remote_stage=$stage
remote_run bash -c 'cat > "$1/bundle.tar.gz"' bash "$remote_stage" < "$work_dir/bundle.tar.gz"
remote_run tar --no-same-owner --same-permissions -xzf "$remote_stage/bundle.tar.gz" -C "$remote_stage"

echo "==> 校验部署包和目标运行环境"
remote_args=("$remote_stage" "$remote_java" "$service_port" "$proxy_port")
remote_run bash "$remote_stage/remote-deploy.sh" preflight "${remote_args[@]}"
if ((check_only)); then
  echo "预检通过，旧服务持续运行。"
  exit 0
fi
echo "==> 停止目标实例、更新产物并验证新服务"
remote_run bash "$remote_stage/remote-deploy.sh" activate "${remote_args[@]}"
echo "✅ 部署完成  $remote_user@$host  $deploy_dir"
