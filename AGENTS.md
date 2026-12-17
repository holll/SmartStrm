# AGENTS.md — SmartStrm-Go 协作指南

适用范围：整个仓库。项目把 OpenList/AList 目录映射成供 Emby/Jellyfin 使用的本地 `.strm` 文件，保持纯 Go、SQLite、单二进制和内嵌管理页的交付方式。用户用法见 [README](README.md)，设计和接口见 [架构文档](docs/architecture.md)与 [API 文档](docs/api.md)。文档与实现不一致时，先核对源码和测试，再随行为改动更新文档。

## 从哪里入手

| 任务 | 入口 |
| --- | --- |
| 启动装配、参数、内嵌页面 | [`cmd/server/main.go`](cmd/server/main.go)、[`cmd/server/web/`](cmd/server/web/) |
| 管理 API、认证和 SSE | [`internal/api/`](internal/api/) |
| 任务互斥、取消、Cron 和日志 | [`internal/task/`](internal/task/) |
| 扫描、生成、复制与托管产物清理 | [`internal/generator/`](internal/generator/) |
| OpenList/AList 分页、精确查询和限速 | [`internal/driver/`](internal/driver/) |
| 配置快照、插件覆盖和 SQLite 持久化 | [`internal/config/`](internal/config/)、[`internal/plugins/`](internal/plugins/)、[`internal/db/`](internal/db/) |
| 任务触发与 Emby 删除同步 | [`internal/webhook/`](internal/webhook/) |

## 修改时必须保留的行为

- **本地同步**：只有扫描完整、产物在清单中且本地内容未被修改、远端精确查询确认对象不存在时，才可清理托管产物。列表缺项、过滤、查询失败和 HTTP 层的 404 都不能作为删除证据。保留无归属的现有文件，并遵守 `keep_local_asset`。维持输出目录边界、同名冲突预检与临时文件写入后再替换的策略。
- **重建、清除、批量替换是不同操作**：兼容 `overwrite` 的重建只写 STRM，不复制或清理刮削文件，不改任务配置；保留重建时的目录缓存失效。整目录清除是独立的破坏性操作，必须保留明确确认。运行任务与输出目录工具共用互斥规则，不在任务管理器锁内做 I/O。
- **Emby 删除同步**：区分 Emby 的 Windows/POSIX 路径、本地文件系统路径和上游 POSIX 路径。保留路径映射和允许范围验证；只能删除通过刷新列表和精确查询确认的唯一同名文件，不能删除目录，也不要猜测自定义 STRM 名称的源扩展名。
- **配置和会话**：并发读取走配置快照；持久化失败不得发布未保存的配置。退出只撤销当前会话及其 SSE；改密撤销全部会话和流，且旧密码校验结果不能在改密后签发新会话。不要在代码、测试样本或提交中放入真实 token、密码、数据库或媒体数据。
- **日志与前端**：区分正常结束、取消、故障和需要重连/重同步的情况；日志续接保留游标和截断提示。前端使用原生 HTML/CSS/JS 和本地静态资源，不需要 npm 构建。界面改动检查桌面和手机（含 320 CSS px、短横屏和长名称），确认触控操作可达、弹窗/侧栏的键盘焦点可返回、局部表格滚动不造成整页横向溢出。

## 开发与验证

Go 版本以 [`go.mod`](go.mod#L3) 为准。修改的 Go 文件用 `gofmt` 格式化；现代化先审查 `go fix -diff`，不要为了清空建议而改变并发、序列化或错误处理语义。

```bash
go test ./...
go test -race ./...              # 涉及任务、配置、会话或 SSE 时
go vet ./...
go fix -diff ./...               # 只预览；存在补丁时退出非零
node --check cmd/server/web/app.js
node --test cmd/server/web/app.test.cjs
CGO_ENABLED=0 go build -o build/smartstrm ./cmd/server  # Linux/macOS；Windows 可指定 .exe
```

- 先跑受影响包的测试，再按改动范围跑上述全量检查。只改文档时检查本地链接、命令和 `git diff --check` 即可。涉及 API、SQLite 或删除行为时补正常与拒绝路径用例；移动端交互改动不能只依靠 Node 测试，还应做浏览器验证。
- 测试使用 `t.TempDir()`、假驱动或 `httptest`。无需真实套接字的 OpenList 响应测试可使用 `httptest.NewTestServer` 和它的客户端；限速时序优先用 `testing/synctest`。不得用生产 OpenList/Emby、真实媒体库或已有数据库验证删除、清除等操作。
- 手动启动时使用隔离的运行目录与端口：程序会相对运行目录创建 `data/data.db`，默认生成根目录为 `./strm`。不要提交 `data/`、`strm/` 或构建产物。

## 提交与发布

提交前核对工作区与暂存 diff，只暂存本次范围内的文件。仅在明确要求时提交或推送；推送分支不等于发布，不自动打标签或创建 Release。当前 [GitHub 工作流](.github/workflows/release.yml) 仅由 `v*` 标签推送触发发布，目标为 Linux amd64、Windows amd64、macOS amd64/arm64。
