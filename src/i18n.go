package main

import "fmt"

// ==================== 界面语言（zh / en） ====================
// langPref 用户偏好：config.json 的 language 字段，取值 auto | zh | en。
//
//	config 未写该字段（旧版本升级 / 全新安装）时缺省 zh（简体中文），
//	仅在用户显式选择 auto（跟随系统）或 en 时才按对应语义生效。
//
// curLang  解析后的生效语言：zh | en。托盘菜单 / 原生弹窗 / splash 文案据此渲染
// （设置窗口内文案由前端 i18n 渲染，见 src/frontend/dist/main.js 的 tr()/fmt() 与 lang:changed）。
var (
	langPref = "auto"
	curLang  = "zh"
)

// normalizeLang 规整语言偏好；非法值回退 auto。
func normalizeLang(s string) string {
	switch s {
	case "zh", "en":
		return s
	default:
		return "auto"
	}
}

// resolveLang 把偏好解析为生效语言：auto 走系统检测（各平台实现 detectSystemLang）。
func resolveLang(pref string) string {
	if normalizeLang(pref) == "auto" {
		return detectSystemLang()
	}
	return normalizeLang(pref)
}

// currentLang 当前生效语言（zh/en）。
func currentLang() string { return curLang }

// ==================== Go 侧文案翻译（zh 字面量 → en 字典；命中失败回退原 zh） ====================
// 覆盖托盘菜单 / 服务状态 / 更新询问等高频原生 UI；其余文案随需求 3c 持续推进逐步补键。
var i18nEnMap = map[string]string{
	"服务启动失败":    "Service failed to start",
	"服务已停止":     "Service stopped",
	"服务启动中…":    "Service starting…",
	"后台服务状态":    "Background service status",
	"打开 Web UI": "Open Web UI",
	"打开网页端界面":   "Open the web interface",
	// 官方桌面端（启动方式 = desktop）相关文案，见 desktop_app.go。
	"打开 Desktop UI": "Open Desktop UI",
	"打开官方桌面端":       "Open the official Desktop app",
	"DeepSeek Harness 服务已就绪。\n是否立即打开 Desktop UI？": "DeepSeek Harness is ready.\nOpen Desktop UI now?",
	"DeepSeek Harness 服务已就绪。是否立即打开 Desktop UI？":   "DeepSeek Harness is ready. Open Desktop UI now?",
	"正在下载桌面端安装包…":                                 "Downloading the Desktop installer…",
	"正在启动安装程序…":                                   "Starting the installer…",
	"启动安装程序":                                      "Run installer",
	"打开安装包":                                       "Open installer",
	"无法准备安装包存放目录：":                                "Cannot prepare the installer folder: ",
	"下载桌面端安装包失败：":                                 "Failed to download the Desktop installer: ",
	"桌面端安装包校验失败：":                                 "Desktop installer verification failed: ",
	"启动安装程序失败：":                                   "Failed to start the installer: ",
	"安装包已下载：\n%s\n\n桌面端仍在运行，未启动安装程序。":             "Installer downloaded:\n%s\n\nThe Desktop app is still running, so the installer was not started.",
	"安装包已下载并启动安装程序：\n%s":                          "Installer downloaded and started:\n%s",
	"官方桌面端正在运行。\n\n安装程序会要求先退出桌面端（托盘图标右键 → 退出），否则无法完成安装。\n是否现在启动安装程序？": "The official Desktop app is running.\n\nThe installer requires it to be closed first (tray icon → Quit).\nRun the installer now?",
	"官方桌面端正在运行。\n\n安装前请先退出桌面端（菜单栏图标 → 退出），否则替换应用可能失败。\n是否现在打开安装包？":    "The official Desktop app is running.\n\nQuit it first (menu bar icon → Quit), or replacing the app may fail.\nOpen the installer now?",
	// 重置桌面端（desktop 启动方式的重置，见 desktop_reset.go）。
	"当前启动方式为 Web UI，请使用「重置服务」。":     "The current launch method is Web UI — use \"Reset service\" instead.",
	"正在批量处理插件（更新/删除），请等待完成后再重置桌面端。": "Plugins are being processed (update/remove). Wait for it to finish before resetting the Desktop app.",
	"选择官方桌面端安装包":                    "Select a Desktop installer",
	"官方桌面端安装包 (*%s)":                "Desktop installer (*%s)",
	"所有文件 (*.*)":                    "All files (*.*)",
	"正在准备桌面端安装包…":                   "Preparing the Desktop installer…",
	"正在重置官方桌面端…":                    "Resetting the official Desktop app…",
	"正在下载桌面端安装包 %s…":                "Downloading the Desktop installer %s…",
	"重置桌面端失败：":                      "Failed to reset the Desktop app: ",
	"正在结束正在运行的官方桌面端…":               "Closing the running Desktop app…",
	"已结束正在运行的官方桌面端":                 "The running Desktop app was closed",
	"已结束正在运行的官方桌面端（重装后已重新启动）":       "The running Desktop app was closed (and restarted after the reinstall)",
	"未能结束正在运行的官方桌面端，请手动退出后重试。":      "Could not close the running Desktop app; quit it manually and try again.",
	"正在覆盖安装到原路径 %s…":                "Installing in place to %s…",
	"覆盖安装未完成：%v":                    "In-place install did not finish: %v",
	"覆盖安装后的版本校验未通过：%v":              "Post-install version check failed: %v",
	"可手动运行安装包完成重装：\n%s":             "You can run the installer manually to finish:\n%s",
	"官方桌面端已重装完成：\n":                 "The Desktop app has been reinstalled:\n",
	"已覆盖安装到原路径：%s":                  "Installed in place at: %s",
	"已取消重置：清除数据需要先退出官方桌面端。\n\n安装包已就绪：\n%s\n\n退出桌面端后可再次重置。\n\n日志：%s": "Reset canceled: quit the Desktop app before clearing data.\n\nInstaller is ready:\n%s\n\nReset again after quitting the Desktop app.\n\nLog: %s",
	"继续重置": "Continue reset",
	"安装包已就绪，未启动安装程序：\n%s\n\n官方桌面端仍在运行。退出桌面端后双击该安装包即可完成重装到 %s。": "Installer is ready, but the installer was not started:\n%s\n\nThe Desktop app is still running. Quit it, then open this installer to reinstall %s.",
	"本机已有安装包":       "Local installer",
	"本次下载":          "Downloaded now",
	"你选择的本地安装包":     "Your selected installer",
	"官方桌面端已开始重装：\n": "Desktop app reinstall started:\n",
	"目标版本：%s":       "Target version: %s",
	"安装包（%s）：%s":    "Installer (%s): %s",
	"会话记录已清除":       "Session history cleared",
	"已安装插件已清除":      "Installed plugins cleared",
	"按安装向导完成安装后，桌面端即为所选版本。": "Once the installer wizard finishes, the Desktop app will be the selected version.",
	"\n· 会话记录清理失败：":         "\n· Failed to clear session history: ",
	"\n· 已安装插件清理失败：":        "\n· Failed to clear installed plugins: ",
	// 启动方式漂移与「偏好与实机不符」的询问（见 main.go / platform_*.go）。
	"官方桌面端已不可用，启动方式已回退为 Web UI。\n\n是否现在启动后台服务？": "The official Desktop app is no longer available, so the launch method fell back to Web UI.\n\nStart the background service now?",
	"启动服务": "Start service",
	"暂不启动": "Not now",
	"已检测到官方桌面端，启动方式已切换为 Desktop UI。\n\n是否停止后台 Web 服务？（桌面端自带引擎，继续运行只会占用端口）": "The official Desktop app was detected, so the launch method switched to Desktop UI.\n\nStop the background Web service? (The Desktop app ships its own engine; leaving it running only occupies a port.)",
	"停止服务": "Stop service",
	"保留服务": "Keep service",
	"启动方式设置为 Desktop UI，但本机未检测到官方桌面端。\n\n可以现在安装官方桌面端，或改用托盘自带的 Web UI。": "The launch method is set to Desktop UI, but the official Desktop app is not installed.\n\nYou can install it now, or switch to the tray-managed Web UI.",
	"启动方式设置为 Web UI，但本机已安装官方桌面端。\n\n是否改用 Desktop UI（官方桌面端）？":           "The launch method is set to Web UI, but the official Desktop app is installed.\n\nSwitch to Desktop UI?",
	"安装桌面端":                       "Install Desktop app",
	"改用 Web UI":                   "Use Web UI instead",
	"改用 Desktop UI":               "Use Desktop UI instead",
	"保持现状":                        "Keep current setup",
	"设置":                          "Settings",
	"打开设置窗口":                      "Open settings window",
	"退出":                          "Quit",
	"退出并关闭后台服务器":                  "Quit and stop the background server",
	"打开":                          "Open",
	"立即更新":                        "Update now",
	"稍后":                          "Later",
	"更新 Harness":                  "Update Harness",
	"保留后台服务":                      "Keep running",
	"重新启动":                        "Restart",
	"是否取消更新？":                     "Cancel the update?",
	"取消更新":                        "Cancel update",
	"继续更新":                        "Continue update",
	"所有历史会话":                      "All sessions",
	"已安装的插件":                      "Installed plugins",
	"文件目录":                        "File folders",
	"已安装的插件（%d 个）":                "Installed plugins (%d)",
	"正在更新插件 %s…":                  "Updating plugin %s…",
	"正在删除插件 %s…":                  "Removing plugin %s…",
	"正在更新本地插件 %s…":                "Updating local plugin %s…",
	"正在备份当前版本…":                   "Backing up current version…",
	"正在备份当前状态…":                   "Backing up current state…",
	"正在检查本地插件依赖…":                 "Checking local plugin dependencies…",
	"正在重启服务…":                     "Restarting service…",
	"正在尝试重新启用插件…":                 "Trying to re-enable plugin…",
	"更新失败，正在回退插件版本…":              "Update failed — rolling back plugin version…",
	"删除失败，正在回退…":                  "Remove failed — rolling back…",
	"正在重置 DeepSeek Harness…":      "Resetting DeepSeek Harness…",
	"DeepSeek Harness 已重置：\n":     "DeepSeek Harness has been reset:\n",
	"正在更新 DeepSeek Harness…":      "Updating DeepSeek Harness…",
	"正在更新 DeepSeek Harness 依赖…":   "Updating DeepSeek Harness dependencies…",
	"正在安装依赖…":                     "Installing dependencies…",
	"正在拉取 DeepSeek Harness 最新代码…": "Pulling latest DeepSeek Harness code…",
	"正在安装 harness 依赖…":            "Installing harness dependencies…",
	"正在构建 harness 前端…":            "Building harness frontend…",
	"正在回退代码…":                     "Rolling back code…",
	"启动校验失败，正在排查不兼容插件…":           "Boot check failed — inspecting incompatible plugins…",
	"服务启动受阻，正在尝试禁用部分插件…":          "Service startup is blocked — trying to disable some plugins…",
	"正在停止后台服务…":                   "Stopping background service…",
	"正在启动后台服务…":                   "Starting background service…",
	"启动未通过健康校验，正在修复插件依赖并重试…":                "Boot failed health check — repairing plugin dependencies and retrying…",
	"正在检查解压工具…":                             "Checking archive tool…",
	"正在启动服务…":                               "Starting service…",
	"运行环境就绪":                                "Runtime ready",
	"正在解压 Node.js 运行时…":                     "Extracting Node.js runtime…",
	"正在下载 Node.js 运行时（来源：%s，%.0f%%）…":       "Downloading Node.js runtime (source: %s, %.0f%%)…",
	"正在安装 pnpm 包管理器（registry %d/%d：%s）…":    "Installing pnpm (registry %d/%d: %s)…",
	"正在解压安装…":                               "Extracting & installing…",
	"正在校验更新包…":                              "Verifying update package…",
	"正在更新程序…":                               "Updating the app…",
	"正在重启后台服务…":                             "Restarting background service…",
	"正在准备更新…":                               "Preparing update…",
	"启动失败，正在回退到上次正常状态…":                     "Startup failed — rolling back to the last working state…",
	"正在准备全新安装…":                             "Preparing a fresh install…",
	"正在清空原 harness 目录…":                     "Clearing the harness directory…",
	"正在清除会话记录…":                             "Clearing session history…",
	"正在清除已安装的插件…":                           "Removing installed plugins…",
	"正在准备运行环境…":                             "Preparing runtime environment…",
	"正在下载 Node.js / pnpm 运行时（首次约 1-3 分钟）…":  "Downloading the Node.js / pnpm runtime (first run ~1-3 min)…",
	"正在安装 harness 依赖（首次约 2-5 分钟）…":          "Installing harness dependencies (first run ~2-5 min)…",
	"正在构建 harness 前端产物（首次约 1-3 分钟）…":        "Building harness frontend assets (first run ~1-3 min)…",
	"正在安装 DeepSeek Harness %s（首次约 2-5 分钟）…": "Installing DeepSeek Harness %s (first run ~2-5 min)…",
	"正在查询最新版本…":                             "Querying the latest version…",
	"正在重试启动后台服务…":                           "Retrying to start the background service…",
	"更新失败，正在回退到上一可用版本…":                     "Update failed — rolling back to the last working version…",
	"正在下载 %s…":                              "Downloading %s…",
	"历史会话记录":                                "Session history",
	"已安装插件":                                 "Installed plugins",
	"自选文件目录":                                "File folders",
	"未找到该插件，可能已被移除。":                        "Plugin not found — it may have been removed.",
	"检测到缺少运行依赖，但无法写入安装脚本。":                  "Missing runtime dependencies, but the installer script could not be written.",
	"未找到适用于当前系统的更新包。":                       "No update package found for this system.",
	"当前为开发版本（dev），未启用自动更新。":                 "This is a development build (dev) — automatic updates are disabled.",
	"DeepSeek Harness 已在运行中，请使用系统托盘图标操作。":   "DeepSeek Harness is already running — use the tray icon to manage it.",
	"是否停止后台 Web 服务？确定将停止服务并退出；保留后台服务仅关闭托盘，服务继续运行。":           "Stop the background web service? OK stops the service and quits; keeping it running only closes the tray while the service continues.",
	"发现新版本 %s（当前版本 %s）。\n是否立即下载并更新？":                         "New version %s available (current %s).\nDownload and update now?",
	"DeepSeek Harness 有新版本 %s（当前 %s）。\n是否先更新 Harness？":       "DeepSeek Harness %s is available (current %s).\nUpdate Harness first?",
	"是否停止后台 Web 服务？\n\n「确定」将停止服务并退出；\n「保留后台服务」仅关闭托盘，服务继续运行。": "Stop the background web service?\n\n“OK” stops the service and quits;\n“Keep running” closes the tray only and keeps the service.",
	"是否重启后台 Web 服务？\n重启期间 Web UI 会短暂不可用。":                    "Restart the background web service?\nThe Web UI will be briefly unavailable during restart.",

	"取消": "Cancel",
	// 私有仓库 GitHub 授权引导（原生弹窗，见 gh.go / platform_*.go）
	"登录 GitHub": "Sign in to GitHub",
	"插件 %s 来自私有仓库 %s。\n\n检查更新需要 GitHub 授权：点击「登录 GitHub」后会打开浏览器，一次性代码自动复制到剪贴板，粘贴即可。": "Plugin %s comes from the private repository %s.\n\nChecking for updates requires GitHub authorization: clicking “Sign in to GitHub” opens your browser and copies a one-time code to the clipboard — just paste it.",
	"GitHub 授权流程正在进行中，请先在浏览器中完成。":       "GitHub authorization is already in progress — please finish it in your browser.",
	"正在下载 GitHub CLI（首次约 15 MB）…":       "Downloading the GitHub CLI (first run ~15 MB)…",
	"正在下载 GitHub CLI（%.0f%%）…":          "Downloading the GitHub CLI (%.0f%%)…",
	"GitHub CLI 已就绪":                    "GitHub CLI is ready",
	"正在准备 GitHub 授权…":                   "Preparing GitHub authorization…",
	"请在浏览器中填入一次性代码：【%s】":                "Enter this one-time code in the browser: 【%s】",
	"请在浏览器中完成 GitHub 授权（一次性代码已复制到剪贴板）。": "Finish the authorization in your browser (the one-time code is already on your clipboard).",
	"正在重新连接 GitHub（第 %d/%d 次尝试）…":       "Reconnecting to GitHub (attempt %d of %d)…",
	"GitHub CLI 下载失败：":                  "GitHub CLI download failed: ",
	// 导入：恢复进行中禁止重新添加压缩包（否则导入项状态被复位）
	"正在恢复导入项，恢复期间不能重新添加压缩包。":                         "Restoring an import item — you can't add another archive until it finishes or is canceled.",
	"正在恢复导入项，请等待完成或先取消后再添加压缩包。":                      "Restoring an import item — wait for it to finish or cancel it before adding another archive.",
	"上一项恢复仍在收尾，请稍候再试。":                               "The previous restore is still finishing up — please try again in a moment.",
	"仍在回退到恢复前状态，请稍候…":                                "Still rolling back to the pre-restore state — please wait…",
	"服务端仍在处理，请稍候…":                                   "The service is still working on it — please wait…",
	"授权已完成，但未能读取到凭据。\n可在终端执行 gh auth status 查看登录状态。": "Authorization finished, but no credential could be read.\nRun gh auth status in a terminal to check the sign-in state.",
	"DeepSeek Harness 服务已就绪。\n是否立即打开 Web UI？":        "DeepSeek Harness service is ready.\nOpen the Web UI now?",
	"DeepSeek Harness 服务已就绪。是否立即打开 Web UI？":          "DeepSeek Harness service is ready. Open the Web UI now?",

	// 待应用插件变更（登记 → 应用）：窗口关闭/隐藏前的确认与相关提示
	"立即应用并重启": "Apply & restart now",
	"有 %d 项插件变更尚未应用。\n是否现在应用并重启服务？": "%d plugin change(s) are not applied yet.\nApply them now and restart the service?",
	"有 %d 项插件变更尚未应用。是否现在应用并重启服务？":   "%d plugin change(s) are not applied yet. Apply them now and restart the service?",
	"正在应用已登记的插件变更，请等待完成后再操作。":       "Pending plugin changes are being applied — please wait for it to finish.",
	"插件已不存在（可能已被删除或移除），本项已跳过":       "The plugin no longer exists (it may have been removed) — this change was skipped",
	"立即应用": "Apply now",
	"有 %d 项变更尚未应用（含 Harness 更新）。\n是否现在应用？": "%d change(s) are not applied yet (including a Harness update).\nApply them now?",
	"有 %d 项变更尚未应用（含 Harness 更新）。是否现在应用？":   "%d change(s) are not applied yet (including a Harness update). Apply them now?",
	"有 %d 项变更尚未应用（含桌面端更新）。\n是否现在应用？":       "%d change(s) are not applied yet (including a Desktop update).\nApply them now?",
	"有 %d 项变更尚未应用（含桌面端更新）。是否现在应用？":         "%d change(s) are not applied yet (including a Desktop update). Apply them now?",
	"已取消，剩余项保留在待应用。":                       "Canceled; remaining changes stay pending.",
	"正在应用待应用变更，请稍后再试。":                     "Pending changes are being applied — please try again shortly.",
	"正在更新，请等待完成后再试。":                       "An update is in progress — please try again when it finishes.",
	"正在更新，请等待完成后再操作。":                      "An update is in progress — please try again when it finishes.",
	"正在恢复导入内容，请等待完成后再操作。":                  "A restore is in progress — please try again when it finishes.",
	"未检测到官方桌面端，无法更新。":                      "The official desktop app was not found; cannot update.",
	"第三方桌面端更新信息不可用。":                       "Third-party desktop update information is unavailable.",
	"已是最新版本": "Already up to date",
	"无法获取 DeepSeek Harness 最新版本，请检查网络后重试。": "Could not get the latest DeepSeek Harness version. Check your network and try again.",
	"更新未完成。": "The update did not finish.",

	// 账号与数据同步
	"邮箱格式不正确":         "Enter a valid email address",
	"操作过于频繁，请稍后再试":    "Too many requests — please try again later",
	"验证码不正确":          "The verification code is incorrect",
	"验证码已过期，请重新获取":    "The code has expired — request a new one",
	"验证码尝试次数过多，请重新获取": "Too many attempts — request a new code",
	"验证码邮件发送失败，请稍后重试": "Failed to send the code email — please retry",
	"登录已失效，请重新登录":     "Your sign-in expired — please sign in again",
	"网络连接失败，请检查网络后重试": "Network error — check your connection and retry",
	"当前网络无法连接 Cloudflare，可能受网络限制。请切换到 OneDrive 后端后重试。": "Unable to reach Cloudflare on this network — it may be restricted. Switch to the OneDrive backend and try again.",
	"操作失败，请稍后重试": "Something went wrong — please retry",
	"已发送登录验证码":   "Verification code sent",
	"登录成功":       "Signed in",
	"退出登录":       "Signed out",
	"请求登录验证码失败":  "Failed to request the verification code",
	"登录失败":       "Sign-in failed",

	// 同步「重启生效」应用流程（进度视图 / 单项失败 / 中断自愈）
	"正在应用同步改动…":             "Applying synced changes…",
	"正在对齐账号同步数据…":           "Aligning account sync data…",
	"正在应用同步改动（%d/%d）：%s":    "Applying synced changes (%d/%d): %s",
	"网络异常，%d 秒后重试（第 %d 次）…": "Network hiccup — retrying in %ds (attempt %d)…",
	"有 %d 项同步改动应用失败：%s":     "%d synced change(s) failed to apply: %s",
	"有 %d 项同步改动应用失败：\n· %s\n\n失败项已保留为待生效，修复网络或稍后可再点「重启生效」续做。\n\n日志：%s": "%d synced change(s) failed to apply:\n· %s\n\nThe failed items stay pending — fix the network or click “Restart to apply” again later to continue.\n\nLog: %s",
	"应用已取消，剩余改动留待生效":                 "Apply canceled — the remaining changes stay pending",
	"同步改动应用已取消：已生效的改动保留，剩余改动留待下次应用。": "Synced-change apply was canceled: applied items are kept and the rest stay pending.",
	"正在应用同步改动，请稍候再试":                 "Synced changes are being applied — please try again shortly",
	"正在同步，请稍候再试":                     "A sync is already running — please try again shortly",
	"同步改动已是最新，无需应用":                  "Synced changes are already up to date",
	"开机自启动":      "Start at login",
	"预发布通道":      "Prerelease channel",
	"Harness 版本": "Harness version",
	"插件":         "Plugin",
	"目标版本为空":     "Target version is empty",
	"本机 Harness 为源码 checkout 形态，暂不支持自动同步版本（可在常规页手动处理）": "This machine runs Harness from a source checkout — automatic version sync is not supported (use the General page instead)",
	"安装 %s 未生效（当前仍为 %s）": "Installing %s did not take effect (still %s)",

	// 文件/文件夹同步（文件卡与相关对话框）
	"请先登录账号":          "Sign in to your account first",
	"选择要同步的文件夹":       "Choose a folder to sync",
	"选择要同步的文件":        "Choose a file to sync",
	"请选择文件夹":          "Please choose a folder",
	"请选择文件":           "Please choose a file",
	"路径不可用：":          "The path is unavailable: ",
	"接收目录不能作为同步来源":    "The receive folder cannot be used as a sync source",
	"该路径已在同步条目「%s」内":  "This path is already inside the sync entry “%s”",
	"该路径包含已同步的条目「%s」": "This path contains the synced entry “%s”",
	"条目不存在":           "The sync entry no longer exists",
	"已有同名条目":          "An entry with this name already exists",
	"名称不合法（不能包含 \\ / : * ? \" < > | 等字符，也不能是保留名）": "Invalid name (no \\ / : * ? \" < > | characters, and no reserved names)",
	"删除本机文件失败：":           "Failed to delete the local file: ",
	"该路径受保护，未删除本机文件":      "This path is protected — the local file was not deleted",
	"本机路径不可用":             "The local path is unavailable",
	"文件不存在（可能已被移动或删除）":    "The file does not exist (it may have been moved or deleted)",
	"读取失败：":               "Read failed: ",
	"读取目录失败：":             "Failed to read the folder: ",
	"可用容量不足":              "Not enough space left",
	"保留冲突副本失败：":           "Failed to keep a conflict copy: ",
	"重命名本机目录失败：":          "Failed to rename the local folder: ",
	"有 %d 项应用失败：%s":       "%d item(s) failed to apply: %s",
	"上传内容校验失败，请重试":        "Upload checksum mismatch — please retry",
	"同步对象不存在（可能已在其它设备删除）": "The synced item no longer exists (it may have been deleted on another device)",
	"服务端拒绝了该请求（参数不合法）":    "The server rejected the request (invalid parameters)",
	"服务端存储不可用，请稍后重试":      "Server storage is unavailable — please retry later",
	"服务端返回异常，请稍后重试":       "The server returned an error — please retry later",
	"选择打开方式":              "Choose an app",
	"该条目同步的是文件夹，请选择文件夹":   "This sync item is a folder — please pick a folder",
	"移动到哪个文件夹":            "Move into which folder",
	"移动到哪里":               "Move to",
	"该条目同步的是单个文件，请选择文件":   "This sync item is a single file — please pick a file",
	"接收目录本身不能作为同步位置":      "The receive folder itself cannot be used as a sync location",

	// 后台服务端口不可用（Windows 排除端口段 / 被其它程序占用，见 portcheck.go 与 askPortBlocked）
	"被系统保留（Windows 排除端口段）": "is reserved by Windows (excluded port range)",
	"已被其它程序占用":             "is already used by another program",
	"改用端口 %d":              "Use port %d",
	"重试":                   "Retry",
	"打开日志":                 "Show logs",
	"后台服务需要监听 127.0.0.1:%d，但该端口%s，服务无法启动。\n\n改用端口 %d 可立即恢复；若手机等设备按旧端口访问过，请同步更新地址。": "The background service needs to listen on 127.0.0.1:%d, but that port %s, so the service cannot start.\n\nSwitching to port %d restores it right away; if a phone or another device used the old port, update its address too.",

	// 关于页插件行说明（plugin_update.go 出口统一 T()，见插件行 Reason/DisabledReason/SkippedReason）。
	// 启动日志摘要这类诊断文本不在字典里，T() 会原样保留。
	"依赖声明为空，无法检查更新":                                    "No dependency spec — cannot check for updates",
	"本地路径安装，无远程来源，无法更新":                                "Installed from a local path — no remote source, cannot update",
	"npm 别名安装（npm:…），请先卸载后重新安装以获取更新":                   "Installed via npm alias (npm:…) — uninstall and reinstall to get updates",
	"以固定压缩包地址安装，无法判断更新":                                "Installed from a fixed tarball URL — cannot tell whether an update exists",
	"以外部链接安装，无法检查更新":                                   "Installed from an external URL — cannot check for updates",
	"非 GitHub 的 git 来源，无法检查更新":                         "Non-GitHub git source — cannot check for updates",
	"原依赖路径在本机不可用（已隐藏），请点「更新…」重新选择本地目录":                 "The original dependency path is unavailable on this machine (hidden) — click “Update…” to pick a local folder",
	"已自动禁用：其依赖的组件版本不满足该插件所需 API":                       "Automatically disabled: its dependencies do not satisfy the API this plugin requires",
	"与当前 harness 版本不兼容（启动日志存在加载错误）":                    "Incompatible with the current harness version (load error in the startup log)",
	"与当前 harness 版本不兼容（依赖组件不满足所需 API）":                 "Incompatible with the current harness version (dependencies do not satisfy the required API)",
	"与当前 harness 版本不兼容（启用后服务启动失败）":                     "Incompatible with the current harness version (the service failed to start after enabling)",
	"与当前 harness 版本不兼容或存在启动冲突（已自动禁用以保证服务启动，可在关于页重新启用）": "Incompatible with the current harness version or conflicting at startup (disabled automatically so the service starts; re-enable it on the About page)",
	"重新启用后启动校验未通过（已自动还原为禁用）":                           "Startup check failed after re-enabling (reverted to disabled automatically)",

	// 文件同步：打开文件失败的提示与「选择打开方式」面板文案（platform_darwin.go / account_files_bindings.go）。
	"选择用于打开该文件的应用：":         "Choose the app to open this file:",
	"本机没有可打开该文件的应用，请选择打开方式": "No app on this Mac can open this file. Choose an app to open it.",
	// 第三方（fork）桌面端构建：仅 macOS Intel，见 desktop_unofficial.go。
	"桌面端已被卸载":                  "Desktop app was uninstalled",
	"启动方式已改为自动检测":              "Launch method switched to automatic",
	"改用官方版本":                   "Use the official version",
	"下载第三方构建":                  "Download third-party build",
	"第三方构建（非官方）":               "Third-party build (unofficial)",
	"开始更新第三方桌面端构建":             "Updating the third-party Desktop build",
	"安装第三方桌面端构建":               "Installing the third-party Desktop build",
	"获取桌面端安装包信息失败：":            "Failed to get Desktop installer information: ",
	"更新清单中没有可用的安装包地址。":         "The update feed has no usable installer URL.",
	"官方桌面端更新信息不可用，无法回退到官方版本。":  "Official Desktop update information is unavailable; cannot fall back to the official version.",
	"官方桌面端安装包信息不可用，无法回退到官方版本。": "Official Desktop installer information is unavailable; cannot fall back to the official version.",
	"当前安装的是第三方构建（非官方）。重置将从官方源下载并覆盖为官方版本 %s；如需回到第三方构建，请在「更新桌面端」中确认。": "The installed Desktop app is a third-party (unofficial) build. Reset will download an official build %s and replace it; confirm via \"Update Desktop app\" to return to the third-party build.",
	"当前安装的是第三方构建（非官方）。选择目标版本后将重新下载并覆盖安装（默认 %s）。":                    "The installed Desktop app is a third-party (unofficial) build. The selected version will be downloaded and installed over it (default %s).",
	"列表中的「第三方构建」为非官方自动构建。":                                          "Entries marked as third-party builds are unofficial automated builds.",
	"正在重置第三方桌面端…":              "Resetting the third-party Desktop app…",
	"第三方桌面端已重装完成：\n":           "The third-party Desktop app has been reinstalled:\n",
	"第三方桌面端已开始重装：\n":           "The third-party Desktop app is being reinstalled:\n",
	"第三方构建缺少校验清单，已中止":          "The third-party build has no checksum manifest; aborted.",
	"第三方构建缺少校验和，已中止":           "The third-party build has no checksum; aborted.",
	"第三方构建 %s 没有可用的 macOS 安装包": "The third-party build %s has no available macOS installer.",

	"官方已停止 Intel Mac 版本更新（官方 Intel 最新为 %s），第三方自动构建提供了更新的版本 %s。是否下载第三方构建？": "Official Intel Mac builds have stopped updating (latest official Intel version: %s); the third-party automated build provides a newer version %s. Download the third-party build?",
}

// ghAuthPromptMsg 私有仓库插件的 GitHub 授权询问文案（gh.go 与测试共用）。
func ghAuthPromptMsg(plugin, repo string) string {
	return TF("插件 %s 来自私有仓库 %s。\n\n"+
		"检查更新需要 GitHub 授权：点击「登录 GitHub」后会打开浏览器，"+
		"一次性代码自动复制到剪贴板，粘贴即可。", plugin, repo)
}

// T 按当前生效语言翻译 zh 文案；无映射时回退原文（zh）。
func T(s string) string {
	if curLang != "en" {
		return s
	}
	if e, ok := i18nEnMap[s]; ok {
		return e
	}
	return s
}

// TF 同 T，但支持 fmt.Sprintf 风格占位（先取译文模板再格式化）。
func TF(tpl string, a ...interface{}) string {
	return fmt.Sprintf(T(tpl), a...)
}
