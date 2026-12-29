#!/bin/sh
# Master 或 Worker 的 vm.init_script_file: conf/init/vm-bootstrap.sh（或 vm.custom_data_file）；要求镜像支持处理 shebang custom data。
# 不要放入口令、token 或私钥；初始化完成不等于业务 worker 已就绪。
set -eu
install -d -m 0755 /var/lib/azure-elastic-scheduler
date -u +%FT%TZ > /var/lib/azure-elastic-scheduler/bootstrap-ready
