# 在 Kubernetes 上运行独立 Worker

按照 [安装步骤](../README.md) 加载两个镜像并安装。`pilot-system` 运行一个 `pilot-ctl operator` 和准入 Webhook。`research` 是样例工作命名空间，可用 `PILOT_NAMESPACE` 改名。每台 Worker 都有独立的 Conductor、Proxy、运行池、数据卷和凭据。工作负载只发往选定的 Worker。多副本不提供跨 Worker 调度、数据复制或自动迁移。

## 安装前检查

- 使用可信的 Linux amd64 节点。检查 `/dev/kvm`、`/dev/net/tun`、cgroup v2、内核 BPF、桥接 CNI、可用的文件系统卷及特权容器权限。配置 `spec.template.spec.nodeSelector` 将 Worker 限定在具备这些能力的节点。可在同一节点上调度多台。
- 仅授权可信维护人员写 WorkerSet。其模板会生成特权容器。限制对工作命名空间的 Pod 创建、exec、Secret、PVC、Role、ServiceAccount 和准入配置的访问。控制器需要访问 Pod TCP 9444。只允许 API Server 访问准入端口，并限制管理流量。每台 Pod 使用独立的 TLS 凭据、令牌和 UID 校验。
- 安装程序依赖 kubectl、OpenSSL 和能安装 CRD、RBAC、ValidatingWebhookConfiguration 的身份。自签的准入证书默认一年有效，过期前用含 `pilot-admission.pilot-system.svc` 的新服务证书轮换 `pilot-admission-tls`，同步更新 caBundle 和重启 operator。在维护窗口内验证新链路。Webhook 不可用会阻止受管命名空间内匹配的写请求。
- 选择支持真实文件锁和持久化写入的独占文件系统卷。示例依赖默认 StorageClass，也可填写 `spec.volumeClaimTemplate.spec.storageClassName`。本地卷应绑定到具体节点，建议 WaitForFirstConsumer 和 Retain。不要在多台 Worker 之间复用数据目录。

## 规格和站点配置

`spec.image` 与 `spec.template.spec.containers[name=worker].image` 可省略。优先用摘要，标签由 operator 匿名查询并记录摘要，私有镜像应指定摘要并配置 Pod 拉取凭据。修改安装默认镜像不会滚动既有 WorkerSet。资源按 requests、limits 和资源名称逐项合并，同一字段的不同显式值报错。模板省略时自动生成系统容器、探针、最小读 Pod 权限、临时目录、运行配置及数据卷。

仅给出限额时请求值取相同值。默认每台 8 核、24 GiB，保留 1 核和 4 GiB。示例每台请求 4 核、8 GiB，默认沙箱预算为 3 核、4 GiB。可以在 Deployment 上设置 `--reserve-cpu`、`--reserve-memory`。额外开启 Egress 或 Builder 前测量系统服务、VPP、构建和缓存的峰值并增大预算与预留。站点自定义资源池不能超过净预算。修改预算和管理辅助镜像会引起有序替换。

`pilot-site` ConfigMap 提供非敏感输入。每组可用 `spec.configMapRef.name` 替换，另用 `spec.secretRef.name` 选择标有 `pilot.kuasar-sandbox.io/site=true` 的同命名空间 Secret。两者文件名不能重复。支持 `manifest.yaml`、`conductor.yaml`、`proxy.yaml`、`vswitch.yaml` 和 `telemetry.yaml`。含密钥的文件仅放入 Secret。不要在 WorkerSet 模板中明文填入凭据。必需的 `manifest.yaml` 可放在任一来源。站点内容改变时重新生成修订，最高序号先替换。ControllerRevision 保留 Pod 模板和配置摘要，站点文件需要单独备份。

## 业务验证

使用 [node-ctl 独立模式凭据流程](https://github.com/kuasar-sandbox/orchestrator/blob/b9592dbc84429da3486286e5e12879051395d6cb/docs/node_zh.md) 准备匹配模板的内容根密钥、API_SECRET 和 E2B_API_KEY。每台 Worker 都要装入获授权的凭据对。以下示例从本地受控环境读取两个变量，关闭命令回显。

```sh
set +x
: "${API_SECRET:?}" "${MK:?}"
printf '%s\n%s\n' "$API_SECRET" "$MK" | kubectl -n research exec -i lab-0 -c worker -- sh -ec '
  read -r API_SECRET
  read -r MK
  export API_SECRET
  /opt/node-infra/bin/node-ctl manifest-key add "$MK" >/dev/null'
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

`Ready` 表示 Worker 本地服务可用。`GatewayReady` 独立核对 HTTPRoute 的父级、当前代际及 EndpointSlice 目标。DNS、证书、外部网络及应用层访问由实际客户端探测。控制器先发布精确 API 域名，再开放通配 Proxy。外部同域冲突会阻止发布。

## 出站与构建

先按实测配置资源预留，再将 [egress.yaml](../examples/egress.yaml) 作为合并补丁。样例默认拒绝，按 Connector 的原生 ACL 规则显式批准需要的流量。首次打开或关闭本地 Egress 会替换 Pod。后续规则变动在原有链路上加载。核对 `EgressReady` 以及 `status.egress.appliedAreasRevision` 是否等于组的 `status.areasRevision`。出现失败时先恢复上一版通过验证的策略，再确认实际网络路径。不要将一次配置提交当作策略已生效。

原生构建要求 Builder 具有可用的磁盘差分模板、制品存储、镜像仓库网络、DNS 和凭据。参考 [原生 Build](https://github.com/kuasar-sandbox/orchestrator/blob/b9592dbc84429da3486286e5e12879051395d6cb/docs/node-build.md) 与 [回归脚本](../test/native_builder.py)。纯镜像、沙箱和快照由 orchestrator 继续处理，成功后保存完整模板 ID。单独跟踪 [阶段 A 外部导入](https://github.com/kuasar-sandbox/orchestrator/issues/676)。

## 维护、回退和卸载

1. 仅停一台时在 Worker 上添加 `pilot.kuasar-sandbox.io/maintenance=true`。Worker 的 `spec.desiredState` 反映意图。等待 `Ready` 的 reason 变为 `Maintenance` 并确认旧 Pod 已消失。`Draining` 时用 `node-ctl maintenance status` 检查剩余沙箱、构建和写入，按业务要求完成或取消任务。
2. 在本次 containerd 测试中，systemd 收到 SIGRTMIN+3 后容器退出码为 130，停机期间 Pod 可能短暂显示 Error。对照维护、排空、封闭和容器终态判断异常，单凭退出码无法证明安全。
3. `RecoveryBlocked` 时核实原节点、Pod、容器终态及存储绑定。故障节点必须先隔离并确认旧进程和写入停止。保留 UID、退出状态及卷的证据。无法重建证据的实例需从已验证的备份恢复到新卷。不要手工移除 finalizer 或并行挂接原卷。
4. 变更前保存旧版本配置、摘要及数据备份。重新执行安装脚本时默认保留原 helper。升级 helper 要显式设置 `HELPER_IMAGE`。回滚时恢复兼容的站点输入和 `spec.image` 摘要，确认上一台 Ready 后继续。只升级 operator 可使用 `kubectl -n pilot-system rollout undo deployment/pilot-operator`，前提是两个版本兼容现有 CRD 与管理协议。
5. 卸载先缩容至零，确认 Worker 退役，再删除 WorkerSet。保留或备份每个旧序号的 `data-` PVC、`key-` Secret、`bound-` ConfigMap 和站点输入。它们按组 UID 关联。同名新建不会自动接管旧卷。最后移除准入、Deployment 和 RBAC，仅在全部命名空间都不再使用时移除 CRD。不要直接删除保存持久数据的命名空间。
