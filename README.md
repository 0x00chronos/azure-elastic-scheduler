# Azure Elastic Scheduler

面向弹性计算调度的 **Azure 虚拟机生命周期 Provider**：通过 Go 与 Azure 官方 SDK，根据 YAML 创建、启动、停止和查询 Linux VM。

仓库：[0x00chronos/azure-elastic-scheduler](https://github.com/0x00chronos/azure-elastic-scheduler)（私有，需授权访问）。

> **首版边界**：提供可复用的 `pkg/azurevm` 服务接口与 CLI，供上层调度器调用；**尚未实现**任务队列、自动扩缩容策略、节点租约或分布式调度。当前不是完整的 autoscaler。

## 已支持

- 明确选择 SP、用户 `az login` 或托管标识认证，失败不会偷偷切换身份。
- YAML 定义订阅、区域、VM 规格、OS/数据磁盘大小与 SKU、自定义镜像、SSH 公钥与初始化文件。
- 使用已有资源组和子网；新建私有 NIC，**不创建公网 IP、不打开入站规则**。
- `validate` / `plan` 离线检查；`create` / `start` / `stop` 需要显式 `--yes`。
- `stop` 默认 **deallocate**；只有加 `--poweroff` 才仅关闭来宾电源。
- 单机创建前检查同名 VM；池模式支持 `--count` 补齐缺失 VM，已有明确归属的槽位只跳过、不更新。
- 池状态按资源组与归属标签统计实际 VM 总数及运行/释放/停止/未知状态，不把期望数量当作实际数量。
- 长操作轮询与超时；失败后保留现场，不自动删除 VM、NIC 或磁盘。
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
| `pool.count` | 1–100，省略时为 1；表示要补齐的确定性槽位数量，不是缩容目标 |
| `network.subnet_id` | 已有子网的完整 ARM ID，须与 `azure.subscription_id` 相同订阅 |
| `vm.image_id` | Managed Image ARM ID，或 Compute Gallery 的**明确版本** ID，不接受 `latest`、Marketplace URN 或 specialized 镜像 |
| `vm.os_disk.size_gib` | 1–4095 GiB；还需满足镜像最低容量 |
| `vm.data_disks[].size_gib` | 1–32767 GiB；实际可用大小取决于 SKU |
| `sku` | `Standard_LRS`、`StandardSSD_LRS` 或 `Premium_LRS` |
| `vm.data_disks[].lun` | 0–63，不可重复；数量还受 VM 型号限制 |
| `vm.ssh_public_key_file` | 单个 RSA 或 Ed25519 OpenSSH 公钥，无 `authorized_keys` 选项 |
| `vm.custom_data_file` | 可选；原始 `#cloud-config` 或 `#!` 脚本，最多 65535 字节；程序只 Base64 编码一次 |
| `tags` | 单机最多 47 个、池模式最多 45 个用户标签；`aes-` 前缀保留给资源归属跟踪 |

文件路径相对于 **YAML 文件所在目录** 解析，也支持绝对路径；不会展开 `~` 或 `${HOME}`。不要把 secret 写入初始化脚本、标签或 YAML。示例 cloud-init 只写入完成标记，不执行磁盘格式化或额外网络下载。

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

YAML 只存环境变量**名称**；不会展开 `${...}`。`validate` / `plan` 仅检查名称，不要求实际 secret 存在，也不获取 token。选择 SP 执行 Azure 操作时，如果变量不存在或为空会立即失败。生产环境请通过 secret manager 注入，并定期轮换。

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

**费用提醒**：`deallocate` 不等于删除。磁盘、快照、网络等资源可能继续计费；`poweroff` 的 Stopped/Allocated 状态仍计计算费用。再次启动还可能因区域容量不足而失败。详见 [Azure VM 状态与计费](https://learn.microsoft.com/en-us/azure/virtual-machines/states-billing)。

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
- 将数量从 5 改为 3 **不会停止或删除** `workers-004`、`workers-005`；状态查询仍包含它们。首版只做扩容补齐，不做隐式缩容。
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

`--count` 仅用于 `plan` / `create`；`--pool NAME` 可用于 `plan` / `create` / `status`。显式 `--pool` 也会启用池模式；不要用它来选择单机资源名。

`start` / `stop` **仍然只操作一台 VM**，会拒绝池配置/池参数，防止无意批量启停。需要操作某台时，复制 [`examples/target.yaml`](examples/target.yaml)，将 `vm.name` 改为精确槽位名（例如 `workers-003`），且不包含 `pool` 字段，再执行单机命令。暂停 VM 前仍须由业务侧 drain 任务。

## 7. 初始化完成不等于 ARM 创建完成

`create` 成功仅说明 Azure 管理面的长操作成功，**不表示 cloud-init / 业务 worker 已就绪**。cloud-init 可以在 Azure 上报 VM ready 后继续运行，甚至失败。必须通过私有网络进入 VM，再检查：

```bash
sudo cloud-init status --wait
sudo cloud-init status --long
sudo tail -n 100 /var/log/cloud-init-output.log
sudo cat /var/lib/azure-elastic-scheduler/bootstrap-ready
```

最后一个标记由仓库示例创建，只证明该示例初始化步骤已执行，**不是业务健康检查**。真实调度器应在 worker 注册/心跳或专用健康检查通过后才派发任务。关机前先停止派发、drain 当前任务；本 CLI 不负责 workload drain。详见 [Azure 自定义数据处理](https://learn.microsoft.com/en-us/azure/virtual-machines/custom-data)。

## 权限、安全与恢复

- 创建时需要目标资源组内 VM/NIC/磁盘相关读写权限、子网 `read` / `join/action`，以及源 Managed Image 的读取或 Gallery 镜像定义与版本的读取/使用权限；跨资源组镜像与网络需单独授权。单机状态查询需要 VM 及 instance-view 读取；池状态还需要资源组内 VM 列表读取权限；启停需要对应 action。用自定义角色或精确作用域组合落实最小权限，而不是默认给订阅 Owner。
- 例如 Virtual Machine Contributor 在目标资源组可作为起点，但仍要核对其网络/镜像权限和资源作用域；本项目不自动授予任何角色。生产落地应按租户策略审查实际需要的 actions。
- 单机 `create` 拒绝已经存在的目标 VM；池模式仅跳过精确匹配工具/池/槽位归属的已存在 VM；不要把它用于配置更新。OS/数据磁盘使用 `DeleteOption=Detach`，避免将来误删 VM 时连带删除数据。
- 每次创建使用独立 operation ID 和唯一 NIC 名称，VM/NIC 标签用于核对归属；磁盘名称也带 operation ID，但不要假设 VM 标签会自动继承到磁盘。失败/取消/超时后**不自动回滚删除**。先 `status`，再查 Azure Activity Log 和实际资源；超时并不能证明服务端操作没有成功。
- 首版没有 `delete` 命令。清理残留资源必须由操作者核对完整资源 ID、归属标签、NIC 附着情况与磁盘数据后单独执行；不要仅按名称前缀批量删除。
- `plan` 不输出 secret、公钥或初始化正文；不要启用 SDK HTTP body/debug 日志来记录请求，ARM custom data 不是 secret store。
- 两个调度进程不要并发操作同一 VM 或池。首版不是分布式协调器，批量预检也不是事务锁，需由上层实现每 VM/池串行化或租约。

架构、失败窗口、调度器接入和后续边界见 [设计文档](docs/design.md)。

## 官方参考

- [Azure Identity for Go](https://learn.microsoft.com/en-us/azure/developer/go/sdk/authentication/authentication-overview)
- [Azure Linux provisioning 与 generalized 镜像要求](https://learn.microsoft.com/en-us/azure/virtual-machines/linux/provisioning)
- [自定义数据 / cloud-init](https://learn.microsoft.com/en-us/azure/virtual-machines/custom-data)
- [VM 状态与计费](https://learn.microsoft.com/en-us/azure/virtual-machines/states-billing)

本仓库没有执行云上资源部署；请在授权的测试订阅中先进行小规模验证，再接入生产调度。
