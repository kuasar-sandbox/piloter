# 单台 Worker 离线备份与恢复校验

[English](recovery.md)

在同一个维护窗口使用 [backup.py](../hack/backup.py) 创建数据归档、校验备份凭据、还原到空目录并核对恢复结果。工具仅从 Kubernetes 读取信息，不改绑定和 finalizer，不启动 Worker，不轮换密钥，也不会覆盖原数据目录。

WorkerSet、Worker、上次停机的 Pod、PVC、PV、数据库密钥 Secret、绑定 ConfigMap 和在服 ControllerRevision 均须保留原身份。缩容后按相同序号重建的 Worker 已有新 UID。遇到退出记录缺失、密钥丢失、底层卷替换或身份冲突时，保持停机并保存证据，先由事故负责人确认旧执行已隔离，再单独决策恢复方式。

## 数据初始化

新版 Helper 在原生目录锁内核对数据身份，校验通过后才允许启动写入进程。全新代次首次获准启动后若中断，`status.initializingData` 为 true 期间允许原代从空目录重试。控制器看到原生容器探针成功或管理接口认证调用成功后，关闭该代的初始化窗口。目录已有身份文件时，始终必须匹配组、序号和获准写入的 Pod UID。

有历史授权而缺少初始化标志时，必须存在有效身份文件。旧版状态也按此处理。已有冻结配置的组需[显式采用新版 Helper](operations_zh.md#采用新版-helper)，单独升级 Operator 无法改变旧 Helper 的检查逻辑。

已初始化的卷变为空目录时，Helper 拒绝启动。kubelet 通过默认终止消息报告这一故障后，控制器将保留失败 Pod 并显示 `RecoveryBlocked`。申请维护，等到停机并解除挂接后，核查原始存储，只能使用同一代已验证的恢复点。禁止自行补写身份文件、清空授权历史或强制设置初始化标志。若运行环境没有提供终止消息，Helper 在每次重试时仍会拒绝该空卷。

## 准备

1. 安排维护窗口，暂停其他运维人员和自动化对该组的恢复运行、扩缩容、配置变更及删除操作。
2. 申请维护。手动策略下，在执行 wait 命令前先核对 Worker 的更新操作，在 `WaitingForDrain` 阶段[手动发起排空](operations_zh.md#完整排空与退役)。等待管理端完成排空和封闭，原授权 Pod 退出并释放存储。

   ```sh
   kubectl -n research annotate worker lab-0 pilot.kuasar-sandbox.io/maintenance=true --overwrite
   kubectl -n research wait worker/lab-0 --timeout=20m \
     --for='jsonpath={.status.conditions[?(@.type=="Ready")].reason}=Maintenance'
   ```

3. 在可信 Linux 恢复主机准备 Python 3.10 及以上版本、支持稀疏文件、ACL 和扩展属性的 GNU tar，以及已选定目标集群的 kubectl。授予读取指定 Worker、WorkerSet、ControllerRevision、PVC、PV、绑定和首次许可 ConfigMap、密钥 Secret 及站点快照的权限。本地卷还需读取原 Node 对象。工具需要列举命名空间内的 Pod 以及集群的 VolumeAttachment。
4. 由存储管理员提供原 `/var/lib/node-infra` 对应的离线文件系统根目录。本地卷使用原节点与路径。CSI 卷在解除挂接后采用存储系统支持的离线导出或一致性快照。独立核对卷句柄和快照来源，源目录保持只读，避免创建第二个消费者 Pod 或并行挂载在用卷。
5. 备份和演练目录放在数据目录之外的加密存储中并限制访问。**tar 归档含明文业务数据。** 原数据库密钥和敏感站点输入须单独托管到既有密钥备份系统。保护 kubectl 凭据，关闭命令回显。工具不会导出 Secret 内容。

## 创建和演练

以下命令保留原数据目录。每次指定全新的备份目录和隔离演练目录，父目录应已存在，演练父目录权限应为 0700。执行身份需能保留原文件属主、ACL、扩展属性和稀疏文件。

```sh
umask 077
point=/secure/backups/lab-0-window-01
scratch=/secure/recovery/lab-0-drill-01
python3 hack/backup.py create -n research --worker lab-0 \
  --data /offline/lab-0 --backup "$point"
python3 hack/backup.py rehearse -n research --worker lab-0 \
  --scratch "$scratch" --backup "$point"
python3 hack/backup.py verify -n research --worker lab-0 \
  --data "$scratch" --backup "$point"
```

在确认退役前完成归档。工具依据 `status.dataClaimName` 查找原卷，核对 `activeDataGeneration`、镜像摘要、绑定及首次许可回执。换代尚未完成时会拒绝备份。Worker 或修订删除后，单靠保留的 PVC 无法还原整套身份信息。归档仅用于原镜像、原代次恢复，禁止跨版本导入。

新修订读取 `data.siteSecret` 引用的不可变站点快照。旧修订若 operator 的 `--site-config`、`--site-secret` 与默认的 `pilot-site`、空字符串不同，三条命令均应携带实际默认值。未安装默认 ConfigMap 时传 `--site-config=''`。WorkerSet 显式引用优先，工具会核对生效文件与在服修订的摘要。

- `create` 核对维护状态、原始 Kubernetes UID、已停机 Pod 记录、卷消费者及挂接情况和卷上的 `.pilot-identity`。工具以非阻塞方式获取与 node-infra 相同的目录锁，生成 `data.tar` 后逐项比对原目录。最后写入的 `receipt.json` 记录对象身份、站点引用、镜像、密钥校验值、目录清单与归档摘要，并以原数据库密钥计算 HMAC。缺少有效凭据的残留归档不能作为恢复点，应按数据保留制度处置。
- `rehearse` 先验证凭据和归档，再解包到全新隔离目录，核对身份、文件内容、属主、权限、链接和扩展属性。已有目标目录会被拒绝。演练副本始终与工作负载隔离，结束后按规定清理。
- `verify` 比对离线目录与已认证恢复点。实际恢复时由存储管理员将同一恢复点还原到原有、已隔离的存储上，再对 `--data /offline/lab-0` 运行 `verify`。工具在结束前再次检查 Kubernetes 证据，遇到身份不符、嵌套挂载、特殊文件或输入已变化均会失败。保留报错并查明原因后再操作。

## 恢复服务

卸载或关闭全部离线导出，核实原卷可以由 Kubernetes 独占使用。恢复负责人确认校验通过后，再移除维护标记。

```sh
kubectl -n research annotate worker lab-0 pilot.kuasar-sandbox.io/maintenance-
kubectl -n research wait worker/lab-0 --for=condition=Available --timeout=20m
```

核对新 Pod UID 和原 PVC，验证 API、Proxy 和已知沙箱业务。如已配置 Gateway 或出站策略，分别核对相应状态与访问结果。文件校验无法证明业务已恢复。下一次原生启动会刷新卷上的 Pod 身份，请在下一次维护时建立新的恢复点。

## 回归测试

执行 `python3 -B test/test_backup.py -v` 检验本地归档、恢复和拒绝路径。准备好 [envtest 环境](../test/README.md) 后运行 `PILOT_SUITE=rolling test/setup.sh ./bin/pilot-ctl`，验证实际 API 对象、operator 决策和模拟离线卷。两项测试均不覆盖 CSI 驱动的实际还原流程。
