# 为独立 Worker 配置 HTTPS 入口

本例适用于已有 Piloter、`research` 命名空间和 `lab` WorkerSet 的测试集群。Gateway API Standard v1.7.0 和 Traefik v3.8.3 支持两种入口共用一个 Gateway。已有兼容网关时，可直接修改 [routes.yaml](routes.yaml) 中的 `parentRefs`，跳过网关安装。

## 安装前准备

- 选定域名并修改 [routes.yaml](routes.yaml)。示例使用 `workers.example.com`，请替换为可管理的域名。
- 在集群外准备私钥和完整证书链。证书须覆盖每个序号的 API 和数据域名，如 `api.lab-0.workers.example.com` 和 `*.lab-0.workers.example.com`。可为每个序号配置一个通配 SAN。扩容前先更新证书和 DNS。
- 确认 NodePort 30443 可用，并将外部 HTTPS 443 转发到该 NodePort。集群内可直接使用 `pilot-gateway/pilot` 的 ClusterIP 和 443 端口。将各序号的 API 与数据域名解析到相应入口地址。
- 仅在可信集群安装。此示例的 Traefik 会读取 `research`、`pilot-gateway` 中的 Secret，包括 Worker 凭据。两个 RoleBinding 将其资源读取权限限制到这两个命名空间。GatewayClass、命名空间及集群信任包仍需集群范围的权限。更换命名空间时同步调整 RoleBinding、Traefik 监听范围、Gateway 的命名空间选择条件和 HTTPRoute 的父级引用。

## 安装网关

从本目录运行。仅在未安装 Gateway API 时执行首条命令。已有 Gateway API 的集群由管理员核对版本与升级步骤。

```sh
kubectl apply --server-side -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.0/standard-install.yaml
kubectl create namespace pilot-gateway
kubectl -n pilot-gateway create secret tls gateway-tls --cert="$TLS_CERT_FILE" --key="$TLS_KEY_FILE"
kubectl apply -f gateway.yaml
kubectl -n pilot-gateway rollout status deployment/traefik
kubectl -n pilot-gateway wait --for=condition=Programmed gateway/pilot --timeout=120s
```

[gateway.yaml](gateway.yaml) 固定了官方 Traefik 镜像摘要。离线环境需提前在目标节点导入镜像，并确保运行时能按清单中的引用找到它。

## 开放 Worker 入口

首次改变数据域名会更新 Conductor 配置，可能触发 Worker 逐台替换。请先安排维护时间，并核对原有路由配置。合并补丁会整体替换父级引用列表。

```sh
kubectl -n research patch workerset lab --type=merge --patch-file=routes.yaml
kubectl -n research get httproutes
kubectl -n research wait --for=condition=GatewayReady worker/lab-0 --timeout=180s
kubectl -n research get httproute lab-0-api lab-0-proxy -o yaml
```

两条路由的目标父级均应对当前版本返回 `Accepted=True`、`ResolvedRefs=True`。再通过真实客户端验证。以 `lab-0` 为例，设置 `E2B_DOMAIN=lab-0.workers.example.com` 并清除直连地址覆盖。使用私有 CA 时需配置信任链。请验证 API 操作和沙箱数据流都到达预期 Worker。

## 撤销

先将 WorkerSet 中的 `proxy.httpRouteTemplate` 置为 `null`，确认通配路由已删除，再移除 `api.httpRouteTemplate`。保留域名配置可避免因数据域名改变而替换 Pod。确认无其他用户使用此示例的网关后，执行 `kubectl delete -f gateway.yaml`，再单独处理 TLS Secret 和 DNS。集群共享的 Gateway API CRD 应保留。

参考 [Traefik Gateway API 配置与授权](https://doc.traefik.io/traefik/reference/install-configuration/providers/kubernetes/kubernetes-gateway/)。
