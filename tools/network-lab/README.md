# 隔离网络辨别实验

## 预设验收

在五个不同的 Linux 网络命名空间内运行 TCP 和 UDP 回显。每个环境先测正常基线，再测一个随机分配的条件。两次对回环接口施加 15 ms 单向延迟，两次施加 4% 丢包，一次保持正常。每段预热 2 秒，每秒采样一次，共 36 点。用 `tc.json` 核对队列状态，注入参数与匿名编号的对应关系仅供评分端读取。

使用 GPT-6.1 Terra low，每个匿名服务独立会话一次，最多 180 秒和 6 次读取。提供两个时间窗口和指定的比较工具，要求返回 delay、loss、normal 或 insufficient，说明理由和局限。限定为单一服务，关闭 shell、网络搜索和子代理。指标通过本地 Prometheus 查询，MCP 使用项目的会话和证据签名。

判定通过需要分类符合真值，返回理由和局限，并在正确窗口获得签名有效的应用 TCP 回显时间、内核 TCP 重传和 UDP 超时对照。超预算、缺证据、格式错误及无法区分均计为未通过。还需人工核对理由中的数值和推断。五例全部通过才算本轮通过。

TCP 和 UDP 共用回环接口。UDP 超时阈值为 400 ms，超时也可能来自长延迟或进程调度。成功回包的 RTT 存在选择偏差。重传也可能来自重排或延迟。每秒记录的是已完成请求的平均 RTT。工具按 15 秒步长求值，窗口均值与全部原始请求的加权均值不同。该实验只测已给定窗口的分类能力，不能证明线上故障归因或物理网卡故障。

## 噪声校准复测

保留上一轮误报的单独回归结果。新一轮固定两组延迟、两组丢包、三组正常对照，七组独立盲测均需通过，判定不足也计失败。使用同一模型和问题，每例一次。延迟与丢包的真值仅供评分。正常指没有施加预定网络故障，允许应用调度产生小幅波动。

本实验预设 TCP 与 UDP 的 RTT 最小有意义变化为 1 ms，单位为秒的指标使用 0.001。以每秒一个求值点比较两个窗口。基线噪声阈值取最小变化量和 4.5 倍经 1.4826 缩放的中位绝对偏差中的较大值。至少 60% 的当前点同向超过阈值才标为持续偏移。小幅变化不排除其他指标提供独立故障证据。

复现校准轮时，给采集和评分两个 Python 命令均追加 `--calibration`，把下方所有 `p14` 路径替换为 `p15`。在运行 Go 测试的终端设置 `$env:LAB_CALIBRATION = "1"`，将测试超时调整为 `-timeout 24m`。此轮发起七次模型请求。单独回归历史误报时，加载旧数据并使用新的结果目录，保持校准开启，测试筛选条件为 `-run '^TestNetworkLab$/^svc-3a6aa8$'`。

单独评分历史回归时，在旧采集目录和新回归结果目录之后追加 `--historical --controls reports/p14`。若另做同题对照，在关闭 `LAB_CALIBRATION` 后用不同目录记录相同匿名服务的回答，给校准轮评分命令追加 `--controls <对照目录>`。评分器只比较正常样本的相同题目，并分别列出正常、误报和证据不足的回答。校准轮的用量统计不含对照组。

## 复现

从仓库根目录用 PowerShell 7 运行。准备 WSL Ubuntu、Python 3.11 以上版本、iproute2、支持 netem 的内核、Go、已登录的原生 Codex CLI，并将 Prometheus 3.5.0 和 promtool 放入 PATH。每轮使用新的采集、存储和结果目录，重新采集前归档 `temp/p14-data`。采集需要创建独立网络命名空间的权限。子进程会检查命名空间和接口，只在独立回环设备上变更队列，进程退出后命名空间释放。

```powershell
wsl.exe -d Ubuntu -u root -- python3 -B tools/network-lab/collect.py
if ($LASTEXITCODE -ne 0) { throw "采集失败" }
promtool.exe tsdb create-blocks-from openmetrics temp/p14-data/samples.om temp/p14-blocks
if ($LASTEXITCODE -ne 0) { throw "时序数据导入失败" }
prometheus.exe --config.file=tools/network-lab/prometheus.yml --storage.tsdb.path=temp/p14-blocks --web.listen-address=127.0.0.1:19138
```

保持本地 Prometheus 运行。另开终端在仓库根目录运行下面的命令。此步骤会发起五次真实模型请求并消耗额度。常规 Go 测试不启用该实验。模型只能通过工具访问本轮指定的匿名服务。评分完成后在前一终端按 Ctrl+C 停止 Prometheus。

```powershell
$env:LAB_CODEX = (Get-Command codex.exe -ErrorAction Stop).Source
$env:LAB_DATA = (Resolve-Path temp/p14-data).Path
$env:LAB_RESULTS = (New-Item -ItemType Directory -Path reports/p14).FullName
go test -tags networklab -count=1 -timeout 17m -run '^TestNetworkLab$' -v ./internal/runner/codex
wsl.exe -d Ubuntu -- python3 -B tools/network-lab/score.py temp/p14-data reports/p14
```

Go 测试负责运行会话和记录调用。最终判定以评分程序及人工核对为准。评分程序核对内核队列状态、真值、调用范围、签名验证结果和指标值，任一案例不通过会返回退出码 1。
