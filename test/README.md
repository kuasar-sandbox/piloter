# 控制器集成测试

脚本启动独立的 etcd、kube-apiserver 和本地编译的 `pilot-ctl operator`。证书、客户端配置、日志和数据目录都在临时目录，退出时清理。测试不会访问现有集群。

## 运行

在仓库根目录执行。各组用例可用 `PILOT_SUITE=integration|rolling|candidates|ha|retirement|overlap|route_removal|budget|data` 分别运行。默认全部执行。需要 Linux、GNU tar、Python 3.11 或更新版本并启用 TLS 1.3、OpenSSL 和与 Kubernetes 版本匹配的 etcd、kube-apiserver、kubectl。三个 Kubernetes 测试工具可以位于 PATH，也可以通过 `KUBEBUILDER_ASSETS` 指定目录。请保持本机环回端口 9444 空闲。

```sh
mkdir -p bin
go build -o bin/pilot-ctl ./cmd/pilot-ctl
test/setup.sh ./bin/pilot-ctl
```

设置 `PILOT_GATEWAY_CRD` 为本地 Gateway API Standard 的 `HTTPRoute` CRD YAML 路径，可检查入口发布和撤销顺序。设置 `PILOT_SCALE_WORKERS` 为正整数，可在末尾创建对应数量的 Pending Pod，核对 Service 数量、WorkerSet 状态大小和删除流程。

```sh
go build -race -o bin/pilot-ctl ./cmd/pilot-ctl
GORACE=halt_on_error=1 \
PILOT_GATEWAY_CRD=/path/to/gateway.networking.k8s.io_httproutes.yaml \
PILOT_SCALE_WORKERS=40 \
test/setup.sh ./bin/pilot-ctl
```

## 验证边界

- 使用仓库中的 CRD、RBAC 和准入规则。Operator 按 ServiceAccount 身份接受 Kubernetes 授权检查。Webhook 的 Service 地址替换为本进程的 HTTPS 地址，其余规则保留。
- 检查不同命名空间和同名对象的隔离、旧 UID 请求被拒绝、扩缩与维护、控制器重启、卷与密钥保留，以及新建同名 WorkerSet 的数据隔离。
- `retirement` 覆盖非空组删除拒绝、逐台退役、缩容撤销与过期操作拦截。分别检查首次许可前恢复原代、许可后即使未就绪也须再次退役，以及 A → B → A 的三套独立卷、密钥与绑定身份。
- 通过真实 API 写入模拟调度绑定、卷状态、容器状态、EndpointSlice 和 Gateway 状态。管理端点以该 Pod 对应的证书和令牌响应，覆盖错误身份、节点不可达、出站配置更新、排空和终态检查。
- 本测试没有运行 kubelet、调度器、CSI、垃圾回收控制器、Gateway 实现或真实沙箱。数据面、网络转发和 SDK 访问需在支持 Worker 的节点独立验证。真实入口部署示例见 [Gateway 安装](../examples/gateway-install/README.md)。

## 真实 Gateway WebSocket 验证

[websocket.py](websocket.py) 在实际 Worker 上创建临时沙箱并在结束时删除。需要可经 HTTPS 访问的 API 和通配数据域、有效的 API 密钥，以及带 Python 3 和可用 envd 的 E2B 模板。调用前通过安全方式向当前进程注入 `E2B_API_KEY`，将 `TEMPLATE_ID` 设为已发布的模板 ID，将 `E2B_DOMAIN` 设为单个 Worker 的数据域根，例如 `lab-1.workers.example.com`。使用私有 CA 时通过 `SSL_CERT_FILE` 指向信任链，勿关闭证书验证。

在仓库根目录、独立的 Python 虚拟环境中运行。

```sh
python3 -m pip install e2b==2.25.1 httpx==0.28.1
python3 test/websocket.py
```

脚本从创建响应取得 `forwardAccessToken`，用 SDK 连接沙箱并在 Guest 的 8765 端口启动短帧回显服务。客户端以 `X-Access-Token` 请求 WebSocket 升级，依次检查服务器问候、文本帧、二进制帧和关闭握手。整个脚本使用正常 DNS 解析，不需要在本地绑定监听端口。

`overlap` 在待调度成员缩零、维护停机后取消退役、解除维护与缩容互等、反复请求回退时检查操作号和实际数据身份。扩容测试刻意扣留第一台新增成员的 Proxy 后端，确认下一台尚未创建。

`route_removal` 需要 `PILOT_GATEWAY_CRD`。覆盖删除预检、排空后增加 finalizer、重启和分步清理。验证两条旧路由都消失前保持新后端隔离。

`budget` 覆盖整组配额与回退余量、缩零退役、排空前配额变化、同一 Pod 上的在线更新。用真实 ResourceQuota 准入，测试夹具提供初始用量。

`data` 检查初次初始化被中断、显式升级已固定的 Helper、原盘身份丢失和经人工维护恢复。Go 目录测试补充真实临时目录校验。
