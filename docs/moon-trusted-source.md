# 可信 Moon 部署签名源码包

`trusted-moon-v1` 适用于由 Moon 运维者审阅并签名的原生 Go 程序。发布时复用离线构建容器，并以当前 Moon 的 Go 平台为目标。运行时复用 `soya moon run-native`，直接启动已验证的产物。本机的 launchd 等调度器可调用同一个入口。

## 签名和封包

可从 [脱敏样例](../examples/trusted-moon-source) 开始。它把本地文件当作 Kubernetes 日志和钉钉投递的替身，生成不包含日志内容的报告。

包根目录放置 `soyapack.yaml`、`go.mod` 和 Go `main` 包。如有第三方依赖，提交锁定的 `go.sum` 和 `vendor/`。清单使用 `trusted-moon-v1` 并声明需要的连接，省略 `expose`、提示词和清单内调度。

用 PKCS#8 PEM 格式的 Ed25519 私钥签名。私钥、连接配置和试跑用的本地数据均放在包目录外。

```sh
soya studio sign-source --key "$MOON_SIGNING_KEY" examples/trusted-moon-source
soya agent build examples/trusted-moon-source
```

## 本机发布

在目标 Moon 预先加载允许的 Go 构建镜像，镜像的 Go 版本须精确匹配 `source.toolchain`。保存一份仅运维者可写的 JSON 策略，替换其中的示例值。

```json
{
  "moon_id": "report-moon",
  "state_dir": "/var/soya/private/native-releases",
  "trusted_key": "<Base64 编码的 32 字节 Ed25519 公钥>",
  "builder_image": "golang@sha256:383395b794dffa5b53012a212365d40c8e37109a626ca30d6151c8348d380b5f",
  "connections": {
    "kubernetes.logs": "/var/soya/private/kubeconfig",
    "dingtalk.send": "/var/soya/private/dingtalk.json"
  }
}
```

`moon_id` 是运维者为这台 Moon 分配的稳定身份。发布目录由该 Moon 保管，权限为 `0700`。为 Kubernetes 配置授予所需的日志读取权限。钉钉配置的格式由原生程序定义。运行样例时，把示例里的两条连接路径换成脱敏日志文件和钉钉替身配置。钉钉替身配置只需包含一个用于接收报告的绝对文件路径。

```sh
soya moon publish-source --config "$MOON_POLICY" \
  --pack examples/trusted-moon-source/dist/moon-report-fixture-0.1.0.spk
```

命令返回 JSON 回执。使用 `release` 选择版本，用 `source_sha256` 和 `artifact_sha256` 复核源码和产物。完整回执和构建产物保存在发布目录对应版本下。重复发布相同版本且摘要一致时复用产物。更新代码或构建配置前递增包版本。

## 无投递试跑与正式运行

新建本机任务文件，填写绝对路径。

```json
{
  "source": {
    "config": "/var/soya/private/moon-policy.json",
    "release": "moon-report-fixture@0.1.0",
    "report": "/var/soya/reports/moon-report.txt"
  }
}
```

预先创建报告的父目录，然后运行 `soya moon run-native --job "$MOON_JOB"`。默认模式为 `dry-run`，只向子进程传入已声明且获批的 Kubernetes 配置路径。成功后，Moon 原子保存 stdout 报告，保留权限 `0600`。失败时保留先前的报告。命令行仅显示完成或退出状态。

确认试跑后，可在需要实际投递的任务文件中加入 `"deliver": true`。该模式要求签名清单和本机策略都授权 `dingtalk.send`，随后为程序提供 `SOYA_MOON_DINGTALK_CONFIG`，由程序负责投递。Moon 不继承父进程的凭据和模型环境变量，也不会调用模型。原生代码拥有 Moon 运行账号的系统权限，必须审阅签名内容，并确保程序只使用获批的本机配置、遵守 `SOYA_MOON_MODE`，以及只把面向读者的报告写到 stdout。
