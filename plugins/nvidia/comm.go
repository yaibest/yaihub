// SPDX-License-Identifier: Apache-2.0

//go:build cgo

package main

// 多机测试用 Open MPI 经 ssh 启动 nccl-tests，镜像里要有 mpirun、sshd、ssh 和用 MPI=1 编译的 all_reduce_perf。
// 各节点的环境变量可能不同（例如网卡名），所以每个容器先存下自己的，由 ssh 启动的进程再读回来。
const commWorker = `set -e
umask 077
export -p > /tmp/yaihub-env
mkdir -p /run/sshd
exec "$(command -v sshd)" -D -e -p "$YAIHUB_COMM_PORT" -h /yaihub/comm/key \
  -o ListenAddress="$YAIHUB_COMM_ADDRESS" -o AuthorizedKeysFile=/yaihub/comm/authorized_keys -o StrictModes=no \
  -o PasswordAuthentication=no -o PermitRootLogin=prohibit-password -o PidFile=/tmp/yaihub-sshd.pid \
  -o "SetEnv=PATH=$PATH LD_LIBRARY_PATH=$LD_LIBRARY_PATH"`

const commLaunch = `set -e
umask 077
export -p > /tmp/yaihub-env
D=/yaihub/comm
cat > /tmp/yaihub-ssh <<EOF
Host *
  Port $YAIHUB_COMM_PORT
  User root
  IdentityFile $D/key
  UserKnownHostsFile $D/known_hosts
  StrictHostKeyChecking yes
  BatchMode yes
  ConnectTimeout 5
EOF
workers=$(sed 1d $D/hosts)
stop() { for h in $workers; do ssh -F /tmp/yaihub-ssh "$h" 'kill $(cat /tmp/yaihub-sshd.pid)' || true; done; }
trap stop EXIT
for h in $workers; do
  n=0
  until ssh -F /tmp/yaihub-ssh "$h" true; do
    n=$((n+1)); [ $n -lt 60 ] || { echo "连不上节点 $h 的测试容器"; exit 1; }
    sleep 1
  done
done
list=""; nets=""
for h in $(cat $D/hosts); do
  list="$list,$h:$YAIHUB_COMM_DEVICES"; nets="$nets,$h/32"
done
# 只让 MPI 走数据面地址：各节点的 docker0 地址相同，默认会选错。
mpirun --allow-run-as-root --host "${list#,}" --map-by "ppr:$YAIHUB_COMM_DEVICES:node" \
  --mca plm_rsh_args "-F /tmp/yaihub-ssh" --mca btl self,tcp --mca btl_tcp_if_include "${nets#,}" \
  sh -c '. /tmp/yaihub-env; exec all_reduce_perf -b 1G -e 1G -g 1'`
