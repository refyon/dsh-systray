# AGENTS.md

仓库级协作约定。改这个仓库的代码前先读；本文覆盖不可变约定、构建与验证、改动纪律与性能红线。

## 不可变约定（改这些等于破坏兼容）

这些值承载用户已有环境，改动会导致老用户升级后状态丢失或行为异常。确需变更时，必须同时提供迁移路径并在 `docs/RELEASE_NOTES.md` 写明。

| 项 | 值 / 位置 |
| --- | --- |
| 用户配置文件名 | `config.json`，位于系统配置目录（Windows `%APPDATA%\dsh-systray`、macOS `~/Library/Application Support/dsh-systray`） |
| 登录态文件 | 同目录 `account.json`，权限 `0600` |
| 日志文件名 | `dsh-systray.log`（含轮转归档，日志页按完整路径读取） |
| Harness 数据目录 | `~/.dsh`（不迁移、不改名） |
| 开机自启 | Windows 注册表 `HKCU\Software\Microsoft\Windows\CurrentVersion\Run` 的 `DeepSeekHarness`；macOS 启动项（LaunchAgent） |
| 单实例互斥名 | `Local\dsh-systray-single-instance` |
| 导出包格式 | `dsh-systray-export-*.zip`，导入需兼容历史包（含旧版 `link:`/`file:` 依赖写法，见 `reconcileProfileDepsRepair`） |
| 更新包布局 | 压缩包根级 `dsh-systray.exe` / `dsh-systray.app`（带 `dist/` 前缀会报「更新包中缺少 …」） |
| 校验文件 | Release 资产含 `SHA256SUMS.txt`；更新前必须校验 |
| 自启动参数 | `--autostart`（静默启动，不显示窗口） |

## 构建与验证

命令在 `src/` 下执行（`go.mod`、`wails.json`、`build/`、`frontend/` 都在该目录）。

```bash
# 构建（Windows 也可用 scripts\build.ps1；必须走 wails build，纯 go build 会命中 Wails 错误桩并丢失图标）
cd src && wails build -s -clean -platform windows/amd64 -ldflags "-X main.appVersion=v1.1.0"

# 测试
cd src && go test ./...                      # Go 回归（服务守护 / 更新 / 同步 / 导入导出）
node scripts/check-frontend-i18n.mjs         # 文案键齐全
node scripts/check-frontend-files-card.mjs   # 文件列表纯函数
node scripts/check-frontend-lang.mjs         # 真实浏览器 7 页 × 中英基线
```

- `scripts/build.ps1` 是规范构建入口：先生成绑定再 `build -skipbindings`。
- **前端改动后必须跑 `node scripts/build_mock.mjs`**：官网轮播是 `docs/mock/` 的 iframe 实时预览，不同步就会漂移，`python scripts/verify_shots.py` 会失败（它同时验收站点预览同步与 README 动图）。
- 发布物料链路：`build_mock.mjs` → `render_shots.mjs` → `record_demo.mjs` + `encode_demo.mjs` → `verify_shots.py`（见 `scripts/recapture.cmd`）。动图编码需要 ffmpeg（`DSH_FFMPEG`、`--ffmpeg` 或 PATH）；找不到时 `recapture.cmd` 只跳过动图重录。
- README 首屏是 `docs/demo/settings-{zh,en}[-dark].apng` 演示动图，深浅两套按 GitHub 的 `#gh-light-mode-only` / `#gh-dark-mode-only` 分派（README 里的 `width="880"` 必须等于 1 倍抓图宽度，验收会比对）。录制=窗口 840×560 + 20px 背景板 + `var(--radius)` 圆角、1.5 倍图；**不做页面淡入**（无头 Chromium 的动画时间轴不随抓帧推进，会冻结成半透明脏帧），切页时把内容区滚回顶部。编码=256 色全局色板、不抖动、自行拼装**整画布**帧（ffmpeg 直出会做帧差分，产出局部帧 + dispose=BACKGROUND/blend=OVER，最终画面取决于浏览器的 APNG 合成实现）。界面改动后重跑这两个脚本。

## 改动纪律

- **注释与提交信息用中文**；面向用户的文案一律走 i18n（静态 `data-i18n` + `I18N_EN`，动态 `tr()`/`fmt()` + `I18N_DYN`）。
- **前端无源码**：直接改 `src/frontend/dist/{index.html,main.js,style.css}`。
- 涉及界面时遵循 `docs/DESIGN.md`：颜色/间距走 token、一屏一个主操作、状态齐全（hover/active/focus/disabled/loading/empty/error）、弹窗必须前台、触控目标 ≥44px。
- **新增 Go 导出方法后**：`wails generate module` 在本机可能静默不产出（exit 0 但无 `frontend/wailsjs`）。前端通过 `window.go.main.App.*` 运行时反射调用绑定，因此绑定文件缺失不影响出包；不要为了让生成器跑通而改构建流程。
- **启动方式双路径**（Web UI / 官方桌面端）：仅某一路径成立的条目用声明式标记 `data-only-web` / `data-only-desktop`，不要在 JS 里逐个判 id；具破坏性的操作（切换启动方式、重置）必须先 `confirmDialog`。
- 大改动先开 issue 讨论（[design_discussion](.github/ISSUE_TEMPLATE/design_discussion.yml)）再动手，避免返工。
- **发版不改文档版本**：`AGENTS.md`、`README.md`、`README.en.md` 里的版本示例固定为 `1.1.0`；发版只更新 `docs/RELEASE_NOTES.md` 与 `docs/index.html` 的版本 chip，不得为版本号改这三个文件。

## 性能与体量红线

- Web 界面仅监听 loopback；新增出网请求必须说明用途，并纳入代理（`proxy` 配置）与镜像（`updateMirror` / `mirrorBase`）路径。
- 日志页可处理大文件：走增量读取与虚拟滚动，禁止一次性全量传字符串到前端。
- 同步有容量上限（每账号 10 MB），超限只提示一次并暂停本轮，不要改成逐文件报错刷屏。
- 新增运行时依赖前先评估：安装包体积、首次启动时长（当前约 2–5 分钟）、是否需要管理员权限。
