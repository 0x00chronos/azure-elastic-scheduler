#!/bin/sh
# 可将 vm.custom_data_file 改为 init.sh；要求镜像支持处理 shebang custom data。
# 不要放入口令、token 或私钥；初始化完成不等于业务 worker 已就绪。
set -eu
install -d -m 0755 /var/lib/azure-elastic-scheduler
date -u +%FT%TZ > /var/lib/azure-elastic-scheduler/bootstrap-ready
