#!/bin/bash
# Go 在实际创建 Worker 之前根据 Master 的已核实私网地址替换两个字面占位符。
# 仅示例：数据盘格式化、挂载、Spark 参数和持久化数据需根据实际镜像/业务配置。
set -euo pipefail
SPARK_HOME=/opt/spark
SPARK_USER=azureuser
SPARK_DIR=/var/lib/azure-elastic-scheduler
MASTER_IP='{{MASTER_IP}}'
MASTER_URL='{{MASTER_URL}}'
# 选择走 Master 私网路由的源 IPv4，避免误用其他虚拟网卡地址。
IP=$(ip -4 route get "$MASTER_IP" | awk '{for (i=1;i<NF;i++) if ($i=="src") {print $(i+1);exit}}')
test -n "$IP"
install -d -o "$SPARK_USER" -m 0750 "$SPARK_DIR/logs" "$SPARK_DIR/pids" "$SPARK_DIR/work"
runuser -u "$SPARK_USER" -- env SPARK_HOME="$SPARK_HOME" SPARK_LOCAL_IP="$IP" SPARK_LOG_DIR="$SPARK_DIR/logs" SPARK_PID_DIR="$SPARK_DIR/pids" SPARK_WORKER_DIR="$SPARK_DIR/work" \
  "$SPARK_HOME/sbin/start-worker.sh" "$MASTER_URL" --host "$IP"
