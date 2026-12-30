# 手动 Spark 集群基础设施生命周期设计（v2）

## 范围

一份 v2 YAML 定义共同 Azure/auth/子网和两个角色的 VM 配置。控制端负责基础设施手动创建、查询和销毁；业务方通过私网自行提交任意多个 Spark 作业、确认完成和备份。没有作业调度、自动 drain、自动回收或默认公网访问。原 v1 CLI 已移除，底层 Provider 与安全机制继续复用，已有 v1 资源不是自动接管对象。

## 角色与状态

- `<name>-master`：固定 1 台 Slot 001，可指定静态私网 IPv4。`<name>-workers`：N 台动态地址，Slot 001..N。
- 每个角色的 `Config` 由 `pkg/config.Cluster` 编译为原生 v1 Provider 输入，VM 名称与 pool 自动生成。所有资源受原有 aes-managed-by/aes-pool/aes-slot/aes-operation 标签验证；v2 额外带 `aes-cluster` 与 `aes-role`。实际 VMID、资产 immutable ID 和附属关系必须相符，标签不是权限边界。
- create 离线 validate/plan 验证两个角色及本地材料，包括 Worker 模板最大长度；实际执行在线读两个角色清单预检，拒绝隐式缩容和 Worker-only 残留；然后按 Master、Worker 的顺序使用已有 `ScaleProvider.PlanScale/ExecuteScale` 创建缺失槽位。Master 归属与 NIC 私网 IP 核验后，以实际 IP/URL 做字面替换；重新读取 Worker 计划且验证清单不漂移。不会更新既有 VM 或启动被停止的 VM。Worker 变更按有界批次并行（默认 5，CLI --parallelism 1–20），Master 保持串行屏障；运行时安装、配置同步及 Spark 启动也按阶段等待 Master 与 Worker 批次。
- ARM 成功只证明基础设施创建成功，Spark 进程与注册由用户以 cloud-init/SSH/Master UI 检查；镜像需预装一致的 Spark 依赖，或通过初始化脚本安装。支持自定义 ARM 镜像 ID 或无需购买计划的 Linux 平台镜像引用；latest 每台新 VM 在线解析并验证具体版本。地址、认证与私网通信不代表 Spark 集群已就绪。多任务期间不执行基础设施销毁。
- 固定 IP 属于 NIC；读取目标子网及 Virtual Network IP availability，检查范围/平台保留与已用状态；Azure NIC create 是最终分配权威，查询不能锁住 IP。若地址变化、不存在或不可用，失败而不是换地址。

## 删除与故障恢复

`destroy --dry-run` / `--plan-out` 生成两个确定目标 0 的 `ScalePlan`，合成带顶层摘要的集群清单，JSON 严格解析、摘要校验并按所选云、订阅、RG、集群、角色比对。真实 apply 必须通过用户显式确认、排空备份承诺、外部单写者及准确摘要。先复查两个角色，再按 Workers → Master 执行。Worker 按高编号选择并发批次，每个目标仍独立核验；批内完成顺序不保证，所有 Worker 回收确认之后才删除 Master。各角色在实际写 API 前再复查 VM 唯一 ID 和附着资产；之后按 VM → 独占托管磁盘/NIC 清理，并逐个确认不存在。临时 OS 盘以实际 Local 模式、生成名称且无 Detach 行为核验；若 ARM 返回逻辑 managedDisk.id，则补查 ReadOnly + Delete、精确归属 ID 与磁盘 GET 明确 ResourceNotFound/DiskNotFound，前后复核无独立资源。列入清单但随 VM 删除；不可凭 YAML 推断或对其发起独立磁盘 DELETE。空数据盘列表同样支持。新发现资源、冲突标签、共享或不确定关系、变更清单时停止。

已有范围锁与 scale journal 在每个角色变更前持久化精确清单/恢复记录；并发操作共享一个串行化恢复记录；每次 API 写入前必须持久化该资源的请求身份。失败不发起后续批次，等待已启动批次返回（命令全局截止时间仍有效）；完成则归档，不确定则保留 pending 并阻断下一次写操作。若 Master 创建后 Worker 创建失败，Master 可能仍存在；不自动回滚，用户先根据记录核查真实状态。不尝试推断孤立资源身份。部分失败可能残留 VM、NIC 或磁盘，确认无在途请求及身份后由人工恢复。跨两个角色非原子事务，Azure SDK 的 DELETE 无条件删除保障，必须保证外部单写者。在线 read-only 预览防御策略阻断非 GET/HEAD 的 ARM 访问，不写本地恢复目录（用户指定计划文件除外）。

status 默认表格显示角色汇总和实例明细；-o/--output 支持 json（保持原结构）、csv、tsv。输出不完整时保留 partial 及未知总数，非零退出；日志与数据通道分离。

## 验收

- 本地配置严格校验、静态 NIC payload/可用性检查、原始初始化编码一次、Worker 地址替换、日志不泄露、v1 不被 v2 接管、plan/destroy drifts、手动确认门、失败保留 journal、先 Worker 后 Master。
- 实机 PoC：预装镜像、1 Master + 2 Worker、静态 IP 与动态场景、新建 role tags、cloud-init + Spark ALIVE，用户自行执行无害作业；准备持久日志和结果，用户审批 `destroy` 两阶段，验证全部确切资源不存在；失败/超时保留日志。不要用一次成功的 ARM 请求替代 Spark 实机验证。
