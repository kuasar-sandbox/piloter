# 在 Kubernetes 上运行独立 Worker

按照 [安装步骤](../README.md) 加载两个镜像并安装。`pilot-system` 部署两个 `pilot-ctl operator` 副本，共同处理准入请求，由 Lease 选出的主副本协调 Worker。`research` 是样例工作命名空间，可用 `PILOT_NAMESPACE` 改名。每台 Worker 都有独立的 Conductor、Proxy、运行池、数据卷和凭据。工作负载只发往选定的 Worker。多副本不提供跨 Worker 调度、数据复制或自动迁移。

## 可选的受管 KVM 运行环境

默认部署沿用原有特权模式。[受管模式](managed-workers.md)使用单独的[节点插件](device-plugin.md)、固定的 Localhost 策略和非特权标志，仍需受信的基础设施节点。启用前请部署集群准入策略、检查设备和节点标签，并先验证一台独立的测试 Worker。不要在业务节点上直接覆盖同名策略文件。

每个新 Pod 都需要验收，包括故障重建。出现 `QualificationRequired` 时使用已配置测试模板的可信运维身份运行 `python3 config/node/qualify.py --namespace research --worker lab-0 --user root`，按实际情况替换命名空间、Worker 和访客账号。检查失败时保持现场，确认原因后再重试或回退。验收不能替代人工退役和新数据代次的初始化确认。请先安排自动化验收或值守，再切换生产组。

## 安装前检查

- 使用可信的 Linux amd64 节点。检查 `/dev/kvm`、`/dev/net/tun`、cgroup v2、内核 BPF、桥接 CNI、可用的文件系统卷及特权容器权限。配置 `spec.template.spec.nodeSelector` 将 Worker 限定在具备这些能力的节点。可在同一节点上调度多台。
- 仅授权可信维护人员写 WorkerSet。其默认模板会生成特权容器。限制对工作命名空间的 Pod 创建、exec、Secret、PVC、Role、ServiceAccount 和准入配置的访问。控制器需要访问 Pod TCP 9444。只允许 API Server 访问准入端口，并限制管理流量。每台 Pod 使用独立的 TLS 凭据、令牌和 UID 校验。
- 安装程序依赖 kubectl、OpenSSL 和能安装 CRD、RBAC、ValidatingWebhookConfiguration 的身份。安装器部署两份准入服务，使用 Lease 选出唯一协调者。准入证书剩余 30 天时，控制器先发布双信任链，确认发布满两分钟后切换服务密钥，继续保留旧信任 24 小时。每台 Worker 的管理凭据在到期前 30 天开始逐台维护更换。若仍有沙箱或构建阻塞排空，需在过期前安排维护。
- 两个准入副本均不可用时，受保护对象操作、受管命名空间内的 Pod 驱逐及挂载 PVC 的 Pod 创建会失败。无关 Service、普通 ConfigMap 和不挂载 PVC 的普通 Pod 可继续写入。
- 选择支持真实文件锁和持久化写入的独占文件系统卷。示例依赖默认 StorageClass，也可填写 `spec.volumeClaimTemplate.spec.storageClassName`。本地卷应绑定到具体节点，建议 WaitForFirstConsumer 和 Retain。不要在多台 Worker 之间复用数据目录。

## 规格和站点配置

`spec.image` 与 `spec.template.spec.containers[name=worker].image` 可省略。优先用摘要，标签由 operator 匿名查询并记录摘要，私有镜像应指定摘要并配置 Pod 拉取凭据。安装包将 Worker 和 Operator 绑定到 `config/images.env` 的摘要，内网仓库可使用同一摘要。额外验证过的 Worker 完整镜像引用可通过 `COMPATIBLE_WORKER_IMAGES` 传入安装脚本，多项用逗号分隔。安装程序保留上一版 Worker 的兼容摘要。兼容列表只认可启动和维护协议，镜像摘要变化仍要换空卷。修改安装默认镜像不会滚动既有 WorkerSet。资源按 requests、limits 和资源名称逐项合并，同一字段的不同显式值报错。模板省略时自动生成系统容器、探针、最小读 Pod 权限、临时目录、运行配置及数据卷。

仅给出限额时请求值取相同值。默认每台 8 核、24 GiB，保留 1 核和 4 GiB。示例每台请求 4 核、8 GiB，默认沙箱预算为 3 核、4 GiB。可以在 Deployment 上设置 `--reserve-cpu`、`--reserve-memory`。额外开启 Egress 或 Builder 前测量系统服务、VPP、构建和缓存的峰值并增大预算与预留。站点自定义资源池不能超过净预算。每组首次成功发布会冻结安装默认值。仅修改 Deployment 默认配置不会改写已有修订。

`pilot-site` ConfigMap 提供非敏感输入。每组可用 `spec.configMapRef.name` 替换，另用 `spec.secretRef.name` 选择标有 `pilot.kuasar-sandbox.io/site=true` 的同命名空间 Secret。显式选择的文件优先于安装默认值。同一优先级的文件名不能重复。支持 `manifest.yaml`、`conductor.yaml`、`proxy.yaml`、`vswitch.yaml` 和 `telemetry.yaml`。含密钥的文件仅放入 Secret。不要在 WorkerSet 模板中明文填入凭据。必需的 `manifest.yaml` 可放在任一来源。站点内容改变时重新生成修订，最高序号先替换。ControllerRevision 保存镜像和行为摘要，引用不可变 Secret 中的模板、默认值和站点文件。请单独备份原始输入。

自定义 Pod 模板内的辅助容器、初始化容器以及镜像卷须指定镜像摘要。通过环境变量或卷引用的 ConfigMap 和 Secret 必须存在、设为不可变并保留原 UID。修改内容时新建对象并更新引用。附加持久卷和无法固定版本的投射源会被拒绝。站点文件由控制器按修订保存快照，允许更新输入源。

数据库固定为 `/var/lib/node-infra/sandbox/node-ctl.db`，管理套接字固定为 `/run/sandbox/node-ctl.socket`。禁止站点改写数据库身份、独立模式或密钥。模板字段拼写及各序号展开结果由准入校验。派发前先评估全组受影响的序号，对候选 Pod、运行时 Secret、Service、HTTPRoute 和所需新卷执行 API Server dry-run。临时名称的 dry-run 可能占用配额校验中的一个额外 Pod 名额。配额刚好用满时先调整可用余量。镜像拉取、调度和挂载仍需在目标节点验证。

## 业务验证

推荐使用[两台 Worker 快速开始](quickstart_zh.md)完成凭据注册、Bundle 验证和业务回归。其中也包含私有站点示例。

使用 [node-ctl 独立模式凭据流程](https://github.com/kuasar-sandbox/orchestrator/blob/b9592dbc84429da3486286e5e12879051395d6cb/docs/node_zh.md) 准备匹配模板的内容根密钥、API_SECRET 和 E2B_API_KEY。每台 Worker 都要装入获授权的凭据对。以下示例从本地受控环境读取两个变量，关闭命令回显。

```sh
set +x
: "${API_SECRET:?}" "${MK:?}"
printf '%s\n%s\n' "$API_SECRET" "$MK" | kubectl -n research exec -i lab-0 -c worker -- sh -ec '
  read -r API_SECRET
  read -r MANIFEST_KEY
  export API_SECRET MANIFEST_KEY
  /opt/node-infra/bin/node-ctl manifest-key add >/dev/null'
```

使用已有 E2B 模板时，保证引用位置和内容密钥匹配。示例站点的 Bundle 目录按位置名 SHA-256 的前两字节分两级组织。下面将已准备的单文件 Bundle 放入空位置，`LOCATION` 对应制品引用的 location。相同模板需要在各 Worker 可读。涉及多层或多位置的模板要备齐全部依赖。

```sh
: "${LOCATION:?}" "${BUNDLE:?}"
case "$LOCATION" in *[!A-Za-z0-9_-]*) exit 1;; esac
hash=$(printf %s "$LOCATION" | sha256sum | cut -c1-4)
dest=/var/lib/node-infra/locations/$(echo "$hash" | cut -c1-2)/$(echo "$hash" | cut -c3-4)/$LOCATION
kubectl -n research exec lab-0 -c worker -- mkdir -p "$dest"
kubectl -n research cp -c worker "$BUNDLE" "lab-0:$dest/$(basename "$BUNDLE")"
```

按首页启动 port-forward，再运行 `test/sandbox.py`。若模板内没有 user 账号，指定可用账号。Create 返回 ID 后还要执行命令以确认虚机启动成功。启动失败时先看 `journalctl -u node-conductor` 和 `sandbox-ctl` 日志。对外提供服务前配置 TLS、访问控制和 [Gateway](../examples/gateway-install/README.md)。

小规格测试时，4 GiB 的净池可能被一次默认沙箱预留耗尽。原生压力保护在释放后还会等待稳定窗口，期间可能返回 HTTP 503 和 `node resources temporarily unavailable`。核对 Conductor 的 `node pressure state` 日志和剩余配额，再增大预算或降低单个沙箱规格。测试脚本只对同一已知 ID 的恢复请求遇到该错误时有限重试。不要在创建结果不确定时盲目重复创建。

## 路由与出站

默认每台生成两个无头 Service，分别指向 3000 和 3001。若需要 API 端口转换，可在新建时使用下面的模板。省略 clusterIP 后自动选择虚拟 IP。无头与普通 Service 互换时，控制器逐台排空、替换 Pod，并重建相应 Service。

```yaml
spec:
  api:
    serviceTemplate:
      spec:
        ports:
        - {name: api, port: 8080, targetPort: 3000}
```

Worker 的 `Ready` 表示本地服务可用。`Available` 要求 API 和 Proxy 都有对应本次 Pod UID、地址和端口的就绪后端。WorkerSet 的 `readyReplicas` 统计在服实例。`GatewayReady` 独立核对 HTTPRoute 的父级、当前代际及 EndpointSlice 目标。DNS、证书、外部网络及应用层访问由实际客户端探测。控制器先发布精确 API 域名，再开放通配 Proxy。外部同域冲突会阻止发布。

## 出站与构建

先按实测配置资源预留，再将 [egress.yaml](../examples/egress.yaml) 作为合并补丁。样例默认拒绝，按 Connector 的原生 ACL 规则显式批准需要的流量。首次打开或关闭本地 Egress 会替换 Pod。后续规则变动在原有链路上加载。核对 `EgressReady` 以及 `status.egress.appliedAreasRevision` 是否等于组的 `status.areasRevision`。出现失败时先恢复上一版通过验证的策略，再确认实际网络路径。不要将一次配置提交当作策略已生效。

原生构建要求 Builder 具有可用的磁盘差分模板、制品存储、镜像仓库网络、DNS 和凭据。参考 [原生 Build](https://github.com/kuasar-sandbox/orchestrator/blob/b9592dbc84429da3486286e5e12879051395d6cb/docs/node-build.md) 与 [回归脚本](../test/native_builder.py)。纯镜像、沙箱和快照由 orchestrator 继续处理，成功后保存完整模板 ID。单独跟踪 [阶段 A 外部导入](https://github.com/kuasar-sandbox/orchestrator/issues/676)。

## 观测与故障定位

```sh
kubectl -n pilot-system get lease pilot-operator
kubectl -n research get events --sort-by=.metadata.creationTimestamp
kubectl -n research get workerset,worker -o yaml
kubectl -n pilot-system get endpointslice -l kubernetes.io/service-name=pilot-metrics
```

Prometheus 按 Pod 抓取 9090 端口的 `/metrics`。限制该端口仅供内部监控。检查 `pilot_leader` 的总和及主副本的 `pilot_last_sync_timestamp_seconds`、`pilot_set_errors_total` 和 `pilot_worker_condition`。持续没有主副本时，检查 Lease、证书、RBAC 和准入配置。控制器每轮读取最新对象，默认完成一轮后等待五秒。结合 `pilot_kubernetes_requests_total` 和 `pilot_kubernetes_throttled_total` 查看集群请求量和 HTTP 429 次数。全量恢复与大规模负载需要结合目标 API Server 的限流实测。

| 现象 | 处理 |
| --- | --- |
| WorkerSet 出现 InvalidSpec 或 Blocked | 查对应字段、镜像摘要、站点输入、dry-run 拒绝原因，修正后确认新 generation |
| Worker 处于 WaitingForBackend | 核对两份 Service 的选择器、端口和 EndpointSlice 的目标 Pod UID |
| Ready 但创建沙箱返回 503 | 检查 Conductor 默认池、启动预留及当前压力，避免将容量不足误判为进程故障 |
| Draining、SealBlocked 或 CredentialsExpiring | 核对在途沙箱、构建和导出，安排有界维护窗口 |
| RecoveryBlocked | 先隔离旧写入者并核实原始执行和卷身份，禁止直接清除保护字段 |

## 更新与维护

每个稳定 Worker 完整执行一份不可变修订。WorkerSet 负责全组预检和逐台派发，Worker 负责资源差异、动作和回执。查看组的 `status.activeWorker` 及该 Worker 的 `status.update`，核对源修订、目标、原 Pod UID、数据代次、资源动作、操作 ID 和阶段。出现阻塞时先修复当前实例。单台部署重建时需要停机窗口。

首次建组可以并行创建。已有稳定修订的组扩容时，每增加一台都要先复核已在服成员及两条入口。缩容会取消范围外从未获准运行的尝试。撤回未确认的退役保留原维护停机状态，需要显式解除维护才能恢复。保留成员解除维护后可在原修订恢复，正在等待同伴的缩容无需撤销。

| 变更 | 处理 |
| --- | --- |
| 已开启的出站策略、支持在线修改的入口元数据 | 产生新修订，保留 Pod，核实加载或写入结果 |
| 资源、原生启动配置、调度约束、入口规格、启停本地出站 | 普通排空，同镜像原代重建 Pod |
| 管理凭据到期前 30 日内续期 | 普通排空，保留修订及数据代次，换 Pod 和管理凭据 |
| Worker 镜像摘要或卷模板变化 | 逐台人工退役，新建空卷、数据库密钥和绑定，人工验收初始化 |
| 缩容 | 从最高序号逐台人工退役，保留原代数据，重新扩容使用新 Worker 和空卷 |

### 采用新版 Helper

升级 Operator 后，已有冻结默认值的组仍使用已选定的 Helper。要启用新版本的目录身份检查，请先单独将 `spec.helperImage` 设为当前安装的 `--helper-image` 完整摘要引用。控制器只接受当前安装值或组已固定的值。更换 Helper 产生新修订，通过普通排空逐台更换 Pod 并沿用原数据代次。整组完成验证前，清除该字段并还原其他配置可请求回退到上次确认的修订。组的 `status.currentRevision` 更新后，清除该字段仍保留新 Helper。核对所有 Pod 的 `pilot-install` 镜像并等待组更新完成，再开始其他升级。原始未冻结的旧版组按下文的接管流程处理。

### 普通排空

存量 Worker 的旧版 Helper 与当前摘要不同时，首次接管将等待手动排空，完成同版受控换 Pod 后才确认新修订。旧配置或绑定无法核实时须先人工恢复。

普通排空关闭新业务准入，等待在途沙箱、构建和写入结束。暂停沙箱及其他本地状态可留在原代。默认 `spec.updateStrategy.drainPolicy` 为 `Automatic`。设为 `Manual` 时，在 `WaitingForDrain` 阶段执行下一节的 `drain` 命令即可。控制器随后封闭写入、停机并核验退出。

临时停机请使用维护。等到 Ready 条件的原因为 `Maintenance` 且原执行已退出、存储已释放，再进行[离线备份与演练](recovery_zh.md)。

```sh
kubectl -n research annotate worker/lab-0 pilot.kuasar-sandbox.io/maintenance=true
kubectl -n research get worker/lab-0 -o yaml
```

关闭全部离线挂载后，移除标记即可在原代恢复。

```sh
kubectl -n research annotate worker/lab-0 pilot.kuasar-sandbox.io/maintenance-
```

### 完整排空与退役

退役意味着永久解除旧代的业务归属。普通排空策略不能授权退役。准备独立归档、业务转移和新节点初始化所需材料，明确哪些本地对象可放弃。停止旧执行前检查空间余量，升级期间原卷与新卷并存。

1. 单独提交缩容或配置变更。使用与 Operator 版本匹配的 `pilot-ctl`，核对集群上下文、目标和当前操作。每台 Worker 都要重新读取身份和操作 ID。

   ```sh
   worker=$(kubectl -n research get workerset lab -o jsonpath='{.status.activeWorker}')
   kubectl -n research get worker "$worker" -o yaml
   op=$(kubectl -n research get worker "$worker" -o jsonpath='{.status.update.operationID}')
   ```

2. 在 `WaitingForRetirement` 阶段由人工发起排空。等待 `Drained`，核实暂停及可恢复沙箱、检查点、Workspace、待领取结果和本地制品的去向。先完成导出、交付和独立读取验证。排空超时不会强杀业务。

   ```sh
   pilot-ctl worker drain "$worker" -n research --operation "$op"
   ```

3. 请求退役。CLI 在 `Drained` 阶段先请求封闭写入，也可单独运行 `pilot-ctl worker seal`。进入 `Sealed` 后，核对执行身份、数据代次和操作目标，确认全部业务处置完成才输入操作 ID。已维护停机且仍保留同代封闭与退出证据的 Worker 可直接进入确认。封闭只证明满足原生停机条件，业务遗留状态由人工确认。

   ```sh
   pilot-ctl worker retire "$worker" -n research --operation "$op"
   ```

4. 控制器摘流并等待旧后端撤出，核实原节点、容器终态、卷消费者和挂接。纯缩容在写入独立退役记录后删除 Worker。跨代替换在新 Pod **第一次获得启动许可**时提交。控制器保留旧 PVC、密钥、绑定和独立记录。
5. 替换实例进入 `WaitingForBootstrap` 时，用独立来源注册凭据并准备模板。可按[快速开始](quickstart_zh.md)通过 Pod 直连验证命令、文件和沙箱生命周期。服务入口尚未发布，仍需限制对 Pod 的直接访问。验收成功后方可执行下列确认，再检查 API、Proxy 实际后端和已配置的路由、出站策略。

   ```sh
   pilot-ctl worker bootstrap "$worker" -n research --operation "$op"
   ```

## 升级、回退和卸载

### 存量集群接管

1. 暂停变更，在旧控制器上完成或撤销在途操作。已进入删除状态的组须在原控制器上完成清理，安装脚本发现这类组时会在修改 CRD 前退出。如果发现异常的非空删除，停止切换，保留保护字段和原始凭据，核对旧版执行与业务归属后再处置。新控制器无法补签旧操作的业务确认。已缩零且需要保留业务的旧组先按原流程恢复并备份。记录站点配置、镜像摘要、密钥、卷、原绑定以及 Pod 和节点身份。
2. 在所有可调度节点导入匹配的双镜像。沿用原 `PILOT_NAMESPACE`，在新安装目录执行 `. ./config/images.env`、`export PILOT_IMAGE WORKER_IMAGE` 和 `config/install.sh`。辅助程序默认使用当前 Operator 镜像，镜像仓库变更也必须保持相同摘要。核对 CRD、Deployment 和准入规则已生效后再开放变更。
3. 存量原卷经原修订、Pod、镜像和卷身份核验后登记为 `legacy`，保留原名称和不可变绑定。无法核实的历史卷须人工调查。新代次生效后禁止直接降级到仅按序号找卷的旧控制器。
4. 显式修改已有组的 `spec.image`，若模板也指定 Worker 镜像则一并修改。按上节逐台退役和验收。检查实际运行镜像、组的 `observedGeneration`、当前与目标修订及可用副本，再验证业务流量。

### 失败与回退

- 恢复原配置和镜像摘要来请求回退。新代尚未获得许可时，只有原子取消成功且候选卷已释放，才能恢复原修订与原卷。已经发放许可后，即使 B 从未 Ready、`currentRevision` 仍是 A，也要先修复 B 的管理能力。回到 A 必须人工退役 B，使用第三份全新数据空间。
- `RecoveryBlocked` 时保存并核实原节点、Pod、容器终态和卷身份。故障节点必须先隔离并确认旧进程和写入停止。证据不足时保持停机，禁止手工移除 finalizer 或并行挂接旧卷。
- 缩容目标只表示期望值。某台尚未确认退役时，可将副本数改回当前实际值来撤销未完成步骤。已经退役的序号再次扩容会分配新 UID 和新卷。

### 卸载和回收

先单独执行 `kubectl -n research scale workerset/lab --replicas=0`，逐台完成人工退役。检查组已观察到当前规格、实际副本为零、无在途操作和运行子资源。归档站点文件、修订、密钥和卷身份后再删除空组。非空组直接删除会被拒绝。空组也禁止使用 Orphan 传播策略。删除开始后规格被冻结，待其他控制器释放各自的 finalizer 后才能同名重建。

`status.dataClaimName` 指向 `data-<组 UID>-<序号>-<代次>`，对应 `key-` Secret、`bound-` 不可变绑定及 `-history`、`-retired` 回执。首次启动须使用空目录，后续仅允许同代已授权的写入者。禁止跨版本复制数据库、检查点或缓存。保留卷仍需单独备份。回收由存储管理员另行核准，复核退役记录、无引用、无挂接及 PV 的实际回收策略。控制器不删除 PV。

全部组删除后再卸载准入、Deployment 和 RBAC，仅在所有命名空间都不再使用时移除 CRD。删除命名空间会销毁其中保留的对象。

### 路由退出

更新或缩容删除 HTTPRoute 前，控制器会核验归属和删除准入。发现未清理的 finalizer 时先停止计划。若清理在排空后才延迟，查看 Worker 的 `status.removingRoutes` 及对应 UID。旧对象消失前保持新后端隔离，控制器重启后继续核验。不要强制清除第三方 finalizer。当前受管路由要求网关通过 status 回报状态，依赖第三方修改受管对象 finalizer 的网关需要先验证准入兼容性。旧域名的实际撤销时间仍须在网关侧检查。

### 配额与回执

更新前核对[整组配额预算](quota.md)。控制器需在受管命名空间列举 ResourceQuota，同时核算保留对象、正向换代及退回上个稳定修订所需的新增容量。双副本从两份卷开始，完成全组换代后再全部回退最少需要六份卷。另有历史卷时相应增加。预检不预留容量，特定作用域的配额和底层供给仍依赖实际准入与调度。

`WaitingForReceipts` 表示新代尚未获许可，等待足够的 ConfigMap 配额。`receiptPending=true` 表示已经授权、回执尚未写齐。先恢复配额或核实冲突记录，等待原操作补写完成。禁止根据上次稳定修订直接复用旧卷。
