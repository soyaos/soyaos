# K8S 运维助理 · 离线回放 0.1.0

应用为什么没有正常运行，应该怎么排查？本示例按 APP-2761 方案 A 回放编译时内嵌的 [五组脱敏快照](samples.json)，仅覆盖 `demo-cluster / demo-app`。每组代表一次独立诊断。仅输出到标准输出，无连接能力，不读 kubeconfig、Secret 或日志，不执行集群操作。

在本目录运行普通测试并对照[预期报告](report.txt)：

```sh
GOWORK=off go test -vet=off -count=1 ./...
GOWORK=off SOYA_MOON_MODE=dry-run go run . | diff -u report.txt -
```

无差异时 diff 无输出。依次检查副本全部就绪、镜像拉取退避、容器反复重启、Pod 读取受限和空快照。重启次数按时间顺序记录。events 仅包含异常事件，空数组表示未发现异常，缺失表示未采集。健康仅表示样例中的资源就绪。

## 在 SoyaOS Moon 上复用

按[可信源码指南](../../docs/moon-trusted-source.md)准备签名密钥和专用 Moon 策略，将策略的 `connections` 设为 `{}`。从仓库根目录执行：

```sh
soya studio sign-source --key "$MOON_SIGNING_KEY" examples/k8s-diagnosis
soya agent build examples/k8s-diagnosis
soya moon publish-source --config "$MOON_POLICY" --pack examples/k8s-diagnosis/dist/k8s-diagnosis-0.1.0.spk
```

按指南创建本机任务文件，source.config 指向该策略，source.release 填 `k8s-diagnosis@0.1.0`，source.report 指向独立报告文件的绝对路径，省略 deliver。运行 `soya moon run-native --job "$MOON_JOB"` 后将报告与 report.txt 比较。仅支持 dry-run。
