# 从空命名空间到两台 Worker 的第一条来宾命令

[English](quickstart.md)

在准备好的专用测试集群上运行 [quickstart.py](../hack/quickstart.py)。脚本安装 Pilot、部署两台独立 Worker，逐台导入同一份经授权的 E2B 镜像 Bundle，并用 SDK 执行命令、读写文件、暂停、恢复和删除测试沙箱。两台 Worker 各自保存数据和凭据。

## 准备环境和制品

1. 按 [安装指南](../README.md) 核对发布归档和镜像摘要，在每台可用节点导入两个镜像。在解压出的 `piloter` 目录运行后续命令。脚本会调用安装器。已有安装请直接使用下方的 `--existing`。
2. 使用支持 KVM、TUN、cgroup v2、特权容器和文件系统卷的可信 Linux amd64 集群。示例每台 Worker 请求 4 核、8 GiB 内存和 32 GiB 默认存储卷。给 Kubernetes 和系统进程留足额外资源。仅部分节点满足条件时，在 [worker-set.yaml](../examples/worker-set.yaml) 的 `spec.template.spec.nodeSelector` 中指定节点标签。
3. 确认 `kubectl config current-context` 指向目标集群。本机需要有安装权限的 kubectl、OpenSSL 和 Python 3.10 以上版本。仅允许可信维护人员使用工作命名空间的 exec、port-forward 和写权限。
4. 从受信任的制品发布流程取得单文件 E2B 模板及配套凭据。在发布方核实来源和校验和。将以下六个文件放到受控目录，例如 `$HOME/pilot-seed`，目录权限设为 0700，文件权限设为 0600。凭据请使用独立测试身份。不要将目录提交到仓库。

| 文件 | 内容 |
| --- | --- |
| `<root>.bundle` | 已加密的单根镜像 Bundle，文件名中的 root 为 64 位十六进制 Manifest 根标识 |
| `location` | 引用中的位置名，使用字母、数字、下划线或连字符 |
| `template-id` | 完整的 `e2b-img-` 模板 ID，后半段为下述引用的无填充 URL-safe Base64 |
| `manifest-key` | 配套的 64 位小写十六进制内容密钥 |
| `api-secret` | 与该内容密钥配对的 64 位小写十六进制 APISecret |
| `api-key` | 以此 APISecret 签发的 E2B API Key |

模板 ID 对应的引用为 `file://<root>.bundle@manifest:<root>@location:<location>`。Manifest 根标识由原生制品工具产生，和整个文件的 SHA-256 校验值用途不同。凭据对由发布方通过原生 [e2b-key-ctl](https://github.com/kuasar-sandbox/orchestrator/blob/main/docs/node_zh.md) 管理。多文件、跨位置模板需先按各自引用准备全部依赖。

## 安装和验证

```sh
python3 -m venv .venv
. .venv/bin/activate
python3 -m pip install 'e2b==2.25.1'
python3 hack/quickstart.py --seed-dir "$HOME/pilot-seed" --namespace research
kubectl -n research get workerset,worker,pod,svc
```

脚本从 `config/images.env` 读取发布镜像，创建 `pilot-site` 和有两个副本的 `lab`。若模板中仅有 root 账号，增加 `--user root`。已有 Worker 可直接运行以下命令，跳过安装与资源创建。

```sh
python3 hack/quickstart.py --seed-dir "$HOME/pilot-seed" --existing lab-0 lab-1
```

每台 Worker 达到 `Available` 后，脚本核对 Pod UID，通过 exec 标准输入发送制品和凭据对。它核对传输摘要，调用 `manifest-ctl load` 验证加密根引用和运行配置尾部，原子发布本地文件，再用 `node-ctl manifest-key` 注册尚未装入的凭据。已有同名文件内容不同时，脚本停止并保留原件。随后它在本机回环地址转发 3000 和 3001，通过 [SDK 测试](../test/sandbox.py) 验证 API 和 Proxy。每台分别输出 `Worker passed command streaming, file, pause, resume and delete checks` 才算成功。外部 DNS、TLS 和 Gateway 要另外验证。

失败时用 `kubectl -n research describe workerset lab` 和 `kubectl -n research describe worker lab-0` 检查就绪条件、存储和事件。检查模板内是否有指定用户、shell 和 sleep。修复后用 `--existing` 只重试失败的 Worker。命令完成后转发会停止，已创建的 Worker、本地 Bundle 与注册凭据会保留。结束测试时按[运维指南](operations_zh.md)先退役再清理。

## 验收换代后的新节点

`WaitingForBootstrap` 表示新代已经获得许可，Service 尚未发布后端。按[退役流程](operations_zh.md#完整排空与退役)核对目标 Worker 和代次后，使用当前操作 ID 对单台新节点执行直连测试。

```sh
op=$(kubectl -n research get worker lab-0 -o jsonpath='{.status.update.operationID}')
python3 hack/quickstart.py --seed-dir "$HOME/pilot-seed" --existing lab-0 --bootstrap-operation "$op"
```

脚本在导入前和直连 SDK 测试后核对操作、授权 Pod 和数据代次。凭据和模板使用独立来源，禁止复制旧数据库或缓存。确认结果和业务依赖后，执行 `pilot-ctl worker bootstrap lab-0 -n research --operation "$op"`，再检查真实 Service 和 Gateway 路径。

## 私有站点和共享 S3 制品

生产环境可让原生 Store 服务使用 S3 兼容后端。通过受控身份或 SDK 凭据链把存储权限授予 Store。按 [Store 部署指南](https://github.com/kuasar-sandbox/accelerator/blob/main/docs/store_zh.md) 统一 bucket、前缀和 generation 列表，限制 Store 监听端口的访问。将 [manifest.yaml](../examples/private-site/manifest.yaml) 中的 `store.artifacts.svc:17070` 替换为可达的原生 Store 服务地址。S3 凭据留在 Store 侧。

以下示例用于已安装 Pilot 的工作命名空间。ConfigMap 只提供 `conductor.yaml`，带站点标签的 Secret 只提供 `manifest.yaml`。新建一组前先确认额外两台 Worker 的资源预算。

```sh
kubectl -n research create configmap private-site --from-file=examples/private-site/conductor.yaml
kubectl -n research create secret generic private-manifest --from-file=examples/private-site/manifest.yaml
kubectl -n research label secret private-manifest pilot.kuasar-sandbox.io/site=true
kubectl -n research create -f examples/private-site/worker-set.yaml
kubectl -n research wait --for=condition=Ready workerset/private --timeout=5m
```

示例将 `checkpoint.remote.manifest` 设为 false，镜像构建可通过 Manifest Store 发布。要验证跨 Worker 读取，向两台 Worker 分别注册获授权的凭据对，再使用已经发布到同一 Store 的模板 ID 验证读取和启动。`file://` 引用仍需各自具备对应本地文件。Worker 的数据库、正在运行的沙箱和本地卷保持独立。
