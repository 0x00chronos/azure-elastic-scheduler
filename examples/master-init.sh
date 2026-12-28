#!/bin/bash
# 示例：专用 generalized Linux 镜像已安装 Spark / JDK / curl，Spark 版本与 Worker 一致。
# cloud-init 作为 root 执行；调整 Spark 安装目录及服务用户以匹配镜像。
set -euo pipefail
SPARK_HOME=/opt/spark
SPARK_USER=azureuser
SPARK_DIR=/var/lib/azure-elastic-scheduler
# 使用 Azure 实际分配的私网 IPv4，而不是在 Linux 中强制配置静态地址。
IP=$(ip -4 route get 168.63.129.16 | awk '{for (i=1;i<NF;i++) if ($i=="src") {print $(i+1);exit}}')
test -n "$IP"
install -d -o "$SPARK_USER" -m 0750 "$SPARK_DIR/logs" "$SPARK_DIR/pids"
runuser -u "$SPARK_USER" -- env SPARK_HOME="$SPARK_HOME" SPARK_LOCAL_IP="$IP" SPARK_LOG_DIR="$SPARK_DIR/logs" SPARK_PID_DIR="$SPARK_DIR/pids" \
  "$SPARK_HOME/sbin/start-master.sh" --host "$IP" --port 7077 --webui-port 8080
