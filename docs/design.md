# 设计：面向弹性计算的 Azure VM 生命周期 Provider

## 1. 目标与交付边界

目标是把 Azure VM 的生命周期操作封装为清晰、可测试、可供上层调度器调用的 Go 接口，并用 YAML 与 CLI 提供可直接操作的入口。

当前处理 **“按给定规格创建单台 VM、补齐池、查询实际数量/状态、单台启停，以及按审阅清单显式扩缩池”**，不处理 **“何时扩容、调度多少任务、把任务分配给哪个 worker”**。名称中的 Scheduler 描述项目方向，不意味着已经具备分布式调度能力。

### 已纳入

- 显式认证选择：SP secret、Azure CLI、托管标识。
- 目标云、订阅、资源组、区域与 VM 定义。
- 已有子网上的私有 NIC 与 generalized Linux 自定义镜像。
- OS / 空数据磁盘容量和 SKU；cloud-init 或 shebang 初始化文件。
- 离线校验/计划、Azure 长操作等待、状态查询和安全失败处理。
- 可复用生命周期 Provider；CLI 是其中一个调用方。
- 可选池配置、确定性槽位、按数量补齐缺失 VM、分页池成员查询与状态汇总。
- 在线只读 scale 清单、强确认缩容、独占 VM/managed 磁盘/NIC 的精确身份校验、本地锁与持久恢复日志。
- 标准 slog 分级运行日志与独立 stdout JSON；全命令统一 dry-run，但明确区分离线预览与在线只读验证。

### 未纳入

- 任务队列、调度策略、自动扩缩容、定时调度、并发租约、worker 注册服务。
- VMSS、Spot、可用区策略、Windows、specialized 镜像、Marketplace 购买计划。
- 资源组/VNet/子网/NSG/Public IP 创建，身份/角色分配，自动网络配置。
- 修改现有 VM 配置、自动重建、磁盘格式化/挂载、通用资源删除、孤儿资源自动垃圾回收。
- 自动 destructive retry/resume、分布式锁、对外部并发写入的原子保护、备份/业务任务排空。
- 业务就绪判断、任务排空、日志采集服务、价格预测。

这些能力需要各自的权限、状态模型与失败策略，不应仅为了让 demo “跑起来”而隐式加入。

## 2. 分层

```text
CLI / 未来调度控制循环
         │
         ├── YAML 配置与按操作校验       pkg/config
         ├── 明确的凭据选择             internal/auth
         │
         └── 生命周期服务接口           pkg/azurevm
                    │
                    ├── VM / Image / Gallery API   armcompute
                    └── NIC API                    armnetwork
                              │
                         Azure Resource Manager
```

Azure Identity 使用官方 `azidentity`；ARM 调用使用官方 `armcompute` 与 `armnetwork`。原有 `pkg/azurevm.Provider` 保留 `Create`、`Start`、`Stop`、`Status` 契约不变；新增 `PoolProvider` 暴露 `CreatePool(ctx, config, material, progress)` 和 `PoolStatus(ctx, config)`，避免强迫旧调用方实现新方法；`Service` 是 SDK 实现，通过 `azurevm.New(subscription, credential, options)` 构造。服务接收上下文，调用者可设置期限和取消。没有 `DefaultAzureCredential` 链，避免在配置错误时意外使用另一身份操作另一订阅。

配置读取与 ARM 调用分离。上层调度器可以复用配置/服务，不必 fork CLI 或执行 shell 命令解析人类日志。未来可将配置生成、任务状态机与 per-VM 协调放在 Provider 外层。

## 3. YAML 与校验契约

`version: 1` 是配置 schema 版本。YAML 严格解码：拒绝未知字段、重复键与多个文档，避免字段拼写错误悄悄变成默认值。配置大小也受限制。没有任意模板表达式、shell 执行或 `${ENV}` 通用插值。

### 分操作校验

| 命令 | 本地创建字段/文件 | 凭据 secret 值 | Azure 调用 | 变更 |
| --- | --- | --- | --- | --- |
| `validate` | 校验并读取 | 不读取 | 无 | 无 |
| `plan` | 校验并读取 | 不读取 | 无 | 无 |
| `create --yes` | 校验并读取 | 仅选 SP 时读取 | 预检 + 创建 + 轮询 | 有 |
| `scale --plan-out FILE` | 纯缩容只需目标/池；存在缺失槽位才校验/读取创建材料 | 仅选 SP 时读取 | 在线只读规划 | 无 Azure 变更，仅写本地清单 |
| `scale --apply-plan FILE` | 按清单操作校验；纯缩容不读创建文件 | 仅选 SP 时读取 | 重新核验 + 确认后增删 + 轮询 | 有，缩容永久删除数据 |
| `status` | 不要求、不读取 | 仅选 SP 时读取 | 查询 | 无 |
| `start --yes` | 不要求、不读取 | 仅选 SP 时读取 | 启动 + 轮询 | 有 |
| `stop --yes` | 不要求、不读取 | 仅选 SP 时读取 | deallocate + 轮询 | 有 |
| `stop --poweroff --yes` | 不要求、不读取 | 仅选 SP 时读取 | poweroff + 轮询 | 有 |

因此运维系统可以只保留订阅/资源组/VM 名称与认证配置，仍能启停已有 VM；部署目录被移动或初始化脚本被清理不会阻止停机。`--yes` 是 CLI 的确认门；直接使用 Go Provider 的调用者必须自行实现授权、预算与确认策略。

### 运行日志契约

使用 Go 标准库 `log/slog`，不把 HTTP body 日志作为 debug 模式。可选 YAML：

```yaml
logging:
  level: info
  format: text
```

`level` 只支持 debug/info/warn/error，默认 info；`format` 只支持 text/json，默认 text。CLI `--log-level`、`--log-format` **分别按显式提供与否覆盖**对应 YAML 字段，未覆盖的字段保留 YAML 值，最后才使用默认值。日志配置仅控制输出，不改变资源规格或已审阅 scale 计划的执行意图。

- stdout 是命令结果 JSON 通道；日志和进度不能污染它，自动化无需过滤混杂文本。
- stderr 是运行日志通道；标准 slog text/JSON handler 输出 time、level、msg，并附带当时可用的 command、pool、VM/资源或 stage 等上下文。JSON 模式逐行一个日志事件。
- 失败以非零退出码表达，并集中记录一次最终错误；最终诊断不打印环境变量名称和本地文件路径，恢复诊断指向“所配置状态目录”而不暴露路径；不在内部记录后又由 main 重复打印同一 `error:`。逐台诊断信息仍保留在结果 JSON 中，这与重复最终 stderr 日志不同。
- debug 也不记录 secret/env 值、access token、SSH 公钥正文、custom data 正文或原始 SDK HTTP 请求/响应 body；必要错误经过已有脱敏/安全摘要路径。 CLI 在创建客户端前禁用 SDK 全局日志监听器，故意不响应 `AZURE_SDK_GO_LOGGING`，避免 SDK 原始 stderr 绕过安全日志；诊断使用 `--log-level debug`。可复用 Provider 的 `WithLogger` 不修改调用方 SDK 全局监听器，调用方需自行负责另外启用的 SDK 日志。
- 运行日志不是事务恢复 journal。日志级别降低、stderr 丢失或日志采集故障不应被理解为可以略过真实 scale mutation 的持久恢复记录。

### 统一 dry-run 的操作边界

所有命令解析 `--dry-run`；只改变预览/执行路径，不绕过 YAML、目标和对应操作的安全校验。dry-run 不要求变更确认，但真实执行的 `--yes`、摘要确认、no-drain 与 single-writer 门完全保留。

| 命令 | dry-run 路径 | Azure/认证 | 本工具本地产物 |
| --- | --- | --- | --- |
| `create` | 复用离线创建 plan，含本地材料校验 | 不构造用于获取 token 的凭据，不调用 ARM | 无默认文件 |
| `start` | 目标校验 + planned start | 无；不要求 SP secret 值 | 无 |
| `stop` | 目标校验 + planned deallocate；poweroff 显式选择 | 无；不读 SSH/init 或 SP secret 值 | 无 |
| `scale --count N` | 在线库存/附属资源证明，输出 scale manifest | 所选凭据 + 只读 ARM 查询 | 默认无；显式 `--plan-out FILE` 才保存清单 |
| `scale --apply-plan FILE` | 加载/校验清单与当前 Azure/config 漂移，不执行 | 所选凭据 + 只读 ARM 查询 | 只读取清单，不写锁/journal |
| `validate` / `plan` | 原有离线逻辑的别名 | 无 | 无默认文件 |
| `status` | 原有在线查询的别名 | 所选凭据 + 只读 ARM 查询 | 无默认文件 |

输出形态保持兼容：create dry-run 严格复用离线 plan JSON；start/stop 添加明确 `dry_run` / `offline_no_azure_calls` 动作预览；scale 规划保留原 sealed `ScalePlan`，不追加摘要外的 dry-run 字段，运行日志标记 dry_run；apply dry-run 使用外层 `{dry_run: true, mode: online_read_only, manifest_matches: true, plan: <fresh plan>}` 包装，不修改其中的 plan。

scale dry-run 无需 `--plan-out`，不得因缺少计划文件参数而拒绝在线预览；普通 scale 规划仍需显式保存清单，真实应用仍需已有清单。`--apply-plan FILE --dry-run` 不需要 `--yes`、`--confirm-delete`、`--ack-no-drain`、`--ack-single-writer`，因为不会进入执行器变更路径。

所有 dry-run 必须在锁获取、state 目录初始化、pending 检查/更新及 journal 写入路径之前分流，不创建、修改或删除本工具状态文件，也不将预览当作恢复完成。已有 pending 记录必须原样保留。显式保存的 plan 文件或用户 shell 重定向文件是独立、授权的输出，不是恢复状态变更。

只读是对 Azure 资源操作的限制，不等于整个认证链毫无本地副作用：SDK/Azure CLI 可能使用或更新本工具 state-dir 之外的 token 缓存。在线预览仍可能因权限、网络、资源漂移或证明不足失败。

离线预览不检查云上存在性、权限或配额；在线预览是非原子观察，也不获取执行锁，不承诺稍后执行成功。任何 dry-run 都不证明 cloud-init 或业务 worker 已就绪；真实应用必须重新核验状态，并落实恢复阻断、单写者窗口和确认流程。


### 池配置与兼容性

`pool` 为可选对象：

```yaml
pool:
  name: workers
  count: 5
```

- 没有 `pool` 且没有池参数：保留原单机路径；`vm.name` 是精确 VM 名称。
- 存在 `pool`：启用池路径，`pool.name` 省略时回退到 `vm.name`，`pool.count` 省略时默认 1。
- `--count N` 用于 `plan` / `create` 或 `scale` 规划阶段，覆盖当次期望数量并启用池路径；不改写 YAML。scale apply 从 manifest 读取目标，不接受该覆盖。
- `--pool NAME` 用于 `plan` / `create` / `status` 或 `scale` 规划阶段，覆盖当次稳定池身份并启用池路径；不改写 YAML。scale apply 不接受该覆盖。
- 因此旧 YAML 上 `create --count N` 后必须用 `status --pool <原 vm.name>` 查询池；直接 `status` 仍是旧版单机查询。推荐把池名写回配置，避免歧义。
- 池名只允许小写 ASCII 字母、数字、连字符，字母开头、字母/数字结尾，长度 1–53；create 数量为 1–100，scale 目标与 status 支持 0–100。
- 槽位固定为 `<pool>-001` … `<pool>-100`。create 数量是要补齐的槽位上界，不是要追加的台数；降低数量后仍运行 create 不会停止/删除范围外 VM。只有明确确认的 scale apply 会缩容。
- 用户标签单机上限 47，池模式上限 45，保留工具、操作、VM、池和槽位标签的空间。

池模式不改变本地文件/凭据校验规则；`status` 不依赖公钥或初始化文件。`start` / `stop` 拒绝池配置和池参数，只接受精确 VM 目标配置，防止无意批量启停。

### 磁盘

OS 与数据盘分别指定 `size_gib`、`sku`。数据盘 LUN 必须唯一，范围 0–63；容量必须大于零。首版支持 HDD、Standard SSD、Premium SSD 的 LRS SKU，不猜测 Ultra/Premium v2 的 IOPS、吞吐和机型条件。

所有新建 OS / 数据盘均使用 `DeleteOption=Detach`，避免 VM 删除时自动连带删除。scale 缩容在 VM 删除完成并确认不存在后，会另行明确删除经证明独占的计划内磁盘；`Detach` 不代表 scale 缩容保留数据。**保留磁盘不是零成本，也不是备份**；备份由操作者另行管理。数据盘为空盘，本项目不会自动格式化、分区或挂载。

### 镜像

只接受 Managed Image 完整资源 ID 或 Compute Gallery 的具体 `x.y.z` 版本 ID。明确版本使同一配置不因 `latest` 漂移而创建不同内容；但不可将它理解为硬件/区域可用性的保证。

`create` 预检镜像元数据：操作系统必须为 Linux，状态必须为 generalized，指定 OS 磁盘容量必须不小于镜像要求。首版拒绝自带数据盘的镜像，以免 SDK/Azure 继承了未在 YAML 表达的磁盘与生命周期行为。图库要读取镜像定义和版本；权限须覆盖它们所在的资源组/资源。

### 初始化脚本

`vm.custom_data_file`（向后兼容）、`vm.init_script_file` 与 `vm.init_script`（YAML 多行内联）最多选择一项，文件按 YAML 所在目录解析。读取原始内容，最多 **65535 bytes**，再 Base64 编码一次。仅接受 `#cloud-config` 或 shebang 脚本。计划输出不包括脚本正文、公钥正文或 secret；scale 的规格摘要绑定已解析内容而非来源字段，内容相同的旧配置摘要保持不变。已有 VM 不重跑脚本，只有创建缺失槽位时才需要初始化材料；直接使用 Go API 时校验内联脚本和 material 一致。

这是 Azure `customData`，不是脚本远程执行服务。镜像内的 provisioning agent 必须能消费它；第一次启动执行行为受镜像与 cloud-init 版本控制。脚本应幂等且不能存储长效凭据。需要运行时 secret 时应使用单独受控的身份/secret 获取机制；首版不自动为 worker 配置该机制。

## 4. 认证与云端点

| `auth.type` | 实现 | 适用环境 |
| --- | --- | --- |
| `service_principal` | `ClientSecretCredential` | 有受控 secret 注入的 CI 或非 Azure 宿主 |
| `azure_cli` | `AzureCLICredential` | 已经 `az login` 的开发/运维工作站 |
| `managed_identity` | `ManagedIdentityCredential` | 支持且已配置托管标识的 Azure 宿主 |

- SP 只从指定环境变量读 secret；`tenant_id`、`client_id` 与 secret 变量名称是配置值，不将 secret 放入 YAML。
- CLI 按 YAML 订阅选择凭据上下文，可额外限定 tenant。CLI 云上下文应与 `azure.cloud` 对齐。
- MI 无 `client_id` 时为系统分配身份，有值时显式选择用户分配身份；不回退到系统身份或 CLI。
- `azure.cloud: public|china` 控制 Azure SDK 云配置；未知云值被拒绝，不接受任意用户定义 ARM endpoint。
- 此处身份属于 **Provider 宿主**。它不会自动赋给新建 VM。

角色授权原则：把 Provider 的访问范围限制为目标 VM 资源组、需要接入的子网和需要读取的镜像；不要为方便授予全订阅 Owner。真实权限可能受 Azure Policy、Deny Assignment 和资源锁进一步限制，这些失败不得被当作“资源不存在”。

## 5. 创建流程

### 5.1 单机：仅新建，不接管

```text
校验 --yes
    → 校验 YAML + 读取 SSH 公钥/初始化文件
    → 建立指定身份与云客户端
    → GET 目标 VM：存在则拒绝；只有明确 404 代表可创建
    → 读取镜像定义/版本并进行支持范围预检
    → 生成唯一 operation ID 与 NIC 名称，添加归属标签
    → 检查新 NIC 名称未占用
    → 创建私有 NIC，等待 ARM 长操作
    → 条件创建 VM（If-None-Match: *），等待 ARM 长操作
    → 输出资源标识与管理面结果
```

有意不复用同名 NIC，不“接管”现有 VM，也不把 `PUT CreateOrUpdate` 当成允许更新现有资源的接口。创建不挂接公网 IP；已有 NSG/网络策略维持原样。

本地存在性检查只是预检，不能消除与其他控制器的竞争。VM 条件创建使用 `If-None-Match: *` 防止读检查之后目标被其他操作者创建。NIC 用高熵唯一后缀隔离每次尝试；不要用固定共享 NIC 名称来代替。

生成的 operation ID、VM/NIC 上的归属标签及包含 operation ID 的磁盘名称用于核对本次资源。VM 标签不会被假定自动传给磁盘；清理磁盘还须核对实际挂接关系与数据保留要求。这些标识不是跨进程锁或持久化事务日志。调度器仍须为目标 VM 串行化变更，并保存任务 ID 到 VM/operation ID 的映射。

### 5.2 池：预检全部目标，再补齐缺失槽位

```text
展开 pool.name / count → 确定性目标名称列表
    → 只读检查每个目标槽位
        404：缺失，可补建
        精确工具 + 池 + 槽位标签匹配：已有，只跳过
        其他已有资源或读取错误：整批预检失败，不发起写操作
    → 按槽位顺序处理
        已有槽位：记录 skipped，不启动、不更新、不修复
        缺失槽位：调用单机安全创建流程并添加池/槽位标签
        首个失败：停止；余下槽位记 not_attempted
    → 输出逐台结果、错误与可能残留资源的恢复标识
```

创建认领要求目标名称、`aes-managed-by=azure-elastic-scheduler`、`aes-pool=<pool>`、`aes-slot=<完整槽位 VM 名称>` 一致。只匹配 VM 名前缀不构成认领依据。即使已有槽位 VM 处于 Failed 或 Deallocated，也只跳过，不试图把它“修好”或启动；应由明确授权的后续流程处理。

预检覆盖全部**期望槽位**，因此后面的槽位冲突不会在前面创建一半之后才被发现。但预检不是数据库事务或分布式锁；预检后仍可能发生竞争，单机条件创建继续防止覆盖已有 VM。缺失槽位顺序执行，不并发轰击 ARM，也不在失败后自动换名字躲避冲突。

池只是稳定身份与显式数量的创建集合，不是自动控制循环。重复执行能够补齐仍缺失的槽位，但不会重新创建或更新精确归属的已有槽位；同样不清除上次部分失败可能留下的 NIC/磁盘。调整 `vm.size`、镜像或磁盘配置只影响之后新建的槽位，不会统一池内已有规格。

池创建结果包含 `pool`、`desired_count`、`complete`、`created`、`existing_not_modified`、`failed`、`not_attempted` 和逐台 `instances`（`name`、`outcome`、可选 `create`/`error`）。`complete` 仅说明期望槽位均已新建或被精确认领为已存在，不是就绪/健康声明。Go API 的 progress 回调为可选、同步通知；不得在回调中对同一池发起竞争操作。

## 6. Scale：按审阅清单显式调整期望数量

### 6.1 与 create、stop 的不同契约

- `create` 只补齐缺失槽位，不因降低数量而删除。
- `stop` 默认 deallocate，保留 VM、磁盘与 NIC，不是数据销毁。
- `scale` 先在线只读规划，再单独应用已审阅 manifest；目标为 0–100。`--dry-run` 可只输出在线规划，或只复核保存计划，不执行变更。缩容删除多余 VM **及其经严格证明独占的 managed OS/数据磁盘、NIC**，是不可逆的破坏性操作。

`scale` 不是自动调度循环。它不会决定业务需要多少 worker，也不等待业务 Ready、不 drain、不备份。操作者必须在外部完成这些动作，且确保独占的写入窗口。

### 6.2 计划内容与摘要

`ScalePlan` 记录：

| 字段 | 含义 |
| --- | --- |
| `version` | manifest schema 版本 |
| `cloud` / `subscription_id` / `resource_group` / `pool` | 明确作用范围与池身份 |
| `desired_count` | 本次要应用的目标数量 |
| `spec_digest` | 操作相关目标/配置摘要；仅需创建时绑定创建规格与公钥/custom data 内容哈希 |
| `keep` | 要保留的 VM 身份（名称、ARM ID、稳定 unique ID、operation、槽位） |
| `create` | 需要补建的确定性槽位名，升序 |
| `delete_highest_slot_first` | 多余 VM 降序；逐台列出 VM 与独占磁盘/NIC 的 ARM ID、稳定 unique ID |
| `warnings` | 数据删除、就绪与并发限制 |
| `sha256` | 清除该摘要字段后对规范 JSON manifest 计算的摘要 |

这不是旧离线 `plan`。在线规划读取完整池库存与相关附着资源，验证范围/身份/独占关系，任何分页失败或不支持的证明都会停止，不生成一个声称可安全执行的猜测清单。`sha256` 不等于文件字节的 `sha256sum`，也不是数字签名或 bearer authorization。

采用按操作校验：先用目标/池配置读取实际库存。纯缩容和目标 0 不要求 VM 规格、镜像、SSH 公钥或初始化文件；不会因部署目录已清理而阻止受控缩容。仅当期望范围内存在缺失槽位时，才要求完整创建配置、材料及镜像检查，并将内容哈希绑定到 `spec_digest`。不会把正文、凭据环境变量值写入 manifest。认证配置不参与规格摘要，可在两步之间轮换凭据；但云、订阅、资源范围、实际资源身份和本次需要的创建规格不可绕过核验。

### 6.3 目标选择与资源归属证明

保留规范槽位 `001..N` 的现有 VM；缺失槽位按升序补建；高于 N 的槽位按降序删除。例如五台缩至三台，删除 `005`，再删除 `004`。目标为 0 时全部符合条件的池 VM 都进入删除清单。执行顺序是先完成所有降序删除，再补建升序缺失槽位，因此不提供滚动替换或最小可用容量保证。保留对象只保留，不改规格、不自动启动。

计划拒绝不能由当前支持模型证明安全的对象，包括非规范槽位名、错误归属、跨订阅/资源组、不完整身份元数据、非受管磁盘和共享/外部附属资源。`aes-managed-by`、`aes-pool`、`aes-slot`、operation 与名称用于关联，但**不是仅凭标签或名前缀决定删除**：

1. VM 绑定实际 ARM ID 与 `properties.vmId`；同名新建 VM 不得被视为原 VM。
2. managed 磁盘绑定实际 ARM ID 与 `properties.uniqueId`，并从 VM 实际 storage profile 引用和磁盘 `managedBy` 验证附着归属；不假定 VM 标签自动继承到磁盘。
3. NIC 绑定实际 ARM ID 与 `resourceGuid`，从 VM 实际 network profile 与 NIC 的 VM 引用互相核对，并检查操作归属。
4. 待删除 VM 的磁盘/NIC 删除选项必须是 `Detach`，防止 VM 删除时自动级联，绕过后续独立复查。
5. shared 磁盘（例如 `maxShares > 1`、`managedByExtended` 或共享信息）与不支持的附着形态拒绝处理。只接受本工具模型中的单个私有 NIC；额外挂接 NIC 级 NSG、负载均衡、Public IP、Private Link 等关联也拒绝，避免删除被其他资源复用的网络对象。不存在“看起来没用所以删掉”的回退路径。

清单不会包含 VNet、子网、公网 IP 或其他共享资源。无法证明归属时是 fail closed，而不是忽略证明继续删除 VM 的全部关联资源。

### 6.4 应用门与执行顺序

真实应用只接受已保存计划，不接受临时目标覆盖。`--apply-plan --dry-run` 只做摘要/漂移复核，不进入下列确认、加锁和变更流程：

```text
校验 manifest 版本/摘要 + 操作所需的目标/规格/材料
    → --yes + --ack-single-writer
    → 如有删除：精确 --confirm-delete <manifest sha256> + --ack-no-drain
    → 获取本地 cloud/subscription/resource-group 操作锁，检查未决恢复记录
    → 重新读取 Azure，重建清单并与审阅摘要比较
    → 持久写入 manifest 和当前执行状态
    → 按计划逐步执行，每次变更前再次核验并持久记账
        删除每台 VM：fresh GET 与身份/引用证明
            → DELETE VM + 等待长操作
            → GET VM 必须确认 404
            → fresh GET 每块磁盘/每个 NIC
            → unique ID 必须仍精确匹配，且已脱离、独占证明仍成立
            → 显式删除该磁盘/NIC，并等待结果
        补建缺失槽位：仍使用仅新建与条件创建保护
    → 保存结果；任何不确定失败停止后续变更，不自动回滚/resume
```

所有真实 apply（非 dry-run）要求外部单写者确认，即使只扩容。删除清单非空才额外要求精确摘要确认与 no-drain 确认。`--ack-no-drain` 表示接受工具没有排空能力，不等于已经排空；`--ack-single-writer` 表示操作者负责落实独占窗口，不会凭空获得分布式锁。

DELETE 的 SDK 自动重试被关闭；传输错误可能代表服务端已经接受删除，不可盲重放到同名替代资源。

**不可消除的 GET→DELETE 竞态**：本实现使用的 SDK DELETE 不提供所需的 `If-Match` 条件删除。fresh GET、稳定 UUID 与引用校验能识别已发生的替换，不能保证校验后到 DELETE 前对象不会被另一个写者替换/修改。必须暂停其他控制器、CLI、Portal 等写入；不对有外部并发写者的场景宣称原子安全。

### 6.5 持久日志、本地锁与恢复责任

CLI 状态默认在 `$XDG_STATE_HOME/azure-elastic-scheduler`，未设置时为 `~/.local/state/azure-elastic-scheduler`，可用 `--state-dir` 指定。容器必须持久挂载，相关 CLI 使用同一个目录。锁按 cloud/subscription/resource-group 作用域串行化同宿主、同目录的全部本工具 mutation，包含 legacy 单机创建/启停，并非只有同池 scale。锁不覆盖其他宿主、其他状态目录或外部程序。dry-run 不获取该锁，不新建状态目录，不清除/更新 pending 记录；预览成功不会解除真实执行的阻断。

`PlanScale` 只读生成 `ScalePlan`，`ExecuteScale` 接受该计划与 `ScaleApplyOptions`。每个 scale mutation 前必须先持久记录审阅 manifest 和 `ScaleResult` 的步骤状态。`ScaleResult` 包含 `plan_sha256`、`pool`、`complete`、`mutation_started`、`steps` 与可选 `recovery`；每步有 action、完整 resource ID、state、可选 error/CreateResult。扩容内部也在生成 operation/NIC ID 后、NIC PUT 前，以及 NIC 成功后/VM PUT 前持久记录精确恢复 ID。记录写入失败即停止，不能“日志写不了但继续删/建”。

API 的 `ScaleApplyOptions.Record` 由调用方实现，必须在返回前保证持久化，并保留失败/未决记录、阻止新的竞争变更；不能传空函数伪装可靠日志。CLI 提供本地落盘实现，不等价于跨宿主事务日志。

部分失败、超时、取消或崩溃后保留记录，本地阻止同作用域后续 mutation（包含 legacy create/start/stop）；status 与离线 plan 仍可诊断。没有自动 destructive retry/resume；先人工按原清单和每步状态查询 Azure 的最终结果、在途操作、稳定身份及附着关系，确认恢复方案后才处理 pending/lock。不能盲删锁、清缓存或换目录绕过。

CLI 以作用域摘要命名 `.lock` / `.pending.json`，成功记录归档到 `.completed.json`；错误提示检查所配置状态目录，运行日志不直接打印路径。恢复后保留/归档审计证据，再处理已核实无在途操作的遗留状态；不提供自动“清锁重试”命令。

即使 VM 已删除，磁盘/NIC 删除也可能失败，此时清理尚未完成，数据/费用可能仍存在。反之，删除 API 响应丢失时资源可能已消失，重试前也必须核实。计划摘要与日志是诊断依据，不是 Azure 原子事务，也不提供数据恢复。

## 7. 长操作、超时与部分失败

Azure 创建/启停通常是长运行操作。程序发起操作后等待 poller，受传入 `context` 与 CLI `--timeout` 约束。池内所有预检和顺序创建共享一次命令的总期限，不是每台 VM 重置超时；较大批次应设置足够但有界的期限。

关键原则：**客户端超时、断网或取消，不保证 Azure 服务端操作已停止。** 不据此自动删除资源或重新创建。

| 失败窗口 | 可能现状 | 建议恢复步骤 |
| --- | --- | --- |
| 认证/配置预检失败 | 未发起资源变更 | 修正身份/配置/权限后重新校验 |
| NIC 创建失败或等待超时 | NIC 不存在、创建中或已成功 | 核对输出标识与 Azure Activity Log，查询精确 NIC ID |
| NIC 成功，VM 创建失败 | 残留 NIC，可能还有部分 VM/磁盘 | 先查询目标 VM，再查 NIC 附着关系及本次归属标签 |
| VM 等待超时 | VM 可能随后成功 | 使用 `status` 与 Azure Activity Log 判断最终结果，避免盲重试 |
| 管理面成功、cloud-init 失败 | VM 正常计费但 worker 不可用 | 查 guest 日志，保持未就绪状态；修复需另行受控流程 |
| start/deallocate 等待超时 | 动作可能仍在执行 | 查询 instance view，避免立即发起相反动作 |

`CreateResult` 在部分失败时仍返回 `operation_id`、`vm_id`、`nic_id`、`stage` 和恢复提示；这些 ID 是**可能存在的目标**，不是创建成功证明。调用者应保留 JSON 结果和时间戳，失败时同时检查非零退出码/错误。

本项目**不自动回滚、不提供通用 delete/孤儿清理**。已确认的 scale 缩容只处理预先审阅和复核通过的对象；失败后不会自动扩展清理范围。其他残留资源仍需操作者核对资源身份、标签、连接关系与数据保留要求后，单独处理。

单机重试 `create` 遇到已存在 VM 会停止，而不是继续变更它；池模式只会跳过精确归属的已存在槽位。两者都不是配置 reconciliation/upsert。池创建部分失败时，已成功资源不回滚，后续 `not_attempted` 槽位没有发起创建；失败槽位的服务端结果可能仍不确定，需查询后判断。SDK 的传输级重试也不等于完整工作流的幂等事务。

## 8. 状态语义与调度接入

### 8.1 池数量来自实际资源，而非 YAML count

池状态遍历**指定资源组全部分页 VM**，按 `aes-managed-by` 与 `aes-pool` 精确匹配识别成员，再查询每个成员的 provisioning / instance view。池成员列表不以 YAML `count` 为截断条件，也不只匹配名称前缀；即使数量从 5 降到 3，原来的第 4、5 台仍计入实际总数。

- `summary.total`：列表完整时为实际池成员数量，包含 provisioning Failed 的 VM；分页不完整时为 `null`，不把不确定数量伪装成精确总数。
- `summary.known_total`：本次已发现的成员数；列表不完整时仅为下界。
- `summary.running` / `deallocated` / `stopped` / `unknown`：电源状态汇总。除前三种以外的过渡状态、未知和单台查询失败归入 unknown；逐台仍保留实际可获得的电源状态。
- `summary.status_errors`：单台状态查询失败数，逐台保留错误，不能让这类成员悄悄消失。
- 逐台结果：保留资源身份、状态与错误，便于对照汇总定位异常。
- `list_complete`：是否成功读取完整分页列表。后续页失败时保留先前页结果，返回 `list_complete: false`、`summary.total: null` 和错误/非零退出码；`known_total` 不能作为完整容量依据。
- `partial`：分页或任意单台状态查询出错时为 true，并非零退出。仅单台状态查询失败但列表完整时，`total` 仍是精确的成员资源数；不等于成功查询状态的数量。

单台状态查询失败不应被解释为成员不存在。分页失败也不应促使调度器根据偏小总数自动补建。消费方必须先检查错误和完整性，再使用汇总做决策。

标签是归属元数据而非安全边界；具备标签写权限的主体可以更改或伪造归属。生产环境需要 RBAC、资源范围隔离和上层持久化所有权记录，不能仅用标签证明租户身份。

> 池 `status` 是跨分页及逐机查询的**非原子观察**，不是同一时刻的事务快照；在查询期间删除、改标签或改变电源状态会产生逐机错误/unknown。`total` 表示本次完整清单观察到的匹配 VM 数，不是最终输出时刻的运行容量。若服务返回无效名称或超出指定资源组/订阅的 ID，则排除该记录、显式报错并令 `total: null`，避免将外部资源计入本池。

### 8.2 管理面、电源与业务就绪互相独立

Azure provisioning state、power state 与业务就绪状态是三个独立维度：

```text
ARM Succeeded ≠ PowerState/running ≠ cloud-init 完成 ≠ worker 可接任务
```

当前能查询前两者，按池汇总 VM 数量，但不推断后两者，也不将 running 数量命名为“正在执行任务/已就绪 worker 数量”。真实弹性调度控制循环应自行实现：

1. 从任务队列/容量目标产生 desired capacity。
2. 获取 VM 级租约或串行化锁，明确资源预算与最大并发。
3. 调用 Provider create/start。
4. 等待 worker 注册、初始化与健康检查；超时进入可诊断故障态。
5. 只有 Ready worker 才接受任务。
6. 缩容时先停止派单、drain、备份/确认数据策略，再明确选择保留资源的 deallocate 或需审阅计划的破坏性 scale；两者不能混淆。
7. 持久化 desired/observed state，重启后从 Azure 观察恢复，而不是重新创建一切。

这些自动决策与业务协作是上层接入设计约束，**不是当前已交付功能**。已有的显式 scale 不能替代自动控制循环；后续还需可靠分布式协调，才能考虑 Spot、预测扩容或无人值守删除。

## 9. 安全默认值

- CLI 所有真实变更操作要求 `--yes`，dry-run 无需确认但不会进入变更流程，避免把查看配置误当执行。
- `stop` 默认释放分配；`--poweroff` 显式表示愿意保留分配。
- 禁用密码登录，仅发送 SSH 公钥。
- 不新建公网 IP、不开安全组、不自动增加网络暴露。
- 不在计划、状态或常规日志中打印凭据或 custom data 正文。
- 不接收任意 endpoint、任意命令模板或隐式 credential fallback。
- 预检权限错误、网络错误与 404 分开处理；不能因为读不到资源就覆盖创建。
- 对原有资源不接管，对失败资源不自动删除；池模式只跳过精确归属的已有槽位。
- 降低 count 后执行 create 不缩容；只有强确认的 scale apply 才删除；start/stop 不接受池配置，避免隐式批量停止任务。
- 所有目标先预检归属冲突，资源组范围的本地锁和逐步持久日志保护同宿主工具操作，但不将它们误当分布式互斥；跨宿主及外部写者必须单独协调。

## 10. 测试与落地验证

本地应覆盖严格 YAML、操作级验证、身份选择、路径解析、数据大小/编码边界、磁盘 LUN、请求构造、已有资源防覆盖、无公网 IP、Detach、默认 deallocate 和模拟 ARM 轮询/错误。日志需覆盖默认/配置/逐项 CLI 优先级、非法值拒绝、text/JSON 格式、stdout 无日志污染、最终错误只记录一次以及 debug 不泄露敏感正文。dry-run 需覆盖全命令分流、离线分支不获取凭据/不调用 API、在线分支无 PUT/POST/DELETE 资源变更、scale 无默认文件、显式 plan-out、apply 免确认但校验漂移，以及所有 state/pending/lock 文件保持不变。池模式还应覆盖 count 默认/覆盖/边界、稳定命名、用户标签上限、归属冲突零写入、已有槽位跳过、失败后 not_attempted、create 低 count 不删除、分页汇总、单台状态失败和分页失败部分结果。scale 应覆盖 0/100 边界、确定性保留/增删顺序、摘要变更、配置/材料漂移、所有权/稳定 UUID/引用漂移、shared/unmanaged/cross-scope 拒绝、确认门、VM 未 404 不删盘/NIC、脱离后再附着拒绝、持久化失败零后续变更、本地锁和崩溃后 pending 阻断。

`make check` 执行格式、静态检查、race 单元测试与构建。CI 不包含 Azure 登录、真实 secret 或部署权限。**模拟测试通过不是 live integration 已通过。**

首次云上试运行应在有预算与配额限制的测试订阅进行：

- 三种认证分别验证，至少覆盖实际生产计划使用的身份；检查无 fallback。
- Public / China 分别验证目标云配置，不把一个云的结果推导到另一个。
- 从实际 generalized 镜像创建私有 worker，检查磁盘、NIC、标签及 SSH。
- 分别验证 cloud-init 成功/失败，确认 ARM 成功没有被误当业务 Ready。
- 验证同名 VM 拒绝、权限不足、配额不足、取消/超时后的恢复。
- 验证 deallocate 与 poweroff 的状态差异，并核对账单与残留资源。
- 用小池验证重复 create 只补缺失槽位、标签冲突拒绝、create 在 count 降低时不缩容，以及 status 包含期望槽位数量之外的同池 VM 和失败 VM（但排除其他资源组/订阅）。
- 检查 status 不完整结果不会触发上层错误扩容，且池 start/stop 被拒绝。
- 仅在单独授权的可销毁测试资源上验证 scale：计划只读、清单确认、独占 VM/盘/NIC 删除、共享/外部资源拒绝、故障中断和人工恢复；绝不可用生产数据验证删除。

该清单是部署方后续验收步骤，本次工程构建不执行真实云端操作。
