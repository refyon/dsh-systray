#!/usr/bin/env node
/**
 * shot-shim.mjs：截图渲染器（render_shots.mjs）与站点实时预览（scripts/build_mock.mjs → docs/mock/）
 * 共用的「演示数据 + Wails 运行时桩」。
 *
 * 为什么共用：两边都必须让 src/frontend/dist 的**原样代码**跑起来（不改前端、不打补丁），
 * 演示值也必须完全一致——否则站点里的界面预览会和 README / 发布物料对不上。
 *
 * 脱敏：所有演示值都来自下面的 DEMO（演示邮箱 / C:\Users\demo / 虚构插件名 / 演示日志），
 * 不读取本机任何真实配置、账号或日志。
 */

// 固定渲染时钟：日志时间戳、同步时间等跟着它，出图才会年年一致（不泄露拍摄日期）。
export const FROZEN_NOW = new Date("2026-08-11T09:12:12");

// ==================== 演示数据（脱敏基准） ====================
// 与 Go 侧截图模式（src/app.go 的 sanitizeShot* / shotDemoLog / shotPlugins、
// src/account_runtime.go 的 shotAccountEmail/shotAccountSyncedAt）保持同一套演示值。
export const DEMO = {
  email: "demo@example.com",
  syncedAt: Math.floor(new Date("2026-01-01T09:30:00").getTime() / 1000),
  harnessDir: "C:\\Users\\demo\\.dsh",
  logPath: "C:\\Users\\demo\\AppData\\Roaming\\dsh-systray\\logs\\dsh-systray.log",
  appVersion: "1.1.0",
  harnessVersion: "0.1.1",  // 与已发布物料一致的中性演示版本（真实版本随环境变化，不进截图）
  // 桌面端重置（?mode=desktop 预览）：演示用安装包名与体积（中性示例，非真实产物信息）
  desktopPath: "C:\\Program Files\\DeepSeek Harness",
  desktopPrevVersion: "0.1.0-rc.2",
  desktopInstallerName: "deepseek-harness-0.1.1-win-x64.exe",
  desktopInstallerPath: "C:\\Users\\demo\\Downloads\\deepseek-harness-0.1.1-win-x64.exe",
  desktopInstallerSize: 289013760,
  port: 3080,
  webURL: "http://127.0.0.1:3080/",
  // 插件行 profile 留空：清单已按当前启动方式的环境过滤，行内不再标环境名（见 src/plugin_env.go）
  plugins: [
    { id: "chat-billing", name: "chat-billing", version: "1.2.0", spec: "^1.2.0", source: "npm", profile: "", canUpdate: true, reason: "", localDir: "", pendingLocal: false, ghostDisabled: false, disabled: false, disabledReason: "", pendingOp: "" },
    { id: "session-indexer", name: "session-indexer", version: "0.4.1", spec: "^0.4.1", source: "npm", profile: "", canUpdate: true, reason: "", localDir: "", pendingLocal: false, ghostDisabled: false, disabled: false, disabledReason: "", pendingOp: "" },
    { id: "prompt-assistant", name: "prompt-assistant", version: "0.7.3", spec: "github:example/prompt-assistant", source: "github", profile: "", canUpdate: true, reason: "", localDir: "", pendingLocal: false, ghostDisabled: false, disabled: false, disabledReason: "", pendingOp: "" },
    { id: "my-dev-tool", name: "my-dev-tool", version: "0.2.0", spec: "file:…/my-dev-tool", source: "file", profile: "", canUpdate: false, reason: "本地路径安装，无远程来源，无法更新", localDir: "", pendingLocal: false, ghostDisabled: false, disabled: false, disabledReason: "", pendingOp: "" },
    { id: "legacy-bundle", name: "legacy-bundle", version: "1.8.0", spec: "https://example.com/packages/legacy-bundle-1.8.0.tgz", source: "tarball", profile: "", canUpdate: false, reason: "以固定压缩包地址安装，无法判断更新", localDir: "", pendingLocal: false, ghostDisabled: false, disabled: false, disabledReason: "", pendingOp: "" },
  ],
  // 演示日志：与其它演示值口径一致（版本 = DEMO.appVersion，会话数 = GetResetStats.sessionCount）。
  // 行格式与统一日志一致：时间戳 [级别] [模块] 消息。
  demoLog: [
    "2026-08-11 09:12:01 [INFO] [app] dsh-systray v1.1.0 已启动（pid 12345）",
    "2026-08-11 09:12:02 [INFO] [app] 运行环境就绪：node v24.9.0 / pnpm 10.34.5",
    "2026-08-11 09:12:03 [INFO] [server] 正在启动 DeepSeek Harness Web 服务：127.0.0.1:3080",
    "2026-08-11 09:12:04 [INFO] [server] 服务已就绪，可在托盘「打开 Web UI」进入",
    "2026-08-11 09:12:05 [INFO] [app] 已检测到 12 个历史会话",
    "2026-08-11 09:12:07 [WARN] [app] 日志文件较大，已截断显示最近 4000 行",
    "2026-08-11 09:12:10 [INFO] [app] 导出完成：dsh-systray-export-20260811-091210-1a2b3c4d.zip",
    "2026-08-11 09:12:12 [INFO] [app] 已是最新版本（当前 v1.1.0）",
  ],
  // 英文态日志：与前端 main.js 的 SAMPLE_EN_LOG 同口径（截图模式的英文日志样例）
  demoLogEn: [
    "2026-08-11 09:12:01 [INFO] dsh-systray v1.1.0 starting (pid 12345)",
    "2026-08-11 09:12:02 [INFO] runtime ready: node v24.9.0 / pnpm 10.34.5",
    "2026-08-11 09:12:03 [server] starting DeepSeek Harness web service on 127.0.0.1:3080",
    "2026-08-11 09:12:04 [server] service ready — open the Web UI",
    "2026-08-11 09:12:05 [INFO] 12 session records detected",
    "2026-08-11 09:12:07 [WARN] log file is large; showing the most recent 4000 lines",
    "2026-08-11 09:12:10 [INFO] export finished: dsh-systray-export-20260811-091210-1a2b3c4d.zip",
    "2026-08-11 09:12:12 [INFO] already up to date (current v1.1.0)",
  ],
  // 文件同步（数据同步页的文件卡）：演示的是"把 harness 配置与记忆同步到多台设备"这件事——
  //   · .dsh（harness 数据目录：settings.yaml、profile 的 package.json、会话记录）
  //   · MEMORY.md（记忆）、SKILL.md（技能）
  //   · 接收目录里的条目（另一台设备同步过来的文件）
  // 全部是**中性示例**：路径统一 C:\Users\demo\…，不含任何真实账号、凭据、项目或插件名
  // （尤其不放 .credentials.yaml 之类凭据文件）。
  // 时间戳与 FROZEN_NOW 同口径（不泄露拍摄时间）。
  files: {
    syncedAt: Math.floor(new Date("2026-01-01T09:30:00").getTime() / 1000),
    mtime: Math.floor(new Date("2026-08-11T09:10:00").getTime() / 1000),
    receiveDir: "C:\\Users\\demo\\Documents\\DeepSeekSync",
    quotaUsed: 1234567,
    quotaLimit: 10 * 1024 * 1024,
    entries: [
      {
        id: "demo-entry-1", name: ".dsh", kind: "dir", isSource: true,
        path: "C:\\Users\\demo\\.dsh", size: 1184280, status: "synced", error: "",
        files: [
          { relPath: "settings.yaml", name: "settings.yaml", size: 1843, mtime: 0, status: "synced", error: "", blocked: false },
          { relPath: "profiles/web/package.json", name: "package.json", size: 2458, mtime: 0, status: "synced", error: "", blocked: false },
          { relPath: "sessions/2026-08-11.jsonl", name: "2026-08-11.jsonl", size: 1179979, mtime: 0, status: "synced", error: "", blocked: false },
        ],
      },
      {
        id: "demo-entry-2", name: "MEMORY.md", kind: "file", isSource: true,
        path: "C:\\Users\\demo\\dsh-workspace\\memory\\MEMORY.md", size: 6144, status: "synced", error: "",
        files: [{ relPath: "MEMORY.md", name: "MEMORY.md", size: 6144, mtime: 0, status: "synced", error: "", blocked: false }],
      },
      {
        id: "demo-entry-3", name: "SKILL.md", kind: "file", isSource: true,
        path: "C:\\Users\\demo\\dsh-workspace\\skills\\doc-export\\SKILL.md", size: 2048, status: "uploading", error: "",
        files: [{ relPath: "SKILL.md", name: "SKILL.md", size: 2048, mtime: 0, status: "uploading", error: "", blocked: false, speedBps: 1310720 }],
      },
      {
        id: "demo-entry-4", name: "notes.txt", kind: "file", isSource: false,
        path: "C:\\Users\\demo\\Documents\\DeepSeekSync\\notes.txt", size: 2048, status: "synced", error: "",
        files: [{ relPath: "notes.txt", name: "notes.txt", size: 2048, mtime: 0, status: "synced", error: "", blocked: false }],
      },
    ],
    pendingCount: 0,
    pendingFiles: [],
    // 远端改动自动落地的小字提示（时间 + 项数）
    remoteAppliedAt: Math.floor(new Date("2026-08-11T09:06:00").getTime() / 1000),
    remoteAppliedCount: 2,
  },
};


// ==================== 页面注入：Wails 运行时 + Go 绑定桩 ====================
/**
 * 真实程序里 window.runtime / window.go 由 Wails 注入；这里注入等价物，
 * 让 src/frontend/dist 的**原样代码**跑起来（不改前端、不打补丁）。
 */
export function shimSource(lang) {
  return `(() => {
  // 浏览器直开（docs/mock/）：页面 / 语言 / 滚动位置从 URL 参数取；
  // 截图渲染器走 CDP addScriptToEvaluateOnNewDocument 注入全局，无 query，行为不变。
  const Q = (() => { try { return new URLSearchParams(location.search); } catch { return new URLSearchParams(""); } })();
  if (Q.get("page") !== null) window.__shotPage = Q.get("page") || "";
  if (Q.get("scroll") !== null) window.__shotScroll = Q.get("scroll") || "";
  const CFG = { demo: ${JSON.stringify(DEMO)}, lang: (Q.get("lang") || ${JSON.stringify(lang)}), mode: Q.get("mode") || "" };
  const DESKTOP = CFG.mode === "desktop"; // ?mode=desktop：预览「启动方式 = Desktop UI」下的界面
  const D = CFG.demo;
  const listeners = new Map();
  const noop = () => {};
  const emptyLog = () => ({ lines: [], nextOffset: 0, reset: false });

  // Go 侧文案由 Go 按当前语言生成（src/i18n.go 的 T()）：垫片在**返回数据时**同样按 CFG.lang 出文案，
  // 于是「切换语言后有没有重新向 Go 拉数据」这件事就能被 check-frontend-lang.mjs 直接照出来。
  const EN_MAP = {
    "本地路径安装，无远程来源，无法更新": "Installed from a local path — no remote source, cannot update",
    "以固定压缩包地址安装，无法判断更新": "Installed from a fixed tarball URL — cannot tell whether an update exists",
  };
  const T = (s) => (CFG.lang === "en" ? (EN_MAP[s] || s) : s);

  const api = {
    // ---- 截图模式开关（真实程序由 DSH_SYSTRAY_SHOT_PAGE 提供）----
    GetShotPage: async () => window.__shotPage || "",
    GetShotScroll: async () => window.__shotScroll || "",

    // ---- 常规 ----
    GetConfig: async () => ({
      port: D.port, harnessDir: D.harnessDir, startupTimeoutSec: 300,
      updateMirror: "", harnessPrerelease: false, webURL: D.webURL,
      autostart: true, autostartLaunch: false,
      language: CFG.lang, curLang: CFG.lang === "auto" ? "zh" : CFG.lang,
      proxy: "",
      launchTarget: DESKTOP ? "desktop" : "auto", launchResolved: DESKTOP ? "desktop" : "web",
      desktopInstalled: DESKTOP, desktopVersion: DESKTOP ? D.harnessVersion : "", desktopPath: DESKTOP ? D.desktopPath : "",
      desktopRunning: false, desktopChannel: "nightly", desktopFeedURL: "",
    }),
    GetServiceState: async () => ({ state: "running", reason: "", webURL: D.webURL, runningPort: D.port, tokenFound: true }),
    GetVersions: async () => ({ app: D.appVersion, harness: D.harnessVersion, engine: DESKTOP ? "desktop" : "web" }),
    SetPort: noop, SetAutostart: noop, SetHarnessPrerelease: noop, SetUpdateMirror: noop,
    // 与 Go 侧 SetLanguage 同语义：解析偏好 → 生效语言，广播 lang:changed，其后各绑定按新语言返回数据。
    // 垫片里 auto 一律解析为 zh（真实程序按系统语言）；本机约定供 check-frontend-lang.mjs 模拟运行中切换。
    SetLanguage: (l) => {
      const pref = (l === "zh" || l === "en") ? l : "auto";
      CFG.lang = pref === "auto" ? "zh" : pref;
      window.runtime.EventsEmit("lang:changed", { pref, curLang: CFG.lang });
    },
    SetLaunchTarget: noop, SetHarnessDir: noop, SetStartupTimeoutSec: noop,

    // ---- 关于 ----
    GetInstalledPlugins: async () => D.plugins.map((p) => ({
      ...p,
      reason: T(p.reason), disabledReason: T(p.disabledReason), skippedReason: T(p.skippedReason),
    })),
    GetPendingPluginChanges: async () => [],
    GetPendingHarnessUpdate: async () => null,
    CheckPluginUpdate: async (id) => {
      const p = D.plugins.find((x) => x.id === id || x.name === id) || { name: id };
      const latest = p.name === "chat-billing" ? "1.4.0" : (p.version || "");
      return { name: p.name, current: p.version || "", latest, hasUpdate: latest !== p.version };
    },
    CheckSystrayUpdate: async () => ({ current: D.appVersion, latest: D.appVersion, hasUpdate: false, note: "", error: "" }),
    CheckHarnessUpdate: async () => ({ current: D.harnessVersion, latest: D.harnessVersion, hasUpdate: false, note: "", error: "" }),
    StartPluginUpdate: noop, RemovePlugin: noop, EnablePlugin: noop, ApplyLocalPluginUpdate: noop,
    DiscardPendingPluginChange: async () => true, DiscardAllPendingPluginChanges: async () => 0,
    StageHarnessUpdate: async () => "", DiscardPendingHarnessUpdate: async () => true,
    ApplyPendingPluginChanges: async () => true, RepairPluginSessionEvents: async () => ({ ok: true, files: 0, events: 0, remainingSessions: 0, remainingEvents: 0, reason: "" }),
    PickLocalPluginPath: async () => ({ error: "", canceled: true, path: "", version: "", current: "", relation: "" }),
    StartUpdate: noop, StartHarnessUpdate: noop, CancelUpdate: noop,
    InstallDesktopApp: noop, LaunchDesktopApp: noop, OpenDefaultUI: noop,

    // ---- 日志 ----
    GetLogFiles: async () => [{ name: "dsh-systray.log", path: D.logPath, exists: true, size: 4096 }],
    GetLogPath: async () => D.logPath,
    // 日志页英文态：与前端一致地展示样例英文日志（真实运行日志是诊断内容，不翻译）
    ReadLogTail: async () => ({
      lines: CFG.lang === "en" ? D.demoLogEn : D.demoLog,
      nextOffset: 4096, reset: false,
    }),
    ReadLogArchives: async () => emptyLog(),
    ClearLog: noop,

    // ---- 导出 / 导入 ----
    GetExportOptions: async () => ([
      { kind: "sessions", label: "所有历史会话", sub: "sessions.zip · ~/.dsh/sessions", selected: true },
      { kind: "plugins", label: "已安装的插件", sub: "plugins.zip · 通过 dsh add 安装的插件", selected: false },
      { kind: "files", label: "需要打包的文件目录", sub: "files.zip · 恢复时选择解压位置", selected: false },
    ]),
    PickExportDir: async () => "", PickSavePath: async () => "", StartExport: noop, OpenExportDir: noop,
    ImportPick: async () => ({
      // 与 Go 侧截图模式的 ImportPick 同口径（演示包名 + 条目标签）；
      // 路径是**真实数据**（与界面语言无关，Go 侧也不会按语言改路径），中英必须一致，
      // 否则 check-frontend-lang.mjs 会把「切换语言后路径没跟着变」误判成缺陷。
      path: "C:\\\\Users\\\\demo\\\\Downloads\\\\dsh-systray-export-20260903-091210-1a2b3c4d.zip",
      items: [
        { kind: "sessions", label: T("历史会话记录"), size: 2482124 },
        { kind: "plugins", label: T("已安装插件"), size: 1892356 },
        { kind: "files", label: T("自选文件目录"), size: 128512000 },
      ],
    }),
    GetImportItems: async () => [],
    PreviewRestore: async () => ({ canceled: true, conflict: false, conflicts: 0, tops: [], error: "" }),
    ApplyRestore: noop, CancelRestore: async () => "", RestoreBusy: async () => false, ImportInflight: async () => [],

    // ---- 网盘同步（同步 v2）：预览保持登录态，文件卡与语言交互场景才有数据 ----
    SyncV2Status: async () => ({
      provider: "onedrive", loggedIn: true, accountId: "demo", accountName: "Demo User", email: D.email,
      quotaUsed: D.files.quotaUsed, quotaTotal: D.files.quotaLimit, quotaFree: Math.max(0, D.files.quotaLimit - D.files.quotaUsed),
      quotaKnown: true, error: "",
    }),
    SyncV2SettingsStatus: async () => ({ initialized: true, pending: 0, syncing: false, applying: false, lastSyncAt: D.syncedAt, error: "" }),
    SyncV2SetProvider: async () => api.SyncV2Status(),
    SyncV2Logout: async () => ({ provider: "onedrive", loggedIn: false, accountId: "", accountName: "", email: "", quotaUsed: 0, quotaTotal: 0, quotaFree: 0, quotaKnown: false, error: "" }),

    // ---- 账号同步（脱敏：演示邮箱与固定同步时间）----
    AccountStatus: async () => ({
      loggedIn: true, email: D.email, deviceId: "", expireReason: "",
      lastSyncedAt: D.syncedAt, baselineDone: true, syncing: false, syncError: "",
      pendingOps: 0, pendingApply: false, pendingApplyCount: 0,
      applying: false, applyError: "", startupChecked: true, apiBase: "https://connect.dsh.dev",
    }),
    AccountRequestCode: async () => ({ expiresInSec: 600, resendAfterSec: 60 }),
    AccountVerify: async () => api.AccountStatus(),
    AccountLogout: async () => ({ loggedIn: false, email: "", deviceId: "", expireReason: "", lastSyncedAt: 0, baselineDone: false, syncing: false, syncError: "", pendingOps: 0, pendingApply: false, pendingApplyCount: 0, applying: false, applyError: "", startupChecked: true, apiBase: "" }),
    AccountSyncNow: async () => api.AccountStatus(),
    AccountApplyPending: async () => api.AccountStatus(),
    CancelSyncApply: noop,

    // ---- 文件同步（数据同步页的文件卡；演示条目见 DEMO.files）----
    FilesStatus: async () => {
      const F = D.files;
      const stamp = (m) => (m || F.mtime);
      return {
        loggedIn: true, syncing: false, applying: false, lastError: "",
        lastSyncedAt: F.syncedAt, quotaUsed: F.quotaUsed, quotaLimit: F.quotaLimit, quotaTier: "free",
        receiveDir: F.receiveDir,
        // 条目 mtime 与 Go 侧同口径：取条目内文件的最新修改时间（列表行小字要显示它）
        entries: F.entries.map((e) => {
          const files = e.files.map((f) => ({ ...f, mtime: stamp(f.mtime) }));
          return { ...e, mtime: Math.max(0, ...files.map((f) => f.mtime || 0)), files };
        }),
        pendingCount: F.pendingCount, pendingFiles: F.pendingFiles, blockedCount: 0,
        remoteAppliedAt: F.remoteAppliedAt, remoteAppliedCount: F.remoteAppliedCount,
      };
    },
    FilesAdd: async () => api.FilesStatus(),
    FilesSyncNow: async () => api.FilesStatus(),
    FilesApplyPending: async () => api.FilesStatus(),
    FilesRemoveEntry: async () => api.FilesStatus(),
    FilesRemovePath: async () => api.FilesStatus(),
    FilesRenameEntry: async () => api.FilesStatus(),
    FilesOpenEntry: noop,

    // ---- 帮助 / 重置 / 其它 ----
    WebTokenURL: async () => D.webURL,
    OpenWebUI: noop, RestartService: async () => true,
    GetResetStats: async () => ({ sessionCount: 12, pluginCount: 5 }),
    // web = The Reset target list comes from npm; desktop = official feed version + local installers
    // (see src/desktop_reset.go). ?mode=desktop 的预览据此渲染桌面端重置弹层。
    GetResetVersions: async () => (DESKTOP
      ? {
          form: "desktop", current: D.harnessVersion, default: D.harnessVersion, note: "",
          options: [
            { version: D.harnessVersion, localPath: D.desktopInstallerPath, size: D.desktopInstallerSize },
            { version: D.desktopPrevVersion },
          ],
        }
      : { form: "list", current: D.harnessVersion, options: [], default: D.harnessVersion, note: "" }),
    ResetHarness: noop, PickHarnessDir: async () => "", CopyToClipboard: noop, HideWindow: noop,
    // 桌面端重置（预览：选择本地安装包返回同一份演示安装包）
    ResetDesktopApp: noop,
    PickDesktopInstaller: async () => ({
      ok: true, canceled: false, path: D.desktopInstallerPath,
      fileName: D.desktopInstallerName, version: D.harnessVersion, size: D.desktopInstallerSize, error: "",
    }),
  };

  // 未列出的绑定：返回 resolved undefined，避免前端 await 报错。
  const handler = {
    get: (t, k) => (k in t ? t[k] : async () => undefined),
  };
  window.go = { main: { App: new Proxy(api, handler) } };

  // Wails runtime 最小实现（EventsOn / EventsEmit / BrowserOpenURL …）
  window.runtime = new Proxy({
    EventsOn: (name, cb) => { if (!listeners.has(name)) listeners.set(name, []); listeners.get(name).push(cb); return () => {}; },
    EventsOnMultiple: (name, cb) => window.runtime.EventsOn(name, cb),
    EventsOnce: (name, cb) => window.runtime.EventsOn(name, cb),
    EventsOff: (name) => listeners.delete(name),
    EventsOffAll: () => listeners.clear(),
    EventsEmit: (name, ...args) => { (listeners.get(name) || []).forEach((cb) => { try { cb(...args); } catch (e) { console.error(e); } }); },
    WindowSetAlwaysOnTop: noop, WindowSetLightTheme: noop, WindowSetDarkTheme: noop,
    WindowSetSystemDefaultTheme: noop, WindowSetTitle: noop, WindowShow: noop, WindowHide: noop,
    WindowCenter: noop, WindowSetSize: noop, WindowSetMinSize: noop, WindowSetMaxSize: noop,
    ClipboardSetText: async () => true, ClipboardGetText: async () => "",
    BrowserOpenURL: noop, Quit: noop, LogPrint: noop, LogTrace: noop, LogDebug: noop,
    LogInfo: noop, LogWarning: noop, LogError: noop, LogFatal: noop,
    Environment: async () => ({ buildType: "production", platform: "windows", arch: "amd64" }),
  }, { get: (t, k) => (k in t ? t[k] : noop) });

  // 固定渲染时钟：截图物料里不出现「拍摄当天」的日期。
  const FROZEN = ${FROZEN_NOW.getTime()};
  const RealDate = Date;
  const FrozenDate = function (...a) { return a.length ? new RealDate(...a) : new RealDate(FROZEN); };
  FrozenDate.prototype = RealDate.prototype;
  FrozenDate.now = () => FROZEN;
  FrozenDate.parse = RealDate.parse;
  FrozenDate.UTC = RealDate.UTC;
  window.Date = FrozenDate;
})();`;
}
