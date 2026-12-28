# 在 Kubernetes 上运行独立 Worker

按照 [安装步骤](../README.md) 加载两个镜像并安装。`pilot-system` 部署两个 `pilot-ctl operator` 副本，共同处理准入请求，由 Lease 选出的主副本协调 Worker。`research` 是样例工作命名空间，可用 `PILOT_NAMESPACE` 改名。每台 Worker 都有独立的 Conductor、Proxy、运行池、数据卷和凭据。工作负载只发往选定的 Worker。多副本不提供跨 Worker 调度、数据复制或自动迁移。

## 安装前检查

- 使用可信的 Linux amd64 节点。检查 `/dev/kvm`、`/dev/net/tun`、cgroup v2、内核 BPF、桥接 CNI、可用的文件系统卷及特权容器权限。配置 `spec.template.spec.nodeSelector` 将 Worker 限定在具备这些能力的节点。可在同一节点上调度多台。
- 仅授权可信维护人员写 WorkerSet。其模板会生成特权容器。限制对工作命名空间的 Pod 创建、exec、Secret、PVC、Role、ServiceAccount 和准入配置的访问。控制器需要访问 Pod TCP 9444。只允许 API Server 访问准入端口，并限制管理流量。每台 Pod 使用独立的 TLS 凭据、令牌和 UID 校验。
- 安装程序依赖 kubectl、OpenSSL 和能安装 CRD、RBAC、ValidatingWebhookConfiguration 的身份。安装器部署两份准入服务，使用 Lease 选出唯一协调者。准入证书剩余 30 天时，控制器先发布双信任链，确认发布满两分钟后切换服务密钥，继续保留旧信任 24 小时。每台 Worker 的管理凭据在到期前 30 天开始逐台维护更换。若仍有沙箱或构建阻塞排空，需在过期前安排维护。
- 两个准入副本均不可用时，受保护对象操作、受管命名空间内的 Pod 驱逐及挂载 PVC 的 Pod 创建会失败。无关 Service、普通 ConfigMap 和不挂载 PVC 的普通 Pod 可继续写入。
- 选择支持真实文件锁和持久化写入的独占文件系统卷。示例依赖默认 StorageClass，也可填写 `spec.volumeClaimTemplate.spec.storageClassName`。本地卷应绑定到具体节点，建议 WaitForFirstConsumer 和 Retain。不要在多台 Worker 之间复用数据目录。

## 规格和站点配置

`spec.image` 与 `spec.template.spec.containers[name=worker].image` 可省略。优先用摘要，标签由 operator 匿名查询并记录摘要，私有镜像应指定摘要并配置 Pod 拉取凭据。安装包将 Worker 和 Operator 绑定到 `config/images.env` 的摘要，内网仓库可使用同一摘要。额外验证过的 Worker 完整镜像引用可通过 `COMPATIBLE_WORKER_IMAGES` 传入安装脚本，多项用逗号分隔。安装程序保留上一版镜像摘要供回退。修改安装默认镜像不会滚动既有 WorkerSet。资源按 requests、limits 和资源名称逐项合并，同一字段的不同显式值报错。模板省略时自动生成系统容器、探针、最小读 Pod 权限、临时目录、运行配置及数据卷。

仅给出限额时请求值取相同值。默认每台 8 核、24 GiB，保留 1 核和 4 GiB。示例每台请求 4 核、8 GiB，默认沙箱预算为 3 核、4 GiB。可以在 Deployment 上设置 `--reserve-cpu`、`--reserve-memory`。额外开启 Egress 或 Builder 前测量系统服务、VPP、构建和缓存的峰值并增大预算与预留。站点自定义资源池不能超过净预算。修改预算和管理辅助镜像会引起有序替换。

`pilot-site` ConfigMap 提供非敏感输入。每组可用 `spec.configMapRef.name` 替换，另用 `spec.secretRef.name` 选择标有 `pilot.kuasar-sandbox.io/site=true` 的同命名空间 Secret。显式选择的文件优先于安装默认值。同一优先级的文件名不能重复。支持 `manifest.yaml`、`conductor.yaml`、`proxy.yaml`、`vswitch.yaml` 和 `telemetry.yaml`。含密钥的文件仅放入 Secret。不要在 WorkerSet 模板中明文填入凭据。必需的 `manifest.yaml` 可放在任一来源。站点内容改变时重新生成修订，最高序号先替换。ControllerRevision 保留 Pod 模板和配置摘要，站点文件需要单独备份。

数据库固定为 `/var/lib/node-infra/sandbox/node-ctl.db`，管理套接字固定为 `/run/sandbox/node-ctl.socket`。禁止站点改写数据库身份、独立模式或密钥。模板字段拼写及各序号展开结果由准入校验。替换前再由 API Server 对候选 Pod、Service 和 HTTPRoute 做 dry-run。临时名称的 dry-run 可能占用配额校验中的一个额外 Pod 名额。配额刚好用满时先调整可用余量。镜像拉取、调度和挂载仍需在目标节点验证。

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

默认每台生成两个无头 Service，分别指向 3000 和 3001。若需要 API 端口转换，可在新建时使用下面的模板。省略 clusterIP 后自动选择虚拟 IP。无头与普通 Service 互换时逐台维护，待旧 Pod 退出后移除维护标记，控制器将重建相应 Service。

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

## 维护、回退和卸载

### 从 RC.1 升级

1. 安排维护窗口，先[完成离线备份与恢复演练](recovery_zh.md)，保留原站点文件、数据卷、密钥、绑定记录和镜像引用。核验新候选包，在所有可调度节点导入两个镜像。
2. 在新安装目录执行 `. ./config/images.env` 和 `export PILOT_IMAGE WORKER_IMAGE`，沿用原 `PILOT_NAMESPACE`，执行 `HELPER_IMAGE="$PILOT_IMAGE" config/install.sh` 以同步升级 Pod 内的辅助程序。省略 `HELPER_IMAGE` 时安装器会保留旧版本。
3. 把每个现有 WorkerSet 的 `spec.image` 改为新包的 `WORKER_IMAGE` 值。如果模板已指定 worker 容器镜像，在同一次编辑中同步更新。只更新 Operator 会保留旧 Worker 镜像摘要，即使 Pod 已被替换，仍可能运行缺少 CRI 启动与出站恢复修复的 RC.1 镜像。
4. 确认 WorkerSet 已观察到新一代规格，当前修订与目标修订一致，所有 Worker 均为 `Available`。逐台核对 Pod 中 `worker` 和 `pilot-install` 的镜像摘要与新包一致。启用本地出站时，还要核对 `EgressReady`、已生效的 Area 修订并实测流量。

### 日常维护

新的固定路径可能改变生成配置的摘要，引起滚动替换。连续改版和回滚沿用当前正在替换的序号，等两个后端恢复后再推进下一台。

1. 仅停一台时在 Worker 上添加 `pilot.kuasar-sandbox.io/maintenance=true`。Worker 的 `spec.desiredState` 反映意图。等待 `Ready` 的 reason 变为 `Maintenance` 并确认旧 Pod 已消失。`Draining` 时用 `node-ctl maintenance status` 检查剩余沙箱、构建和写入，按业务要求完成或取消任务。
2. 在本次 containerd 测试中，systemd 收到 SIGRTMIN+3 后容器退出码为 130，停机期间 Pod 可能短暂显示 Error。对照维护、排空、封闭和容器终态判断异常，单凭退出码无法证明安全。
3. `RecoveryBlocked` 时核实原节点、Pod、容器终态及存储绑定。故障节点必须先隔离并确认旧进程和写入停止。保留 UID、退出状态及卷的证据。身份无法确认时保持停机。新身份按制品重新部署，禁止将原卷直接交给同名新组。不要手工移除 finalizer 或并行挂接原卷。
4. 变更前保存旧版本配置、摘要及数据备份。重新执行安装脚本时默认保留原 helper。升级 helper 要显式设置 `HELPER_IMAGE`。回滚时恢复兼容的站点输入和 `spec.image` 摘要，确认上一台 Ready 后继续。只升级 operator 可使用 `kubectl -n pilot-system rollout undo deployment/pilot-operator`，前提是两个版本兼容现有 CRD 与管理协议。
5. 卸载先缩容至零，确认 Worker 退役，再删除 WorkerSet。保留或备份每个旧序号的 `data-` PVC、`key-` Secret、`bound-` ConfigMap 和站点输入。它们按组 UID 关联。同名新建不会自动接管旧卷。最后移除准入、Deployment 和 RBAC，仅在全部命名空间都不再使用时移除 CRD。不要直接删除保存持久数据的命名空间。
