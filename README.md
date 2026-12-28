# Azure Elastic Scheduler

面向弹性计算调度的 **Azure 虚拟机生命周期 Provider**：通过 Go 与 Azure 官方 SDK，根据 YAML 创建、启动、停止、查询 Linux VM，并通过审阅后的在线计划调整池数量。

仓库：[0x00chronos/azure-elastic-scheduler](https://github.com/0x00chronos/azure-elastic-scheduler)（私有，需授权访问）。

> **首版边界**：提供可复用的 `pkg/azurevm` 服务接口与 CLI，供上层调度器调用；**尚未实现**任务队列、自动扩缩容策略、节点租约或分布式调度。当前不是完整的 autoscaler。

## 已支持

- 明确选择 SP、用户 `az login` 或托管标识认证，失败不会偷偷切换身份。
- YAML 定义订阅、区域、VM 规格、OS/数据磁盘大小与 SKU、自定义镜像、SSH 公钥，以及文件或内联的初始化脚本。
- 使用已有资源组和子网；新建私有 NIC，**不创建公网 IP、不打开入站规则**。
- `validate` / `plan` 离线检查；统一 `--dry-run` 预览操作；scale dry-run 在线只读核验，真实变更仍需原有确认。
- 标准 `log/slog` 运行日志：可选级别与 text/JSON 格式，stderr 日志与 stdout 结果 JSON 分离。
- `stop` 默认 **deallocate**；只有加 `--poweroff` 才仅关闭来宾电源。
- 单机创建前检查同名 VM；池模式支持 `--count` 补齐缺失 VM，已有明确归属的槽位只跳过、不更新。
- 池状态按资源组与归属标签统计实际 VM 总数及运行/释放/停止/未知状态，不把期望数量当作实际数量。
- `scale` 支持按期望数量扩缩池：缩容会显式删除多余 VM 及已证明独占归属的 OS/数据盘、NIC，需先保存并审阅计划。
- 长操作轮询与超时；失败保留尚存现场和恢复日志，不自动回滚、重试破坏性步骤或清理残留。
- Azure Public 与 Azure China 云端点配置。

## 1. 构建与本地检查

安装 Go **1.25 或以上**；使用受支持分支的最新补丁版本。依赖版本固定在 `go.mod` / `go.sum`，仓库不要求自动下载浮动 toolchain。

```bash
go mod download
make check       # gofmt 检查、go vet、go test -race、go build
make build       # bin/azure-elastic-scheduler
```

也可以直接运行：

```bash
go run ./cmd/azure-elastic-scheduler plan --config examples/vm.yaml
```

上面的示例在准备有效 SSH 公钥前会报错；不会访问 Azure。测试与 CI 使用本地校验/模拟接口，不代表已经在真实 Azure 订阅完成部署测试。

## 2. 准备已有 Azure 资源

操作者需预先准备：

1. 已启用 Compute / Network 资源提供程序的订阅、已有资源组和已有子网。
2. 与 VM 区域、架构、代际和规格兼容的 **generalized Linux 自定义镜像**；推荐镜像内具备正常工作的 cloud-init 与 Azure Linux Agent。
3. 可用的 VM SKU、配额和磁盘 SKU；OS 磁盘尺寸不能小于镜像要求。
4. 私有网络访问路径，如 VPN、Bastion 或已有跳板机；以及合适的子网 NSG、路由和出站能力。初始化脚本若需要下载软件，必须自行准备有效出站路径。
5. 执行身份的 RBAC 权限，见下文。

本项目不创建资源组/VNet/子网/NSG，不自动分配角色，不配置公共入口，也不负责制作、generalize 或复制镜像。`create` 会读取镜像元数据，检查 Linux / generalized、OS 磁盘最低容量，并拒绝自带数据盘的镜像，避免隐式继承不受配置管理的磁盘。云上容量、区域可用性、硬件兼容性等仍由 Azure 最终校验；离线 `plan` **不是 ARM 部署验证或价格估算**。

## 3. 编辑 YAML

```bash
cp examples/vm.yaml examples/vm.local.yaml
# 使用你自己的公钥；不要把私钥复制进项目。
cp "$HOME/.ssh/id_ed25519.pub" examples/id_ed25519.pub
# 没有公钥时，先在项目外用 ssh-keygen 生成，再复制 .pub 文件。
```

编辑 `examples/vm.local.yaml`，替换所有示例 UUID、资源组、区域、子网和镜像 ID；默认示例是 `azure_cli` 认证。然后：

```bash
./bin/azure-elastic-scheduler validate --config examples/vm.local.yaml
./bin/azure-elastic-scheduler plan --config examples/vm.local.yaml
```

完整字段见 [`examples/vm.yaml`](examples/vm.yaml)，关键约束：

| 字段 | 约束 |
| --- | --- |
| `version` | 必须为 `1`；未知字段、重复字段、多文档 YAML 被拒绝 |
| `azure.cloud` | `public`（默认）或 `china` |
| `pool` | 可选；配置后启用池模式；无此字段/池参数时维持旧版单机行为 |
| `pool.name` | 稳定池名；省略时使用 `vm.name`；1–53 位小写 ASCII 字母/数字/连字符，须字母开头、字母或数字结尾 |
| `pool.count` | 省略时为 1；`create` 为 1–100 且只补齐；`scale` 目标与 `status` 可为 0–100；只有确认应用 scale 计划才会缩容 |
| `network.subnet_id` | 已有子网的完整 ARM ID，须与 `azure.subscription_id` 相同订阅 |
| `vm.image_id` | Managed Image ARM ID，或 Compute Gallery 的**明确版本** ID，不接受 `latest`、Marketplace URN 或 specialized 镜像 |
| `vm.os_disk.size_gib` | 1–4095 GiB；还需满足镜像最低容量 |
| `vm.data_disks[].size_gib` | 1–32767 GiB；实际可用大小取决于 SKU |
| `sku` | `Standard_LRS`、`StandardSSD_LRS` 或 `Premium_LRS` |
| `vm.data_disks[].lun` | 0–63，不可重复；数量还受 VM 型号限制 |
| `vm.ssh_public_key_file` | 单个 RSA 或 Ed25519 OpenSSH 公钥，无 `authorized_keys` 选项 |
| `vm.custom_data_file` | 可选；原始 `#cloud-config` 或 `#!` 脚本，最多 65535 字节；程序只 Base64 编码一次 |
| `vm.init_script_file` | 可选；初始化文件路径，与 `custom_data_file` 等价 |
| `vm.init_script` | 可选；YAML 多行原始 `#cloud-config` 或 `#!` 脚本，最多 65535 字节 |
| `tags` | 单机最多 47 个、池模式最多 45 个用户标签；`aes-` 前缀保留给资源归属跟踪 |
| `logging.level` | 可选：`debug`、`info`、`warn`、`error`；默认 `info` |
| `logging.format` | 可选：`text`、`json`；默认 `text` |

文件路径相对于 **YAML 文件所在目录** 解析，也支持绝对路径；不会展开 `~` 或 `${HOME}`。不要把 secret 写入初始化脚本、标签或 YAML。示例 cloud-init 只写入完成标记，不执行磁盘格式化或额外网络下载。

### 初始化脚本

以下三种方式任选一种（都不填表示不发送初始化数据）。已有 `custom_data_file` 配置无需修改；同时填写不同来源会在创建配置校验时报错。

**方式 A：Shell 脚本文件**，将 `init.sh` 放在配置文件同目录，或填写绝对路径。

```yaml
vm:
  # ... 保留其他 VM 配置
  init_script_file: "init.sh"
```

**方式 B：直接写在 YAML 中**，保留第一行 shebang。

```yaml
vm:
  # ... 保留其他 VM 配置
  init_script: |
    #!/bin/bash
    set -euo pipefail
    install -d -m 0755 /var/lib/azure-elastic-scheduler
    date -u +%FT%TZ > /var/lib/azure-elastic-scheduler/bootstrap-ready
```

**方式 C：原有 cloud-init 文件**，例如 `custom_data_file: "cloud-init.yaml"`。两种新字段也接受原始 `#cloud-config` 内容；不接受预编码 Base64 或 URL。最多 65535 个原始字节（不是字符数），所有方式都使用 Azure OSProfile `customData`，在创建新 VM 时发送；镜像必须支持 cloud-init 或兼容的 provisioning agent。脚本仅随新建实例下发，不会在 `start`、`stop`、`status` 或已存在的池槽位上重跑。扩容时只下发到新增 VM；保存的 scale 计划绑定脚本内容哈希，改动后需重新生成计划。`plan` / `create --dry-run` 只输出 `initialization_configured`，不会执行或输出脚本正文。请将实际业务 Ready 与 ARM 创建完成分开判断（见第 8 节）。

### 日志设置与输出通道

可在 YAML 中增加可选配置：

```yaml
logging:
  level: info
  format: text
```

`--log-level debug|info|warn|error` 与 `--log-format text|json` 可以分别覆盖 YAML；只覆盖显式提供的字段。例如 YAML 设为 `warn/json` 时，单独传 `--log-level debug` 的结果是 `debug/json`，不会把格式重置为 text。两处都未配置则为 `info/text`。

正常命令的 **stdout 只输出结果 JSON**；运行日志由标准 `log/slog` 写入 **stderr**，包含时间、级别、消息及命令/资源/阶段等事件上下文。JSON 日志是一行一个事件，方便采集；text 适合人工阅读。失败时非零退出并记录一次最终错误，不再重复打印第二条普通 `error:` 文本；最终错误日志不打印环境变量名称或本地路径。部分结果 JSON 仍可能包含逐台错误，供自动化使用。

```bash
# 离线预览，同时分开保存结果与结构化日志；不会获取 Azure 凭据
./bin/azure-elastic-scheduler create --config examples/vm.local.yaml --dry-run \
  --log-level debug --log-format json > result.json 2> run.log
```

即使 debug 级别也不输出 secret、token、初始化正文、公钥正文或 Azure HTTP 请求/响应 body。CLI 会在创建客户端前禁用 Azure SDK 全局日志监听器，因此故意不启用 `AZURE_SDK_GO_LOGGING`（包括 `all`）；安全诊断请使用 `--log-level debug`。运行日志可含资源 ID 等运维元数据，请按权限保管。stderr 日志**不是** scale 的持久恢复 journal；日志重定向不能替代 `--state-dir`。


## 4. 认证方式（三选一）

### A. 用户 Azure CLI 登录

```yaml
auth:
  type: azure_cli
  # tenant_id: "22222222-2222-2222-2222-222222222222"  # 可选
```

```bash
az cloud set --name AzureCloud
az login --tenant YOUR_TENANT_ID
az account set --subscription YOUR_SUBSCRIPTION_ID
```

程序使用 `AzureCLICredential`，并以 YAML 中的订阅选择账号上下文。Azure CLI 必须已安装并登录；本程序不会替你交互登录。

### B. Service Principal

```yaml
auth:
  type: service_principal
  tenant_id: "22222222-2222-2222-2222-222222222222"
  client_id: "33333333-3333-3333-3333-333333333333"
  client_secret_env: AZURE_CLIENT_SECRET
```

在 Bash 中安全读入，而不是把明文 secret 放进命令历史：

```bash
read -r -s -p 'SP secret: ' AZURE_CLIENT_SECRET; printf '\n'
export AZURE_CLIENT_SECRET
# 执行需要的 Azure 操作后：
unset AZURE_CLIENT_SECRET
```

YAML 只存环境变量**名称**；不会展开 `${...}`。`validate` / `plan` 及离线 `create/start/stop --dry-run` 仅校验认证配置，不要求实际 secret 存在，也不获取 token。选择 SP 执行 Azure 操作时，如果变量不存在或为空会立即失败。生产环境请通过 secret manager 注入，并定期轮换。

### C. Managed Identity

系统分配身份：

```yaml
auth:
  type: managed_identity
```

用户分配身份：

```yaml
auth:
  type: managed_identity
  client_id: "33333333-3333-3333-3333-333333333333"
```

这是**运行调度器的宿主身份**，不是为新建 worker VM 配置身份。宿主必须支持托管标识，且该身份已经绑定和授权。普通本地电脑不能凭此配置获得 Azure 身份。托管标识失败不会回退到 `az login`。

### Azure China

将 YAML 中 `azure.cloud` 改为 `china`，使用中国区租户、订阅、区域和资源 ID。若选择 CLI 认证，先执行：

```bash
az cloud set --name AzureChinaCloud
az login --tenant YOUR_CHINA_TENANT_ID
az account set --subscription YOUR_CHINA_SUBSCRIPTION_ID
```

不要混用两个云的 CLI 上下文和 YAML。SDK 云端点配置不等于已完成中国区真实集成验证；镜像与 SKU 也须在目标云可用。

## 5. 单机生命周期命令

参数放在子命令之后。`--timeout` 为整个命令的 Azure 操作期限，默认 `30m`；批量创建时包括所有槽位，不是每台 VM 各有 30 分钟。

```bash
# 创建前先查看离线计划；以下 create 会真的创建并产生费用
./bin/azure-elastic-scheduler plan --config examples/vm.local.yaml
./bin/azure-elastic-scheduler create --config examples/vm.local.yaml --yes --timeout 30m

# 查询 ARM provisioning / instance power 状态
./bin/azure-elastic-scheduler status --config examples/vm.local.yaml

# 停止并释放计算分配（默认）
./bin/azure-elastic-scheduler stop --config examples/vm.local.yaml --yes

# 再次分配并启动
./bin/azure-elastic-scheduler start --config examples/vm.local.yaml --yes

# 仅关闭电源，仍保留计算分配、通常仍产生计算费用
./bin/azure-elastic-scheduler stop --config examples/vm.local.yaml --poweroff --yes
```

`status` / `start` / `stop` 只需要目标与所选身份的配置，不读取本地 SSH 公钥或初始化文件；可以使用 [`examples/target.yaml`](examples/target.yaml) 的精简配置。

### 只预览：统一 `--dry-run`

所有命令都接受 `--dry-run`，但 **dry-run 不等于全部离线**：

| 命令 | dry-run 行为 | 凭据 / Azure API |
| --- | --- | --- |
| `create` | 等同离线 `plan`；校验创建配置、公钥/初始化材料，不创建资源 | 不需要 secret，不获取 token，不调用 API |
| `start` | 只校验目标并输出拟启动动作；不读取创建文件 | 不需要 secret，不获取 token，不调用 API |
| `stop` | 只校验目标并输出拟 deallocate；加 `--poweroff` 才预览 poweroff | 不需要 secret，不获取 token，不调用 API |
| `scale --count N` | 查询实际库存/附属资源并输出在线计划；无默认文件产物 | 需要所选身份，调用只读 API |
| `scale --apply-plan FILE` | 校验保存清单与当前 Azure/配置漂移，**不应用** | 需要所选身份，调用只读 API |
| `validate` / `plan` | 保留原命令的离线行为 | 不获取 token，不调用 API |
| `status` | 保留原命令的在线状态查询行为 | 需要所选身份，调用只读 API |

```bash
# 无 --yes；仅显示将要执行的单机操作
./bin/azure-elastic-scheduler start --config examples/target.yaml --dry-run
./bin/azure-elastic-scheduler stop --config examples/target.yaml --dry-run
./bin/azure-elastic-scheduler stop --config examples/target.yaml --poweroff --dry-run

# 在线只读查询并预览缩至 3 台，不要求 --plan-out，不写默认计划/状态文件
./bin/azure-elastic-scheduler scale --config examples/pool.local.yaml --count 3 --dry-run

# 在线复核已保存计划；无需 --yes 或删除/排空/单写者确认
./bin/azure-elastic-scheduler scale --config examples/pool.local.yaml \
  --apply-plan scale-plan.json --dry-run
```

dry-run 的 JSON 保持命令各自的契约：`create --dry-run` 与原离线 plan 完全相同；start/stop 包含 `dry_run: true` 和 `mode: offline_no_azure_calls`；scale 规划输出原始已封装摘要的 `ScalePlan`，不额外插入字段破坏摘要；apply 预览输出 `dry_run: true`、`mode: online_read_only`、`manifest_matches: true` 及 `plan`。不要假设所有预览结果都增加同一个标记字段。

所有 dry-run 均不获取本工具操作锁，不创建、更新、删除 state-dir 内的 lock/journal/pending 文件，也不会解除已有恢复阻断。只有明确提供 `scale --dry-run --plan-out FILE` 才会保存所要求的计划文件；shell 重定向也是用户显式指定的输出文件。在线 dry-run 的 Azure SDK/CLI 认证可能使用或更新工具状态目录**之外**的 token 缓存。

预览成功不保证稍后可以执行，不证明权限/配额/资源状态一直不变，更不证明 VM/业务已就绪。真实执行时仍需重新检查，并保留所有原有确认与恢复保护。


**费用提醒**：`deallocate` 不等于删除，更不同于下文会销毁磁盘数据的 `scale` 缩容。磁盘、快照、网络等资源可能继续计费；`poweroff` 的 Stopped/Allocated 状态仍计计算费用。再次启动还可能因区域容量不足而失败。详见 [Azure VM 状态与计费](https://learn.microsoft.com/en-us/azure/virtual-machines/states-billing)。

## 6. 批量数量与池状态

推荐把稳定的池身份写入 YAML，避免后续查询忘记池名：

```bash
cp examples/pool.yaml examples/pool.local.yaml
# 编辑真实订阅、资源组、镜像、子网、规格与公钥路径。
```

[`examples/pool.yaml`](examples/pool.yaml) 包含完整配置，其中：

```yaml
pool:
  name: workers
  count: 5
vm:
  name: workers
  # 其余规格、镜像、磁盘与初始化字段与单机配置相同。
```

```bash
# 离线预览 workers-001 ... workers-005
./bin/azure-elastic-scheduler plan --config examples/pool.local.yaml --count 5

# 顺序创建缺失槽位；--count 覆盖此次命令的 YAML count，不改写配置文件
./bin/azure-elastic-scheduler create --config examples/pool.local.yaml --count 5 --yes --timeout 60m

# 查看该池实际已存在的 VM 数量与各台状态，无需本地公钥/初始化文件
./bin/azure-elastic-scheduler status --config examples/pool.local.yaml
```

### 数量与重试语义

- `pool.count: N` 或 `--count N` 表示补齐 `pool-name-001` 到 `pool-name-NNN`，允许 1–100。它不是“再追加 N 台”。重复创建同一池不会因次数增加不断生成新名称。
- 所有目标槽位先进行只读归属预检。有同名但非本工具/本池/本槽位所属的 VM，整批在写操作前拒绝；不会接管它。
- 已有且标签精确匹配的槽位只跳过，**不修改规格、不启动已释放的 VM、不修复失败 VM**。`create` 成功/跳过不意味着所有 VM 处于 running。
- 缺失槽位顺序创建；首个失败即停止，后续未处理槽位记为 `not_attempted`。保留每台结果与恢复 ID，不自动回滚已成功的 VM/NIC/磁盘。
- 将数量从 5 改为 3 **不会停止或删除** `workers-004`、`workers-005`；状态查询仍包含它们。`create` 只做扩容补齐，不做隐式缩容；需要删除多余 VM 时必须使用下文独立的 `scale` 计划/应用流程。
- CLI `--count` / `--pool` 只影响当次命令，不保存到 YAML。长期使用请把正确的 `pool.name`、`pool.count` 写入配置。

### status 统计什么

池状态会遍历指定资源组的分页 VM 列表，以精确匹配的 `aes-managed-by=azure-elastic-scheduler` 和 `aes-pool=<池名>` 标签识别成员，再查询各台 instance view。**不是**按名称前缀匹配，也不只检查 `count` 个预期名称。

输出 `summary.total`（完整列表的实际 VM 总数）、`known_total`（本次已发现数量）、`running`、`deallocated`、`stopped`、`unknown` 和 `status_errors`；provisioning 失败的 VM 仍保留在总数和逐台结果中。`unknown` 包含未归入前三类的过渡电源状态及查询失败。它回答“此池实际发现多少台 VM、各自是什么状态”，**不等于业务任务正在使用多少台、初始化成功多少台或 worker 可用容量**。

- 单台状态查询失败：该 VM 不会被丢掉，保留为未知状态并带错误；`partial: true`、`status_errors` 增加、命令非零退出。若列表完整，`total` 仍是实际 VM 资源总数，而非“成功查询状态的台数”。
- 分页列表中途失败：返回已发现的部分结果、`list_complete: false`、`partial: true` 和非零退出码；此时 `summary.total: null`，`known_total` 只是已发现的下界，不能据此自动补建或计费核算。
- 标签只是归属元数据，不是权限或安全边界；拥有修改标签权限的人可以改变成员识别结果。

池创建 JSON 的汇总字段为 `desired_count`、`created`、`existing_not_modified`、`failed`、`not_attempted`、`complete`，`instances` 保留每台 outcome 与恢复信息。`complete: true` 只表示所有期望槽位已新建或确认属于本池，**不表示其状态正常或业务 Ready**。请同时检查退出码和逐台结果。

> 池 `status` 是跨分页及逐机查询的**非原子观察**，不是同一时刻的事务快照；在查询期间删除、改标签或改变电源状态会产生逐机错误/unknown。`total` 表示本次完整清单观察到的匹配 VM 数，不是最终输出时刻的运行容量。若服务返回无效名称或超出指定资源组/订阅的 ID，则排除该记录、显式报错并令 `total: null`，避免将外部资源计入本池。

### 旧配置与单台启停

没有 `pool` 配置且未传池参数时，旧版单机行为完全保留。也可以在旧配置上临时使用数量参数：

```bash
# 池名默认取旧配置 vm.name；不会创建/接管原本名为 vm.name 的单机 VM
./bin/azure-elastic-scheduler create --config examples/vm.local.yaml --count 3 --yes
# 查询时必须选同一个池（把 worker-dev-001 替换为实际 vm.name）
./bin/azure-elastic-scheduler status --config examples/vm.local.yaml --pool worker-dev-001
```

在上述生命周期命令中，`--count` 用于 `plan` / `create`，`--pool NAME` 用于 `plan` / `create` / `status`；另可用于 `scale` 规划阶段；scale apply 禁止 `--count`，而 `--pool` 如提供必须与 manifest 中的池名完全一致。显式 `--pool` 也会启用池模式；不要用它来选择单机资源名。

`start` / `stop` **仍然只操作一台 VM**，会拒绝池配置/池参数，防止无意批量启停。需要操作某台时，复制 [`examples/target.yaml`](examples/target.yaml)，将 `vm.name` 改为精确槽位名（例如 `workers-003`），且不包含 `pool` 字段，再执行单机命令。暂停 VM 前仍须由业务侧 drain 任务。

## 7. 按期望数量扩缩池：在线计划 → 审阅 → 应用

> **不可逆数据删除**：`scale` 缩容不是 deallocate。它会删除多余 VM，随后显式删除其独占的 managed OS 磁盘、数据盘和 NIC。磁盘数据可能永久丢失；本工具不备份、不 drain 任务，也不验证业务是否可以中断。先在外部完成备份/保留策略、停止派单和 drain，再确认应用。目标 `0` 意味着删除整个受管池中符合证明条件的 VM 及其这些附属资源。

### A. 在线只读生成计划

规划先读取实际池库存。**纯缩容或清空到 0** 可使用精简目标/池配置，不读取本地 SSH 公钥、初始化文件或镜像；可参考 [`examples/pool-target.yaml`](examples/pool-target.yaml)。只有发现期望范围内有缺失槽位、需要创建时，才要求完整创建配置、公钥/初始化材料及镜像检查，并把其内容哈希绑定到计划。选择 SP 时需要可用 secret，因为两种规划都会查询 Azure：

```bash
./bin/azure-elastic-scheduler scale \
  --config examples/pool.local.yaml --count 3 \
  --plan-out scale-plan.json
```

这与旧的 `plan` 命令不同：

| 命令 | Azure 访问 | 用途 |
| --- | --- | --- |
| `plan --config ...` | 无，离线 | 预览创建配置；不能用于缩容确认 |
| `scale --count N --plan-out FILE` | 只读查询 | 基于实际池/附着资源生成并保存可审阅的增删清单 |
| `scale --count N --dry-run` | 只读查询 | 仅输出在线计划；无需 `--plan-out`，默认不写文件 |
| `scale --apply-plan FILE --dry-run` | 只读查询 | 复核保存计划与当前状态/配置，不执行变更 |
| `scale --apply-plan FILE ...` | 先重验，再按确认执行变更 | 应用该清单的目标数量 |

`scale` 的目标为 **0–100**。规划保留槽位 `001..N` 中已有的 VM，按升序列出缺失槽位，按最高槽位优先列出多余 VM。例如现有 5 台、目标 3 台时，保留 `workers-001..003`，删除顺序是 `workers-005`、`workers-004`。保留 VM 不会被改规格或自动启动。执行时先处理全部删除，再补建缺失槽位；有空缺与多余槽位并存时容量可能先下降，不承诺保持可用容量。

审阅 JSON 中的 `cloud`、`subscription_id`、`resource_group`、`pool`、`observed_count`、`desired_count`、`keep`、`create` 和 **`delete_highest_slot_first` 内每个 VM/磁盘/NIC 的完整 ID 与 unique ID**，然后记录其 `sha256`。计划不包含 secret 值、公钥或初始化正文，但资源标识和布局仍应按运维资料保管。

`sha256` 是程序对规范化 manifest 内容生成的摘要，**不是直接对 JSON 文件运行 `sha256sum` 的结果**，也不是签名、凭据或自动授权。不要修改审阅后的计划；需要更改时重新生成、重新审阅。

需要保存 dry-run 结果时，可显式使用：

```bash
./bin/azure-elastic-scheduler scale --config examples/pool.local.yaml \
  --count 3 --dry-run --plan-out scale-preview.json
```

不指定 `--plan-out` 则仅输出 JSON；显式目标文件已存在时拒绝覆盖。普通规划（没有 `--dry-run`）仍需要 `--plan-out`，真正应用使用 `--apply-plan`；两者不能同时指定。dry-run 不为未来真实应用自动确认删除，也不初始化恢复日志。

### B. 应用已审阅的计划

先确保**外部单写者窗口**：暂停其他调度器/流水线，禁止同池的 Portal 或其他 API 写入。若清单包含删除，完成备份和任务排空后再执行：

```bash
# 用已审阅计划里的 sha256 替换占位字符串，不能把它当作无需检查的确认码。
./bin/azure-elastic-scheduler scale \
  --config examples/pool.local.yaml --apply-plan scale-plan.json \
  --yes --confirm-delete "PASTE_SHA256_FROM_REVIEWED_PLAN" \
  --ack-no-drain --ack-single-writer
```

- 所有**真实 apply**（未传 `--dry-run`）都要求 `--yes --ack-single-writer`；`--ack-single-writer` 只确认你已在外部落实串行写入，**不会获取分布式锁**。
- 只有清单非空删除时，才额外要求 `--confirm-delete` 与 manifest `sha256` 精确一致，以及 `--ack-no-drain`。后者仅承认工具不负责 drain，**不会停止接单、等待任务或备份磁盘**。
- apply 不接受 `--count`；`--pool` 仅用于显式选择与 manifest 完全一致的池，不能改写已审阅目标；认证可轮换，但实际资源身份和该计划涉及的目标/创建规格/材料必须通过重新校验。纯缩容计划不依赖无关创建文件。
- 应用前会重新读取 Azure、重建计划并比较；资源身份、附着关系或配置漂移时停止，要求重新规划。每个变更步骤前还会重新检查相关资源。
- 删除 VM 的长操作完成并再次 `GET` 确认 404 后，才重新读取计划中的磁盘/NIC；确认 exact unique ID、已脱离和仍满足独占条件后逐个显式删除。不会删除 VNet、子网、公网 IP 或共享资源。
- 归属证明不完整、共享磁盘、非受管磁盘、外部附属资源、非规范槽位名或跨资源范围等情况会拒绝规划/应用，而不是按名称猜测并继续。

**重要并发限制**：Azure SDK 的这些 DELETE 没有本实现可用的 `If-Match` 条件删除保障。重新 GET 与 DELETE 之间仍有竞态窗口；即使完整核对 UUID，也不能在外部并发替换资源时承诺原子安全。必须落实单写者窗口，确认参数不能消除此限制。

### C. 本地锁、持久日志与中断恢复

`--state-dir` 可指定本地状态目录；默认使用 `$XDG_STATE_HOME/azure-elastic-scheduler`，未设置时为 `~/.local/state/azure-elastic-scheduler`。本地日志的目录同步和锁已在 Linux 验证；其他操作系统须先确认文件系统持久化语义，不能跳过失败的同步检查。同资源范围的相关 CLI 进程必须使用同一个持久目录，容器应挂载持久卷。进度使用 slog 写入 stderr，结果 JSON 写入 stdout；dry-run 不进入本工具锁/恢复 journal 的写入流程。

该目录保存操作锁、审阅清单与逐步恢复日志；scale 每次变更前先持久记录。锁的作用域是 **cloud + subscription + resource group**：同一宿主、同一状态目录中，该范围内的所有本工具 mutation（包括单机 create/start/stop）都会串行化，不仅仅是一个池。它**不是跨宿主分布式锁**，也不能阻止 Portal、其他 SDK 程序或不同目录里的进程。

发生部分失败、超时、取消或进程中断时：

1. 立即停止后续变更，保留日志及已经创建/尚未删除的资源；服务端动作可能仍在运行。
2. 不要直接再次 apply；没有自动破坏性重试或 resume。待恢复记录会在本地阻止同云/订阅/资源组的后续变更（包括旧版单机启停）；`status` 和离线 `plan` 仍可用于诊断。
3. 使用完整资源 ID、unique ID、附着关系、Azure Activity Log 和 `status` 逐项核实真实最终结果；只看 VM 数量不足以证明磁盘/NIC 清理状态。
4. 由操作者明确完成必要的恢复/清理、确认没有在途动作或其他写者后，才能按实际状态处理 pending/lock 记录，再重新生成并审阅计划。**不要通过换 `--state-dir`、清空缓存或盲删锁文件绕过恢复保护。**

阻断日志提示检查所配置的 state-dir，不直接打印本地路径；该目录中的 `*.pending.json` 保留审阅清单/逐步结果，`*.lock` 记录进程与开始时间，成功完成的记录归档为 `*.completed.json`。进程号本身不能证明旧进程已退出，处理遗留锁前仍须核实。

保留已完成与失败的审阅计划/日志供审计；生产建议显式选择不会被清理的持久 `--state-dir`，本地恢复目录不是备份系统。更详细的身份与竞态证明见 [设计文档](docs/design.md)。

## 8. 初始化完成不等于 ARM 创建完成

`create` 成功仅说明 Azure 管理面的长操作成功，**不表示 cloud-init / 业务 worker 已就绪**。cloud-init 可以在 Azure 上报 VM ready 后继续运行，甚至失败。必须通过私有网络进入 VM，再检查：

```bash
sudo cloud-init status --wait
sudo cloud-init status --long
sudo tail -n 100 /var/log/cloud-init-output.log
sudo cat /var/lib/azure-elastic-scheduler/bootstrap-ready
```

最后一个标记由仓库示例创建，只证明该示例初始化步骤已执行，**不是业务健康检查**。真实调度器应在 worker 注册/心跳或专用健康检查通过后才派发任务。关机前先停止派发、drain 当前任务；本 CLI 不负责 workload drain。详见 [Azure 自定义数据处理](https://learn.microsoft.com/en-us/azure/virtual-machines/custom-data)。

## 权限、安全与恢复

- 创建时需要目标资源组内 VM/NIC/磁盘相关读写权限、子网 `read` / `join/action`，以及源 Managed Image 的读取或 Gallery 镜像定义与版本的读取/使用权限；跨资源组镜像与网络需单独授权。单机状态查询需要 VM 及 instance-view 读取；池状态还需要资源组内 VM 列表读取权限；启停需要对应 action。scale 规划需读取相关 VM/磁盘/NIC 的详细元数据，apply 还需清单内资源的删除权限及可能的创建权限。用自定义角色或精确作用域组合落实最小权限，而不是默认给订阅 Owner。
- 例如 Virtual Machine Contributor 在目标资源组可作为起点，但仍要核对其网络/镜像权限和资源作用域；本项目不自动授予任何角色。生产落地应按租户策略审查实际需要的 actions。
- 单机 `create` 拒绝已经存在的目标 VM；池模式仅跳过精确匹配工具/池/槽位归属的已存在 VM；不要把它用于配置更新。OS/数据磁盘使用 `DeleteOption=Detach`，避免 VM 删除自动连带删除数据；**已确认的 scale 缩容会在 VM 删除后另外显式删除这些磁盘**。
- 每次创建使用独立 operation ID 和唯一 NIC 名称，VM/NIC 标签用于核对归属；磁盘名称也带 operation ID，但不要假设 VM 标签会自动继承到磁盘。失败/取消/超时后**不自动回滚删除**。先 `status`，再查 Azure Activity Log 和实际资源；超时并不能证明服务端操作没有成功。
- 没有通用 `delete` 或按前缀清理命令。已确认的 `scale` 缩容只删除清单中证明独占归属的 VM/磁盘/NIC；部分失败残留仍须按恢复日志核对后单独处理，不会自动搜集并删除孤儿资源。
- `plan` 不输出 secret、公钥或初始化正文；不要启用 SDK HTTP body/debug 日志来记录请求，ARM custom data 不是 secret store。
- 两个调度进程不要并发操作同一 VM 或池。首版不是分布式协调器，批量预检也不是事务锁，需由上层实现每 VM/池串行化或租约。

架构、失败窗口、调度器接入和后续边界见 [设计文档](docs/design.md)。

## 官方参考

- [Azure Identity for Go](https://learn.microsoft.com/en-us/azure/developer/go/sdk/authentication/authentication-overview)
- [Azure Linux provisioning 与 generalized 镜像要求](https://learn.microsoft.com/en-us/azure/virtual-machines/linux/provisioning)
- [自定义数据 / cloud-init](https://learn.microsoft.com/en-us/azure/virtual-machines/custom-data)
- [VM 状态与计费](https://learn.microsoft.com/en-us/azure/virtual-machines/states-billing)

本仓库没有执行云上资源部署；请在授权的测试订阅中先进行小规模验证，再接入生产调度。
