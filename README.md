# Azure Elastic Scheduler

基于 Go + Azure 官方 SDK 的 **Spark 临时集群基础设施生命周期工具**。用户手动创建 1 台 Master 和指定数量的 Worker，提交任意多个 Spark 作业；全部任务完成后由用户手动销毁集群。**不提交 Spark 作业、不自动伸缩或关机、不判断作业是否结束、不自动销毁。**

> v2 采用统一集群 CLI 与单一 YAML。旧版单机/VM 池 CLI 已直接移除，不提供 legacy 入口。底层 Provider、Azure 安全校验与恢复机制保留。现有 v1 配置及资源不会被 v2 自动接管或删除；若仍存在旧资源，先根据原版本的资源清单完成独立迁移/人工回收，不要人为改标签来绕过归属保护。

```text
固定调度服务器（Go） ── Azure ARM API ──┬── Master VM × 1（静态或动态私网 IP）
                                         └── Worker VM × N（动态私网 IP）
用户通过私网访问 Spark；Worker 使用实际 Master 私网地址注册。
手动 create → status / 自行提交多个 Spark 作业 → 手动 destroy
```

[架构和安全设计](docs/design.md)

## 1. 构建

Go 1.25+，使用受支持版本的最新补丁。依赖固定在 go.mod/go.sum。

```bash
make check
make build
./bin/azure-elastic-scheduler --help
```

### 下载 CI 构建产物

进入 GitHub 仓库的 [Actions](https://github.com/0x00chronos/azure-elastic-scheduler/actions) → 对应成功的 CI run → Artifacts。
测试通过后自动交叉构建并打包 Linux 和 macOS 的 amd64/arm64 四个版本（保留 30 天，需登录有仓库访问权限的 GitHub 账号）。每个 Artifact 包含一个带提交号和系统架构的 `tar.gz` 及对应 SHA256 校验文件；解压外层下载文件后：

```bash
# Linux；macOS 可用 shasum -a 256 -c 替代 sha256sum -c
# 将文件名替换为下载的实际归档名（此处以 linux-amd64 为例）
archive="azure-elastic-scheduler-<commit>-linux-amd64.tar.gz"
sha256sum -c "$archive.sha256"
tar -xzf "$archive"
cd "${archive%.tar.gz}"
./bin/azure-elastic-scheduler --help
```

压缩包自带 CLI、README、LICENSE、设计文档、唯一标准集群模板、Spark 和运行时配置模板、可选 VM 初始化脚本及运行时工具及 BUILD_INFO（构建版本、提交、目标平台、Go 版本）；不打包用户本地配置、密钥、状态或日志。macOS 二进制是 CLI 而非签名的 App。GitHub Actions Artifacts 不是永久 GitHub Releases。

本地默认构建**实际部署包**（不是模板包），可以显式指定目标平台：

```bash
make package TARGET_OS=linux TARGET_ARCH=amd64 VERSION=dev
# 产物位于 dist/
```

部署包保留当前根目录 `cluster.yaml` 和整个本地 `conf/` 的相对路径（排除 `conf/spark.example/`、`conf/runtime.example/`），包含实际 Spark/Hadoop 配置、`conf/runtime/runtime.conf`、SSH 密钥、自定义初始化材料；不含 `cluster.example.yaml`、Spark 配置模板、旧 examples、仓库根目录的环境文件、状态及运行时 staging。打包递归过滤 macOS 的 `.DS_Store`、`._*`、`__MACOSX/`、`.AppleDouble/` 等系统元数据，同时禁用 tar 的扩展属性、ACL 与平台文件标记，避免 Linux 解压出现 `LIBARCHIVE.xattr.com.apple.provenance` 等 PAX 警告；保留正常配置、权限及可执行位，不修改本地文件。缺少实际 YAML、本地 conf 或有效的 `conf/runtime/runtime.conf` 时，打包会在编译前报错。即使只部署已有的运行时，也需复制一次运行时配置模板（不会执行下载）。绝对路径或 conf 之外的自定义文件需自行迁移到包内并修改路径。配置文件中的秘密不会被自动传到 GitHub；部署包本身可能含私钥、keytab 或其他敏感配置，归档及校验文件权限为 0600，解压后的实际配置仅允许所有者访问。请仅通过受控渠道交付给获授权的调度服务器。

CI 仍显式使用 `make package-template`，只收录模板，不收录任何本地配置。需要纯模板包时也可在本地使用该目标。两个目标采用相同命名规则，请通过不同 VERSION 区分部署包及模板包。

## 2. 集群配置（一个 YAML）

目录按职责组织：

```text
cluster.example.yaml           # 版本化的唯一标准集群模板
cluster.yaml                   # 本地真实集群配置（Git 忽略）
conf/
  spark.example/               # 版本化 Spark 配置模板
  runtime.example/runtime.conf # 版本化运行时配置模板
  runtime/runtime.conf         # 本地工作目录、版本、Blob 配置（Git 忽略）
  spark/                       # 本地 Spark/Hadoop 配置（Git 忽略）
  ssh/                         # 本地 SSH 密钥（Git 忽略）
  init/                        # 本地自定义 VM 初始化材料（Git 忽略）
scripts/
  download-runtime.sh          # 下载、校验与解压 JDK/Spark
  upload-runtime.sh            # 封装、使用 AzCopy 上传
  package.sh                   # 本地部署包 / CI 模板包
  lib/runtime-config.sh        # 两个运行时脚本共用的配置解析与工作目录校验
  init/                        # 可选纯 VM 模式的初始化脚本样例
internal/sparkbootstrap/       # CLI 内嵌的 Spark 安装逻辑，无需单独部署
```

新安装时仅从标准模板复制一次，**不要直接修改受 Git 管理的模板**。

```bash
test -e cluster.yaml || cp cluster.example.yaml cluster.yaml
mkdir -p conf/spark conf/ssh conf/init conf/runtime
test -e conf/runtime/runtime.conf || cp conf/runtime.example/runtime.conf conf/runtime/runtime.conf
test -e conf/spark/spark-defaults.conf || cp conf/spark.example/spark-defaults.conf conf/spark/
# 使用专用 SSH 密钥（已有密钥不要覆盖）
test -e conf/ssh/id_ed25519 || ssh-keygen -t ed25519 -N '' -f conf/ssh/id_ed25519
```

将本地 `cluster.yaml` 的订阅、资源组、区域、已有子网、规格、镜像、IP、认证及 SHA256 改为实际值。模板支持 Master/Worker 独立配置，以及纯 VM 或 Blob/SCP 一键 Spark 模式。实际配置文件、`conf/spark/`、`conf/runtime/`、`conf/ssh/`、`conf/init/` 和默认运行时 staging 都不会被后续 Git 拉取覆盖。模板更新后，按需对比 `diff -u cluster.yaml cluster.example.yaml`，手动合并新字段。

### 旧目录一次性迁移（仅旧版已有本地修改时）

旧 `examples/` 已退出 Git 管理。忽略规则不会保护仍在 Git 跟踪中的旧文件，**第一次 pull 前务必备份整个旧目录**。下方以旧 `examples/cluster.yaml` 为例；若实际使用旧 `cluster-spark.yaml` 或其他名字，替换对应源文件。

```bash
# 在旧仓库根目录执行；确认备份成功后再恢复旧 tracked 文件
umask 077
backup="$(mktemp -d "$HOME/aes-config-backup.XXXXXX")"
cp -a examples "$backup/" &&
  git diff --cached --binary -- examples > "$backup/staged.patch" &&
  git diff --binary -- examples > "$backup/worktree.patch" &&
  test -f "$backup/examples/cluster.yaml" &&
  git restore --source=HEAD --staged --worktree -- examples &&
  git pull --ff-only
# pull 成功后把实际配置恢复到新的忽略路径，不覆盖已存在的本地文件
test -e cluster.yaml || cp "$backup/examples/cluster.yaml" cluster.yaml
mkdir -p conf/ssh conf/init
if test -d "$backup/examples/spark-conf" && ! test -e conf/spark; then
    cp -a "$backup/examples/spark-conf" conf/spark
fi
printf '旧配置备份保留在：%s\n' "$backup"
```

相对路径原先以旧 YAML 所在目录为基准，现在以根目录为基准。将自己原先使用的公/私钥（如位于旧目录）复制到 `conf/ssh/`，自定义 init 脚本放到 `conf/init/`；调整 `ssh_public_key_file`、`spark.ssh_private_key_file`、`spark.config_dir` 与可能存在的 `init_script_file/custom_data_file`。如果 `conf/spark/` 还不存在，按新安装步骤创建。保留已有 `name`、Azure scope、角色设置、原状态目录以及销毁清单，不要用空白模板替换已运行的集群配置。

- `name` 为稳定的集群身份，1–45 位小写字母/数字/连字符，字母开头、字母/数字结尾。自动生成 `spark-dev-master-001` 和 `spark-dev-workers-001..NNN`；**不设置** `master.vm.name`、`workers.vm.name` 或 `pool`。
- `master.private_ip` 通过 NIC Static allocation 在 Azure 层绑定；先检查实际子网范围与地址可用性，最终由 Azure 创建请求判定。不得占用 Azure 保留地址或其他资源地址；不可用时拒绝，**不自动换 IP**。删除 Master 的 NIC 后该地址释放，不保证下一次仍空闲。不同并发集群不能共用同一静态 IP。
- Worker 一律动态 IP。工具不创建 VNet、子网、NSG、公网 IP 或网络入站规则。Azure 中国区可用 `cloud: china`。
- `workers.count` 1–100，可由 `--workers N` 或 `--count N`（二选一）覆盖。总 VM 数量为 N+1。
- 各角色 VM 镜像二选一：`image_id`（generalized Linux Managed Image 或 Compute Gallery 的明确版本 ARM ID）；或者 `image_reference`（Azure 官方/无需 Purchase Plan 的 Linux 平台镜像）。拒绝自带数据盘的镜像。磁盘支持 Standard_LRS、StandardSSD_LRS、Premium_LRS；OS 1–4095 GiB，数据盘 1–32767 GiB、LUN 0–63 不重复，实际规格以 Azure 为准。

### Azure 官方平台镜像（Debian 等）

在 `master.vm` 和/或 `workers.vm` 中移除 `image_id`，改用：

```yaml
image_reference:
  publisher: debian
  offer: debian-13
  sku: 13-gen2
  version: latest
```

镜像可独立为 Master、Worker 设置。也可使用 Azure 返回的明确 `x.y.z` 版本（建议固定版本，以确保所有节点一致）。`latest` 在在线创建每台新 VM 时查找当前版本，并将经预检的具体版本传给 Azure；现有 VM 不会自动更新。离线 `plan` 仅显示所配置的引用，不验证区域镜像是否可用。可通过实际 Azure 云和区域查询：

```bash
az vm image show --location <azure.location> --urn debian:debian-13:13-gen2:latest
```

在线检查镜像版本存在、OS 为 Linux、无镜像自带数据盘且无需 Marketplace Purchase Plan；不接受 Marketplace 条款或购买计划。平台镜像接口不提供 OS 源盘容量/专用化状态，OS 盘大小、镜像与 VM 规格/代际兼容性由 Azure 最终校验。镜像目录读取需要订阅相应的读取权限，已有订阅 Reader 即可；不需要额外 Marketplace 写入权限。

官方 Debian 是基础操作系统，通常未安装 Spark/JDK。默认一键模式在 ARM 创建后自动安装运行时；纯 VM 模式则需要自定义镜像或自己的初始化脚本。Ephemeral OS Disk 的配置与预检规则不变。

### 临时系统盘（Ephemeral OS Disk）

示例中 Master 与 Worker 均启用临时系统盘，实际配置可分别设置：

```yaml
os_disk:
  size_gib: 64
  ephemeral: true
  placement: ResourceDisk # CacheDisk / ResourceDisk / NvmeDisk；省略则由 Azure 决定
```

- 使用 Azure `diffDiskSettings.option=Local` + `caching=ReadOnly`，不创建可独立挂载的托管 OS 盘。临时 OS 盘上限 2048 GiB，且本地容量必须容纳镜像及配置的大小；安全类型等附加开销由 Azure 最终校验。支持的 VM 型号和容量以区域实际 SKU 为准。
- 在线创建预检读取 `Microsoft.Compute/skus`，验证 `EphemeralOSDiskSupported` 与选定 placement 的容量；不支持时拒绝创建，不回退到普通系统盘。离线 `plan` 不访问 Azure。
- 系统盘写入非持久化，不支持停止并解除分配再启动；重部署/重建可能丢失系统数据，任务结果应写入外部存储。独立 `data_disks` 仍为托管盘，集群 destroy 时同样删除。
- 若需要普通托管系统盘，设为 `os_disk: {size_gib: 64, sku: Premium_LRS}`（不设置 `ephemeral` 或明确设为 false，不设置 placement）；已有未配置 ephemeral 的 YAML 保持原有语义。
- 销毁以 Azure 返回的实际磁盘类型和附件为准，不依赖当前 YAML。清单标识 `ephemeral_os_disk: true`；随 VM 删除临时 OS 盘，不调用独立托管磁盘删除 API。某些 Azure VM 查询会返回临时盘的逻辑 `managedDisk.id`；必须与归属操作生成的精确 ID 一致、ReadOnly + Delete，且磁盘 GET 明确返回 ResourceNotFound/DiskNotFound，才记为 `ephemeral_os_disk_reference`。删除 VM 前后均复查该引用不存在；如果独立盘真实存在、归属冲突或无法确认不存在，停止且不对该引用发起 DELETE。

[Azure Ephemeral OS Disk 官方说明](https://learn.microsoft.com/azure/virtual-machines/ephemeral-os-disks) · [部署说明](https://learn.microsoft.com/azure/virtual-machines/ephemeral-os-disks-deploy)

### 可选 VM 初始化脚本（仅纯 VM 模式）

默认 `spark` 模式由 CLI 自行下发安装脚本，与自定义 init 字段互斥。需要纯 VM 时，删除整个 `spark` 配置段，每个角色分别任选一种：`init_script_file`、`init_script`（YAML 多行）、`custom_data_file`（兼容原始 cloud-init 材料字段）。原始 `#!` Shell 或 `#cloud-config` 文本，不要预编码 Base64，最多 65,535 字节；路径相对于集群 YAML 所在目录。

创建 Master 后，从身份已核验的 NIC 获取实际私网 IP；Worker 的初始化材料自动替换两个**字面占位符**：

```bash
{{MASTER_IP}}    # 例如 10.20.1.10
{{MASTER_URL}}   # 例如 spark://10.20.1.10:7077
```

参考 [Master 初始化](scripts/init/master.sh)、[Worker 初始化](scripts/init/worker.sh)、[基础 Shell](scripts/init/vm-bootstrap.sh) 和 [cloud-config](scripts/init/cloud-init.yaml)。复制所需脚本到本地 `conf/init/` 再修改，并将 YAML 指向该路径。Master/Worker 样例假定 `/opt/spark` 已安装 Spark、JDK/Python 版本一致、`azureuser` 具有相应目录访问权的样例；由 cloud-init 作为 root 执行并以指定用户启动 Spark。请按实际镜像调整用户、路径、Spark 资源参数及日志存储。若密钥/身份需要配置，不可把 token、密码、私钥放进 YAML 或 custom data。

**ARM provisioning 成功 != cloud-init 成功 != Spark Worker 注册完成。** 纯 VM 模式不判断业务就绪；一键模式以实际 ALIVE Worker 检查为准。用户提交作业前须通过私网核实 Master 服务与所有预期 Worker 处于 ALIVE（例如登录 Master 查看 `http://<master-ip>:8080`）；检查 `sudo cloud-init status --wait`、`/var/log/cloud-init-output.log` 及日志。Spark RPC、Driver、Executor 的双向通信需在私有网络和 NSG 中单独配置；不要暴露公网。工具不自动提交作业或进行作业编排。

### 认证（三选一）

```yaml
# A. 已经 az login
auth:
  type: azure_cli
```

```yaml
# B. SP（环境变量仅存于运行环境，不写明文）
auth:
  type: service_principal
  tenant_id: "<tenant UUID>"
  client_id: "<client UUID>"
  client_secret_env: AZURE_CLIENT_SECRET
```

```yaml
# C. 托管标识（调度机自身的身份，不自动授予新建 VM）
auth:
  type: managed_identity
  # client_id: "<user-assigned identity client UUID>"
```

选择 CLI 时先按实际云执行 `az cloud set --name AzureCloud` 或 `AzureChinaCloud`，登录正确租户并选择订阅。不混用云环境；程序不会回退到另一种认证。SP 密钥由受控环境变量或密钥管理系统注入，纯离线 validate/plan 不读取真实凭据。

## 3. 标准 CLI

```bash
# 离线校验（需准备 SSH 公钥及所选模式的本地配置）
./bin/azure-elastic-scheduler validate --config cluster.yaml

# 离线预览；1 Master + 5 Workers
./bin/azure-elastic-scheduler plan --config cluster.yaml --workers 5
./bin/azure-elastic-scheduler create --config cluster.yaml --workers 5 --dry-run

# 用户明确触发创建（产生费用；确保单写者）
./bin/azure-elastic-scheduler create --config cluster.yaml --workers 5 --yes --ack-single-writer

# 查询（默认 table）；JSON 兼容原有结构，CSV/TSV 便于导出
./bin/azure-elastic-scheduler status --config cluster.yaml
./bin/azure-elastic-scheduler status --config cluster.yaml -o json
./bin/azure-elastic-scheduler status --config cluster.yaml --output csv
./bin/azure-elastic-scheduler status --config cluster.yaml -o tsv
```

`create` 先预检两个角色的归属和创建材料，然后创建或确认 Master，再获取实际 IP、渲染 Worker 材料并补齐 Worker。现有明确归属 Azure VM 不改规格、不重跑 cloud-init、不自动开机；一键 Spark 模式在确认 VM 后继续 guest 阶段检查；更小数量不会隐式缩容，检测到多余 VM 时拒绝。发现 Worker 存在但 Master 丢失或静态 Master IP 不一致，停止并要求人工核实，不猜测旧 Worker 属于新 Master。Master 创建成功且已核实实际私网地址后，Worker 并行按批创建，默认每批最多 5 台，可通过 `--parallelism N`（1–20）覆盖；`--parallelism 1` 恢复串行。安装运行时、SCP 配置、启动 Worker 同样按批并行，每一阶段先处理 Master，启动时等待 Master 真正 ALIVE。每批中已经开始的操作会等待返回（全局超时仍有效），任一失败均不再启动下一批或下一阶段，保留恢复日志及可能已创建资产，不自动删除。不创建公网 IP。

`status` 是 ARM 实际清单及实例状态，而不是 Spark 任务/Worker 服务状态。Master 地址查自经过归属校验的 NIC。分页/逐机读取异常返回 partial、非零退出，列表不完整时总数为 null，不能把空输出视为不存在。默认表格显示实际发现、运行/停止/未知计数和 VM 明细；`-o json` 保留旧 JSON 结构，`-o csv` / `-o tsv` 的 `record_type=pool` 行为各角色汇总，`record_type=vm` 行为实例明细（即使无 VM 或清单不完整也保留汇总；未知总数为空而非 0）。所有格式的 partial 状态仍保留并返回非零错误，日志仍在 stderr。使用同一个 `cluster.yaml` 执行 `status` 或 `destroy`；这两个命令不会读取原镜像、公钥、Spark 配置或初始化文件。

## 4. 手动销毁整个集群（交互确认或显式两阶段）

**只有用户确认所有作业已结束、日志和输出已持久化且完成备份/排空后，才能执行。** 该操作将永久删除受管 VM 及已证明独占的 OS/数据盘、NIC；不会停止派单、处理 Spark 作业、自动备份或回收未知残留。不删除共享镜像、VNet、子网、公网 IP 或外部附属资源。

```bash
# 在线只读预览，默认不写入本地状态目录
./bin/azure-elastic-scheduler destroy --config cluster.yaml --dry-run

# 保存一份新的、包含两个角色的可审阅清单
./bin/azure-elastic-scheduler destroy --config cluster.yaml --plan-out destroy-plan.json

# 审阅 Worker/Master 的 VM IDs、unique IDs、独占磁盘/NIC IDs、回收顺序及 SHA256
# 可用 dry-run 重新验证清单中的身份是否仍与 Azure 一致
./bin/azure-elastic-scheduler destroy --config cluster.yaml --apply-plan destroy-plan.json --dry-run

# 用户确认所有 Spark 任务均已完成，手动应用清单
./bin/azure-elastic-scheduler destroy --config cluster.yaml \
  --apply-plan destroy-plan.json --yes --ack-no-drain --ack-single-writer \
  --confirm-delete "<审阅后的顶层 sha256>"
```

- `destroy` 无默认实际删除行为；需 `--apply-plan`、准确的顶层摘要、`--yes`、`--ack-no-drain`、`--ack-single-writer`。
- 删除前同时重读两个角色清单，改变即拒绝；先按高编号选取 Worker 并发批次（默认 5，`--parallelism N` 可设 1–20），各批内完成先后不保证；所有 Worker 及其独占资源成功回收后才删除 Master。每台 VM 删除后确认不存在，才另行删除其独占磁盘/NIC，并验证不存在。恢复日志写入串行化，每个请求之前持久化准确身份/状态。失败时等待当前批次已开始的操作返回，停止后续批次及 Master 删除，保留 pending journal；重新运行前按实际资源和日志核对。升级后请重新生成并审核旧销毁清单（清单警告语义已更新）。
- 新的 v2 资产在 VM/NIC 上带有 `aes-cluster`、`aes-role` 和原有 `aes-pool`、`aes-slot`、`aes-operation` 等归属标签。缺失或冲突时拒绝接管/删除。标签只作归属元数据，不是安全授权边界；不可手工造标签。Azure API 没有本实现可用的条件 DELETE，仍须外部单写者窗口。
- 操作锁/持久 recovery journal 位于 `--state-dir`、`$XDG_STATE_HOME/azure-elastic-scheduler` 或 `~/.local/state/azure-elastic-scheduler`，跨同云/订阅/RG 的本工具写操作串行。失败、进程崩溃、超时或不确定删除时保留 pending 状态；按日志与 Azure 实际资源核对，未确认无在途操作前不得盲目重试、换 state-dir 或删锁。两角色删除不是原子事务。

另可使用 `destroy --config cluster.yaml --execute --yes --ack-single-writer --ack-no-drain`，单次运行保存并展示清单，输入集群名后确认销毁。

## 5. 权限与验证

目标资源组需 VM、NIC、磁盘读写/删除权限，子网读取与 join，源镜像读取/使用。临时 OS 盘还需订阅级 `Microsoft.Compute/skus/read`；静态 IP 还需读取子网及虚拟网络 IP 可用性查询权限；实时分配仍以 Azure 为准。最小权限按实际作用域授权，不默认使用 Owner。程序只通过所选身份访问 Azure。所有正常结果在 stdout（status 可选 table/json/csv/tsv，其余 JSON）；日志在 stderr，支持 `--log-level debug|info|warn|error`、`--log-format text|json`，不会输出凭据、SSH 公钥、初始化正文或 HTTP body。`--timeout` 是整个命令期限，默认 60m。

本仓库的测试使用本地验证与模拟 Azure SDK 传输；不代表真实 Spark 镜像运行、各区域配额/静态 IP 或 Azure 租户权限已验证。建议先用真实 TEST 环境创建 1 Master + 2 Worker、确认注册、提交并完成一项测试作业，再手动销毁并核对 VM/磁盘/NIC 全部不存在。

[Azure 自定义数据](https://learn.microsoft.com/en-us/azure/virtual-machines/custom-data) · [Azure 私网 IP](https://learn.microsoft.com/en-us/azure/virtual-network/private-ip-addresses) · [Spark Standalone](https://spark.apache.org/docs/latest/spark-standalone.html)

## 一键 Spark 集群（Debian 13 / Linux x86_64）

标准模板默认启用 `spark`；旧 v2 配置需移除两角色的 `init_script_file`、`init_script`、`custom_data_file`，再加入模板的 `spark` 段。未配置 `spark` 时保留原纯基础设施模式。此模式不进行 Spark 作业编排。

1. 先配置下文的 `conf/runtime/runtime.conf`，按需下载或重复解压、定制 Spark JAR、封装并上传到私有 Blob，填入最终 SHA256。脚本支持 Microsoft OpenJDK 17 与 Spark 3.5.x Hadoop 3/Scala 2.12 的 Linux amd64 发行包（默认 Spark 3.5.0）；更高主版本需要单独兼容性验证。Spark 3.5.0 本身是老版本，需评估补丁风险。
2. 配置 `spark.config_dir: conf/spark`（相对 YAML 或绝对路径），放入自己的 `core-site.xml`、`hdfs-site.xml`、`hive-site.xml`、`spark-defaults.conf`、`spark-env.sh` 等平面普通文件；不要提交生产配置和密钥。`spark-env.sh` 不应覆盖 CLI 约定的 JAVA_HOME、SPARK_HOME、SPARK_PID_DIR、SPARK_IDENT_STRING 和 Master RPC/UI 端口。提供两个角色公共 SSH 公钥匹配的本地专用无口令私钥（0600），节点管理员需支持 `sudo -n`，不要开放 root SSH。
3. 在运行 `install` 或 `create` 前，将两个仅限单 Blob、短效只读 HTTPS SAS URL 设置为 `AES_JAVA_BLOB_URL`、`AES_SPARK_BLOB_URL` 环境变量。不要提交到 Git、写入 YAML 或命令历史。CLI 经 SSH stdin 将地址交给节点下载，不放入 ARM custom data、计划或输出。要求节点能访问 Blob、调度机能访问节点私网 SSH、各节点互通 Spark 端口。若不允许 TOFU，预先验证并登记 VM 的 SSH host key；默认示例显式接受首次连接，之后拒绝变化。known-hosts 文件在 `--state-dir` 下，以 scope key 命名，host alias 为 `aes-` 加 SHA256(ARM ID + NUL + VM unique ID)。仅在受信私网使用 TOFU，首连仍不具备独立主机身份验证。受信用户才可访问 Spark RPC/UI，Spark 认证/网络 ACL 由部署者配置。

```bash
# 一键：准备 1 Master + 3 Worker、等待 cloud-init、下载校验、SCP、启动、验证 ALIVE
azure-elastic-scheduler create --config cluster.yaml --workers 3 --parallelism 5 --yes --ack-single-writer

# 或者链式分阶段（每个命令独立、前置失败即停止；部分目录移动失败需检查 guest 并修复或审阅后销毁再创建；保持同一配置、worker 数与 state-dir）
C=cluster.yaml
azure-elastic-scheduler provision --config "$C" --workers 3 --yes --ack-single-writer &&
azure-elastic-scheduler install --config "$C" --workers 3 --yes --ack-single-writer &&
azure-elastic-scheduler configure --config "$C" --workers 3 --yes --ack-single-writer &&
azure-elastic-scheduler start --config "$C" --workers 3 --yes --ack-single-writer &&
azure-elastic-scheduler verify --config "$C" --workers 3

# ARM 实例状态仍可独立查询；verify 通过 Master JSON 验证实际注册的 Worker IP 集合
azure-elastic-scheduler status --config "$C"
# 所有 Spark 任务结束且结果已外部持久化后，手动销毁。
azure-elastic-scheduler destroy --config "$C" --parallelism 5 --execute --yes --ack-single-writer --ack-no-drain
```

`destroy --execute` 单次调用保存并展示新清单，要求输入集群名，确认后重新校验身份、磁盘、网卡，按 Worker 批次 → Master 销毁。旧的 `--plan-out` / `--apply-plan` 流程仍然有效。CLI 不会自发销毁失败的创建。分阶段/全流程均不自动回收、重启、覆盖已有不同指纹的运行时或配置；如果 guest 阶段失败，看 `/var/log/spark-init.log` 及 Spark 日志，在相同状态目录继续指定阶段。ARM 不确定失败仍保留原恢复 journal 并阻止后续写操作。JDK/Spark 解包固定到 `/opt/java` 和 `/opt/spark`；root 安装并管理启动，默认使用无登录权限的 spark 服务账户运行 JVM/Executor（`spark.run_as_root: true` 可显式使用 root，仅适用于完全受信单租户；提交的 Spark 代码会继承 Worker 身份，root Worker 意味着任意提交代码以 root 执行）。共享服务账户不是多租户安全隔离，需限制受信提交者，禁用未使用的 REST 提交接口。环境写入 `/etc/profile.d/spark.sh`。实际 Spark 可用性只在所有指定 Worker ALIVE 后报告；不代表 Hadoop/Job 作业或网络 ACL 已验收。Ephemeral OS Disk 不持久化任务结果。`verify` 是实际联机检查，不执行作业。`status` 不连接 guest。包文件必须来自自己可信的构建，SHA256 不证明来源真实性。下载脚本的签名/发布渠道可另外核实。

### 运行时配置、缓存、封装与上传

从模板复制一次（已有本地配置不要覆盖）：

```bash
mkdir -p conf/runtime
test -e conf/runtime/runtime.conf || cp conf/runtime.example/runtime.conf conf/runtime/runtime.conf
```

编辑 `conf/runtime/runtime.conf`，例如：

```ini
STAGE_DIR=../../spark-runtime-stage
JDK_VERSION=17.0.21.1-1
SPARK_VERSION=3.5.0
SPARK_REVISION=v1
AZURE_CLOUD=china
AUTH_MODE=sas
STORAGE_ACCOUNT=yourstorageaccount
STORAGE_CONTAINER=runtime
```

该文件使用字面 `KEY=value`（不要加引号或 shell 表达式）；相对 `STAGE_DIR` 以配置文件所在目录为基准，不受执行目录影响，支持绝对路径及带空格路径。默认保留原来的仓库根目录 `spark-runtime-stage/`（Git 忽略），也可用被忽略的 `runtime-workspaces/` 或仓库外专用目录。禁止把工作目录放进 conf、代码或 dist；自定义仓库内其他路径需自行设 Git 忽略。Key 或 SAS token 均不写配置文件，由环境变量或私密提示输入。没有 AUTH_MODE 时默认 sas；旧配置中的 SAS_TTL_HOURS 忽略。

```text
<STAGE_DIR>/
  downloads/    # 原始版本化官方压缩包及校验文件
  java/         # 可用的工作树
  spark/        # 在 jars/ 内自行定制
  backups/      # 每次成功重置前的旧工作树（包含定制 JAR）
  artifacts/    # 版本化、不可覆盖的发布压缩包
```

```bash
# 下载缺失版本；命中且校验通过的缓存不联网。每次重新解压，替换工作树。
bash scripts/download-runtime.sh

# 定制 STAGE_DIR/spark/jars/，然后任选一条路径：
# A. 分别打包与上传（打包不需要 Azure CLI、AzCopy 或密钥）
bash scripts/upload-runtime.sh package &&
bash scripts/upload-runtime.sh upload

# B. 已完成定制，一键打包并上传
bash scripts/upload-runtime.sh publish

# 安装前，通过私密输入提供已有的节点下载 URL（上传脚本不生成 SAS）。
read -rs -p 'Java Blob URL: ' AES_JAVA_BLOB_URL; echo
read -rs -p 'Spark Blob URL: ' AES_SPARK_BLOB_URL; echo
export AES_JAVA_BLOB_URL AES_SPARK_BLOB_URL
```

重复执行 download 时，已有官方包和 sidecar 会重新核验哈希，若有效则零下载；缺失或校验失败才重新获取，变更 Spark 版本不重下相同 JDK。两套新目录均解压并检查通过才迁移旧工作树至 `backups/reset.*` 并替换；正常失败/中断尽力回滚，保留可恢复备份，不主动清理旧缓存或备份。强制终止后核对工作树及备份再处理残留 `.runtime.lock`。**download 是重置操作**，不会把上次的自定义 JAR 混进新 Spark，日常发布已定制目录仅运行 package/publish。建议把定制 JAR/版本清单独立保存，定期按需清理不再需要的旧备份。

所有运行时阶段统一读取实际配置；如需多套环境，选用 `--config /path/to/runtime.conf`（放在脚本名称之后、子命令之前）或 `RUNTIME_CONFIG`。旧位置参数及旧版本/云环境变量覆盖仍兼容，但推荐只修改配置，避免封装与上传选错版本。旧工作树没有版本标记时，仅兼容原脚本默认版本并提示先确认；新下载会写入版本标记，打包发现基础版本不一致即拒绝。

`package` / `publish` 使用 GNU tar 和 gzip 确定性打包两个目录，保留原始 `java/`、`spark/` 内容和文件模式（递归排除 macOS 系统元数据）；本地包放到 `<STAGE_DIR>/artifacts/jdk-<jdk-version>-spark-<spark-version>-<revision>/`，不同内容拒绝覆盖，失败后可用相同版本重试。修改 Spark JAR 时先递增配置中的 SPARK_REVISION；Java 的远端路径只由 JDK 版本标识，同一 JDK 版本应保持原始 Java 包不变，不能靠 Spark revision 覆盖不同 Java 包。macOS 使用 Homebrew GNU tar（`gtar`），Linux 使用 GNU tar。确认定制目录不含生产配置、密钥和 keytab。

默认中国区，全球区在运行时配置内设置 `AZURE_CLOUD=public`。上传仅依赖 Bash、AzCopy v10 与系统 SHA256 工具，不需要 Python、Azure CLI 或 az login。默认对象路径为 `runtime/jdk/17.0.21.1-1/linux-amd64/java.tar.gz` 和 `runtime/spark/3.5.0/v1/linux-amd64/spark.tar.gz`，容器须预先存在。AzCopy 使用 `--overwrite=false` 跳过已经存在的对象；不再额外查询远端属性或签发 SAS。所有传输成功后输出**本地** SHA256 供 YAML 使用；若 AzCopy 跳过已有对象，须确认其内容对应当前版本，不同内容应另建版本。节点安装时仍校验实际下载内容的 SHA256。请在受信终端执行，不要开启 shell tracing、把 SAS 记录到配置或共享日志。

#### Blob 认证方式

- **`AUTH_MODE=sas`（默认）**：适用于普通 Blob 或 ADLS Gen2，执行 `bash scripts/upload-runtime.sh upload` 后按提示输入已获取的 SAS token，或私密注入 `AZURE_STORAGE_SAS_TOKEN`（可带前导 `?`，不含完整 URL）。脚本原样传递 SAS 给 AzCopy，同一 token 需允许两个目标对象上传（建议容器级 rcw）。脚本不修改 SAS 权限或有效期。
- **`AUTH_MODE=key`**：仅适用于启用分层命名空间 (HNS) 的 ADLS Gen2 存储账户，使 Shared Key 认证可用。执行同一命令后私密输入 Storage Account Key，或注入 `AZURE_STORAGE_KEY`；脚本直接向 AzCopy 提供 `ACCOUNT_NAME` / `ACCOUNT_KEY`，使用 DFS endpoint 和 `LocalBlobFS`。AzCopy v10 的 [普通 Blob 不支持原生 Shared Key](https://github.com/Azure/azure-storage-azcopy#supported-operations)，DFS Shared Key 也已标记弃用；普通 Blob 请使用 SAS，未来 AzCopy 移除该方式后 Key 模式同样需改用 SAS。
- 可临时设置 `AZURE_STORAGE_AUTH_MODE=sas` 或 `key` 覆盖当前配置。中国区 endpoint 为 `*.blob.core.chinacloudapi.cn`（SAS）或 `*.dfs.core.chinacloudapi.cn`（Key），全球区为 `*.core.windows.net`。
- 不再提供 `sas` 子命令。节点下载由现有 `AES_JAVA_BLOB_URL` / `AES_SPARK_BLOB_URL` 提供预先取得的 HTTPS 下载地址；上传 Key 或 SAS 不会自动下发到节点。建议下载 URL 仅含读取权限，按需自行管理，不写入 Git 或部署包。
