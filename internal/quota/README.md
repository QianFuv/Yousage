# 订阅额度

## 原生适配器

额度与历史费用相互独立：

- **Codex**：`initialize` / `account/read` / `account/rateLimits/read`，不发起模型请求。
  额度读取返回 JSON-RPC 错误时，在原有截止时间内间隔 100 毫秒最多重试一次；错误只保留数字代码和
  归类（authentication / rate-limited / network / server / unknown），不保存原始消息或 stderr。
  初始化、账户和额度查询共享 25 秒总时限，诊断日志分阶段记录耗时、超时和取消，不记录原始回复。
- **Claude**：受控的 `initialize` / `get_usage` 控制协议，见 `internal/provider/claudeprobe`。
  控制协议没有额度时读取 `.credentials.json` 登录并请求 `/api/oauth/usage`。登录距离过期不足 15 分钟（覆盖后台刷新间隔）时，
  Yousage 用 refresh token 向 `platform.claude.com/v1/oauth/token` 自行刷新，不等 Claude Code；轮换后的 token 原子写回，
  保留文件中的其他字段，期间 refresh token 已被 Claude Code 改动则不覆盖。刷新失败时，未过期的 token 继续使用，
  已过期的报告需要重新 `/login`。
  CLI 报告 `tokenSource` 为 `CLAUDE_CODE_OAUTH_TOKEN`（`claude setup-token` 生成的长期 token，只有
  `user:inference` scope，无法读取用量接口）且没有额度时，从配置目录的 `settings.json` 的 `env` 或进程环境变量取得
  该 token，发送 `max_tokens: 0` 的 `/v1/messages` 请求（不产生输出，只计几十个输入 token），从
  `anthropic-ratelimit-unified-5h-*` / `7d-*` 响应头读取 5 小时和 7 天额度。这是唯一会发起模型请求的路径，拿不到按模型
  划分的周额度。找不到 token 时结果为 `unsupported`，附带说明和 Claude.ai 用量页链接。

- **Antigravity**：运行 `agy usage --json`（agy 1.5.22 起支持，30 秒时限），只取 Gemini 组的 5 小时和每周额度，
  Claude 与 GPT 组不显示。同时以 10 秒时限运行 `agy login --status` 读取登录邮箱，失败时邮箱留空、不影响额度。
  两条命令都不发起模型请求。找不到 `agy` 可执行文件时结果为 `unsupported`，不会显示为探测失败。

百分比会被截断到有效范围；Codex 主额度不包含 Spark 等模型专属额度；重置时间保留 Provider 的原始单位；
Claude 的分区窗口保留稳定 ID。探测失败时保留上次成功的额度条，
只有明确的“不支持”结果才会替换它。没有变化的稀疏更新保留检查时间。格式错误的显式 null
不会被悄悄当成不支持的账户。

原生子进程由 `managedprocess` 管理（Windows 上原子地加入 Job Object，Unix 上使用进程组和自有管道），
所有路径都会结束子孙进程并排空、关闭管道。系统凭据库的子进程通过继承的 stdin 而不是命令行参数传递凭据。

测试不发起真实的模型请求或重置请求，覆盖分片与关联的响应、超时、脱敏、账户身份、结构错误，
以及 Windows 上父进程、子进程和孙进程的结束。

## 额度中心

CLIProxyAPI 使用相对于来源的管理接口 `auth-files`、`api-call` 和 `reset-quota`。
Provider 请求体 / 数据是 JSON 字符串，由额度中心替换其中的 `$TOKEN$`。同时最多请求 4 个账户。
重置券查询失败时保留额度窗口；账户列表失败和单个账户失败分开记录。管理密钥保存在系统凭据库中，
由应用通过回调提供，不会序列化到前端配置。

## 合并与汇总

账户依次按 Provider + 规范化邮箱、凭据指纹、来源身份合并。窗口和重置券分别按解析出的时间取最新值。
额度中心的重置路由优先，因为兑换必须同时清除路由冷却。汇总时各账户等权，保留固定的稀疏列，
节奏和重置占比按有计时的成员计算。时长分钟数必须是非负整数，额度中心的秒数除以 60 不为整数时拒绝该值。

## 重置券

重置操作使用确定的身份：额度中心使用 UUIDv5 账户 / 重置券身份，原生账户使用调用方持久化的幂等键。
刷新和重置串行执行，等待结束后重新读取当前配置。已确认的结果不会重放；失败或未知的结果需要用户显式重试。
原生兑换前会重新核对所选邮箱。兑换成功但随后刷新失败或处于冷却中时，作为警告而不是兑换失败。
应用层持久化恢复状态并在前端确认；测试从不消耗真实的重置券。

## 周期价值

`cycle_value.go` 与 `cycle_prior.go` 按观测到的重置把额度观测划分为周期，对额度百分比变化与同期
API 等值费用做稳健拟合，得到整个周期的价值估计和受实际花费约束的不确定区间。已完成的周期作为先验，
数据较少时向先验收缩；检测到额度调整（新的周期结构）时不参考旧周期。归属不确定的花费只计入上界。
