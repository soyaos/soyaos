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
