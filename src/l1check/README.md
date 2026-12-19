# l1check

独立只读 L1 事后核查器（库＋命令），实现规格书 I-04（批 A，A2）。它不是网络服务：不注册、不暴露 `/spv2`、不进名册、没有线协议。

## 做什么

- Windows：调用 `OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION | SYNCHRONIZE = 0x101000, false, pid)`，读取当前内核的创建/退出时间原始 64 位 FILETIME 位型与零超时等待结果，与已存 `spawn_baselines.creation_filetime_raw` 逐位比较，返回规格书 §6.4 的结论枚举。
- 基线读取：自定义最小只读结构 `Baseline` ＋ `BaselineReader`，用 `file:...?mode=ro&_pragma=query_only(1)` 直连 shell 私有库只读 `spawn_baselines` 的四列（`baseline_id`、`pid`、`creation_filetime_raw`、`job_member_recorded`）；不 import 其他服务模块，不读取 `process_readings`，不建表、不写库、不改表。这是规格书 H7 对独立 L1 核查器的限定只读特许。
- 不终止任何进程；每次打开成功都用 `CloseHandle` 关闭自己的句柄。生产代码不引用 `GetExitCodeProcess`、`TerminateProcess`、`process_readings` 或任何退出码字段。
- POSIX：不提供 L1 保证，`Query` 与命令返回 `unsupported_no_guarantee`，前置标记为 `false`，不打开句柄、不伪装观测；不拒绝 shell 的命令执行（shell 的 POSIX 路径未改动）。

## 结论枚举

| `conclusion` | 条件 |
| --- | --- |
| `not_present_now` | 无有效基线 → 不会得到此值；有有效基线且 `OpenProcess` 失败、`GetLastError()==87` |
| `unknown` | 有有效基线且 `OpenProcess` 失败的错误码为 5 或任何其它值；`GetProcessTimes` 失败；`WaitForSingleObject` 失败；`ExitTime` 与零超时等待读数矛盾；无退出证据 |
| `unknown_no_baseline` | 基线缺失或非法（`baseline_id` 为空、`pid==0`、`creation_filetime_raw==0`）；不调用 `OpenProcess`，任何失败都不判死 |
| `not_original_process_now` | 打开成功、`GetProcessTimes` 成功，但当前 `CreationTime` 原始位型与基线逐位不等；该 PID 当前进程的任何读数不计到原进程 |
| `original_exited_at_query` | 创建位型相等，且 `ExitTime!=0` 与 `WaitForSingleObject(h,0)==WAIT_OBJECT_0(0)` 一致 |
| `original_alive_at_query` | 创建位型相等，且 `ExitTime==0` 与 `WaitForSingleObject(h,0)==WAIT_TIMEOUT(0x102)` 一致 |
| `unsupported_no_guarantee` | 非 Windows 构建；不附任何 L1 保证标识 |

创建时间相等绝不单独判存活：必须同时满足 `ExitTime==0` 且零超时等待为 `WAIT_TIMEOUT` 才得 `original_alive_at_query`。核查器从不读取退出码，`GetExitCodeProcess==259` 不参与任何分类。只读库读出的 `job_member_recorded` 仅用于下述机制推论辅助函数，不参与 L1 结论。

## 结果契约（E10）

`Result` 只含以下字段（JSON 同名，FILETIME 位型为 16 位小写十六进制字符串，避免 64 位整数在 JSON 数字中丢精度）：

| 字段 | 含义 |
| --- | --- |
| `conclusion` | 上表结论枚举，逐字取自规格书 |
| `baseline_creation_filetime_raw` | 有效基线的原始创建位型；无有效基线时为 0 |
| `observed_creation_filetime_raw` | 本次打开句柄读到的创建位型；未读到为 0 |
| `observed_exit_time_filetime_raw` | 本次打开句柄读到的退出时间原始位型，仅作本次退出判定的原始观测；未读到为 0。它不是 L2 最终退出时间，不能作为可独立引用的退出时间事实 |
| `open_last_error_raw` | `OpenProcess` 紧随的 `GetLastError` 原始码（成功时也原样记录） |
| `times_last_error_raw` | `GetProcessTimes` 紧随的 `GetLastError` 原始码 |
| `wait_raw` | `WaitForSingleObject(h,0)` 原始返回值；未执行等待时为 0 |
| `wait_last_error_raw` | `WaitForSingleObject` 紧随的 `GetLastError` 原始码 |
| `same_account_windows_precondition` | Windows 同账号基线的部署前置标记：仅 Windows 且基线有效时为 true。基线表无账号列，本工具不做 per-PID 令牌比对；同账号是 shell 创建基线的部署前置 |
| `queried_at` | 查询时刻（UTC，RFC3339Nano） |

**不返回**最终退出码、L2 最终退出时间、子进程/后代清单、Job 终止原因或任何 L2 `process_readings` 记录。退出码与最终退出时间只能引用 shell 的 S-13 `process_readings`。

## Job 机制推论（与 L1 结论分离）

`InferKillOnJobClose(baseline, holderAbsent)` 是给未来 L4 引用用的纯函数辅助，不属于 `Result`，命令行不暴露。只有在「基线有效且 `JobMemberRecorded==true`（S-12 的 `job_member_recorded=1`，shell 父作业按 A1 以 `KILL_ON_JOB_CLOSE` 持有）＋调用方证实作业持有者已不在」时才返回带 `label: "mechanism_inference"`、`mechanism: "kill_on_job_close"` 的推论文案；任一条件不满足返回零值/false。`holderAbsent` 必须由调用方独立证实（基线表无 shell PID，本函数不做内核查询）；推论不得写成事后从内核查到后代或终止原因。

## 命令行

```powershell
cd src/l1check
go run ./cmd/l1check -db ..\..\data\shell.db -baseline <baseline_id>
# 或 go build -o l1check.exe ./cmd/l1check 后：l1check.exe -db <shell.db> -baseline <baseline_id>
```

成功完成查询时向 stdout 输出一个 `Result` JSON 并以 0 退出（包括 `unknown*` 结论）；`-baseline` 为空按无基线返回 `unknown_no_baseline`，不访问库。库文件不存在、缺表或读取失败向 stderr 报错并以 1 退出，不创建库文件；参数用法错误以 2 退出。非 Windows 上直接输出 `unsupported_no_guarantee` JSON（不访问库）并退出 0。

## 测试

```powershell
cd src/l1check
go test -v ./... -count=1
```

- 公共用例（Windows/Linux 均运行）：只读 SQL 与位型往返、写尝试被拒与库文件字节不变、缺表/缺文件报错、`OpenProcess`/`GetProcessTimes`/`Wait` 注入错误码与读数组合表、创建位型不等、句柄关闭、API 字段/JSON 形状、生产源码无退出码/终止/读数表引用、机制推论条件与标签。
- Windows 真实进程用例：`TestWindowsRealExitedClosedNotPresentNow`（E04：exit 7 后关闭全部句柄得到真实 87）、`TestWindowsRealExitedReopenableAndAlive`（E06：句柄可重开的已退出进程 vs 真存活 sleeper）、`TestWindowsRealWrongCreationBitsNotOriginal`（E07：活 PID 配翻转最低位的基线）、`TestWindowsRealExit259VsAlive259`（E08：真实 exit 259 的已退出进程与探针 `GetExitCodeProcess==259` 的存活进程结论相反）。测试自身的探针读取退出码只存在于 `_test.go`，不进入生产路径。
- 非 Windows：上述 Windows 用例以 `t.Skip` 明确标记不适用；`TestPOSIXQueryUnsupportedNoGuarantee` 与命令行 `TestCLIPOSIXUnsupportedNoGuarantee` 在 Linux CI 运行，验证 `unsupported_no_guarantee` 且无保证标识、无观测值。
