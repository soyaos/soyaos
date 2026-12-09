# 本机原生任务调度

为 Moon 提供本机 JSON 文件。以下示例使用北京时间每天 07:00 执行采集，只有采集成功才单独投递。将三个绝对路径替换为当前机器已有的可执行文件、私有配置文件和报告目录。

```json
{
  "name": "hanzi-crawlers",
  "time": "07:00",
  "time_zone": "Asia/Shanghai",
  "collect": {
    "executable": "/absolute/path/hanzi-crawlers",
    "args": ["run", "--config", "/absolute/path/config.json", "--no-notify"]
  },
  "deliver": {
    "executable": "/absolute/path/hanzi-crawlers",
    "args": ["notify", "--config", "/absolute/path/config.json"]
  },
  "artifact": "/absolute/path/output/stats.json"
}
```

使用 `soya moon start --native-schedule FILE` 启动。离线核对时可以省略 `deliver`。退出码 `75` 表示可重试的采集错误，Moon 最多再尝试一次。每个任务每个本地日期仅领取一次执行权。重启后最多补最近的一个错过时点。

Moon API 使用既有管理员 Bearer token。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| GET | `/moon/api/native-schedule` | 读取时区、下一次计划及运行历史 |
| POST | `/moon/api/native-schedule/run` | 领取当天执行权并立即启动 |
| POST | `/moon/api/native-schedule/pause` | 暂停新的执行 |
| POST | `/moon/api/native-schedule/resume` | 恢复下一次计划，跳过暂停期间的时点 |
| POST | `/moon/api/native-schedule/resolve` | 人工核对未知投递，提交如 `{"id":"2026-12-09","delivered":true}` |

采集失败时跳过投递。投递进程无法启动，或返回表示请求未发送的退出码 `65` 时，记录为投递失败。其他投递错误或 Moon 中断保守记录为未知，核对操作不会重发。

## 迁移与回滚

1. 在目标 Moon 安装同一采集器版本及其本机配置，保持任务名、运行时间和时区一致。目标的新调度配置加入 `"standby": true`。若配置了 `deliver`，也加入 `preflight`，其结构和 `collect` 相同。汉字站的预检参数使用 `["check-delivery","--config","/absolute/path/config.json"]`。
2. 在源端的 Moon Studio 打开「本机任务迁移」，填写目标的本地或私网服务地址和管理密钥。点击「无投递预检」。目标先检查钉钉应用认证，再运行 `collect`。请保留采集参数中的 `--no-notify`。
3. 核对目标平台和构建摘要，点击「确认交接」。源端先停止领取新任务，再把下一次日程和运行账本交给目标。目标凭据由目标设备的配置提供。

如果源端还有在途运行，等待其结束，再对同一目标重试。如果连接中断，使用同一目标重试，已经接管的目标会返回原结果。若存在未知投递，先核对实际结果。回滚时从当前接管 Moon 发起同样的流程，将原 Moon 作为目标。两端必须保留原数据目录，已交接的源 Moon 重启后会保持停用。

钉钉预检查验证应用认证和机器人配置格式。正式发送仍由目标下一次已领取的任务完成。

## Cloud Studio 对话

需要远程查看状态或报告时，在此任务的本机配置中加入
`"chat_project": "Cloud Studio 项目 ID"`，重启已配对的 Moon。以任务
`name` 为 Agent 标识，在 Studio 的 Agent 对话选择该 Moon。只绑定已获准
查看报告的项目。状态只返回调度和运行结果，省略本地路径。报告读取当次
采集产物，支持 UTF-8 的 JSON、Markdown 和文本文件，上限 96 KiB。
项目所有者可从 Studio 确认后立即运行。未设置 `chat_project` 时，任务的
现有本机调度照常运行。
