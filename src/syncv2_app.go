package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dsh-systray/internal/cloudsync"
	"dsh-systray/internal/syncv2"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const (
	defaultOneDriveRedirect = "http://localhost:53682/oauth/callback"
	// 内置公共客户端应用注册（非 secret；用于让用户无需填写 Client ID/Entra ID）。
	defaultOneDriveClientID = "32176966-d6cf-46f7-92ba-ffd21ca13e64"
	defaultOneDriveTenant   = "common"

	syncV2NetworkBlockedPrefix = "SYNCV2_NETWORK_BLOCKED:"
	syncV2RateLimitedPrefix    = "SYNCV2_RATE_LIMITED:"
)

func syncV2CloudflareAuthError(err error) error {
	if err == nil || syncProviderPref != "cloudflare" {
		return err
	}
	var rl *cloudsync.RateLimitError
	if errors.As(err, &rl) {
		seconds := rl.RetryAfterSec
		if seconds <= 0 {
			seconds = 60
		}
		return fmt.Errorf("%s%d", syncV2RateLimitedPrefix, seconds)
	}
	return syncV2CloudflareNetworkError(err)
}

func syncV2CloudflareNetworkError(err error) error {
	if err == nil || syncProviderPref != "cloudflare" || !errors.Is(err, cloudsync.ErrNetwork) {
		return err
	}
	return fmt.Errorf("%s%s", syncV2NetworkBlockedPrefix, T("当前网络无法连接 Cloudflare，可能受网络限制。请切换到 OneDrive 后端后重试。"))
}

var (
	syncProviderPref           string
	syncOneDriveClientID       string
	syncOneDriveTenant         string
	syncOneDriveRedirect       string
	syncCloudflareURL          string
	syncAccountID              string
	syncAccountName            string
	syncAccountEmail           string
	syncDeviceID               string
	syncV2Mu                   sync.Mutex
	syncV2Mgr                  *syncv2.Manager
	syncV2Err                  string
	syncV2ActiveFlag           atomic.Bool
	syncV2DeviceIDValue        atomic.Value
	fileSyncV2LoggedOut        atomic.Bool
	syncV2LegacyCleanupPending atomic.Bool
	syncV2LegacyCleanupMu      sync.Mutex
	syncV2StartupPending       atomic.Bool
	syncV2StartupEpoch         atomic.Int64
)

// AuthStartInfo 是暴露给前端的 OAuth 授权参数（不含 token）。
type AuthStartInfo struct {
	URL          string `json:"url"`
	State        string `json:"state"`
	CodeVerifier string `json:"codeVerifier"`
	RedirectURI  string `json:"redirectUri"`
}

type SyncV2CodeResult struct {
	ExpiresInSec   int `json:"expiresInSec"`
	ResendAfterSec int `json:"resendAfterSec"`
}

func loadSyncV2Config(cfg appConfig) {
	syncProviderPref = strings.ToLower(strings.TrimSpace(cfg.SyncProvider))
	if syncProviderPref == "" {
		if accountLoggedIn() {
			syncProviderPref = "cloudflare"
		} else {
			syncProviderPref = "onedrive"
		}
	}
	if syncProviderPref != "cloudflare" && syncProviderPref != "onedrive" {
		syncProviderPref = "onedrive"
	}
	syncOneDriveClientID = strings.TrimSpace(cfg.SyncOneDriveClientID)
	syncOneDriveTenant = strings.TrimSpace(cfg.SyncOneDriveTenant)
	if syncOneDriveTenant == "" {
		syncOneDriveTenant = "common"
	}
	syncOneDriveRedirect = strings.TrimSpace(cfg.SyncOneDriveRedirect)
	if syncOneDriveRedirect == "" {
		syncOneDriveRedirect = defaultOneDriveRedirect
	}
	syncCloudflareURL = strings.TrimSpace(cfg.SyncCloudflareURL)
	syncAccountID = strings.TrimSpace(cfg.SyncAccountID)
	syncAccountName = strings.TrimSpace(cfg.SyncAccountName)
	syncAccountEmail = strings.TrimSpace(cfg.SyncAccountEmail)
	syncV2LegacyCleanupPending.Store(cfg.SyncLegacyPending)
	if syncProviderPref == "cloudflare" && syncAccountID == "" && !accountLoggedIn() {
		syncProviderPref = "onedrive"
	}
	syncDeviceID = strings.TrimSpace(cfg.SyncDeviceID)
}

func syncV2RememberAccount(st syncv2.Status) {
	changed := false
	if st.AccountID != "" && st.AccountID != syncAccountID {
		syncAccountID = st.AccountID
		changed = true
	}
	if st.AccountName != "" && st.AccountName != syncAccountName {
		syncAccountName = st.AccountName
		changed = true
	}
	if st.Email != "" && st.Email != syncAccountEmail {
		syncAccountEmail = st.Email
		changed = true
	}
	if changed {
		saveCurrentConfig()
	}
}

func (a *App) SyncV2Status() syncv2.Status {
	syncV2Mu.Lock()
	defer syncV2Mu.Unlock()
	if syncV2ActiveFlag.Load() && syncV2Mgr != nil {
		st := syncV2Mgr.Status()
		if st.LoggedIn {
			return st
		}
	}
	if accountLoggedIn() {
		legacy := legacyCloudflareSnapshot()
		return syncv2.Status{
			Provider: "cloudflare", LoggedIn: true, Legacy: true,
			AccountID: legacy.UserID, AccountName: legacy.Email, Email: legacy.Email,
		}
	}
	if syncV2Mgr != nil {
		return syncV2Mgr.Status()
	}
	return syncv2.Status{Provider: syncProviderPref, Error: syncV2Err}
}

func (a *App) SyncV2SetProvider(provider string) (syncv2.Status, error) {
	syncV2Mu.Lock()
	defer syncV2Mu.Unlock()
	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "" {
		p = "onedrive"
	}
	switch p {
	case "onedrive", "cloudflare":
	default:
		return syncv2.Status{}, fmt.Errorf("%w: unknown sync provider %q", cloudsync.ErrInvalidInput, provider)
	}
	if p != syncProviderPref {
		syncAccountID = ""
	}
	syncProviderPref = p
	syncV2Mgr = nil
	syncV2ActiveFlag.Store(false)
	syncV2StartupPending.Store(false)
	syncV2Err = ""
	syncV2LegacyCleanupPending.Store(false)
	saveCurrentConfig()
	return a.syncV2StatusLocked(), nil
}

func (a *App) SyncV2SetOneDriveConfig(clientID, tenant, redirectURI string) (syncv2.Status, error) {
	syncV2Mu.Lock()
	defer syncV2Mu.Unlock()
	syncOneDriveClientID = strings.TrimSpace(clientID)
	syncOneDriveTenant = strings.TrimSpace(tenant)
	if syncOneDriveTenant == "" {
		syncOneDriveTenant = "common"
	}
	syncOneDriveRedirect = strings.TrimSpace(redirectURI)
	if syncOneDriveRedirect == "" {
		syncOneDriveRedirect = defaultOneDriveRedirect
	}
	syncV2Mgr = nil
	syncV2ActiveFlag.Store(false)
	syncV2StartupPending.Store(false)
	syncV2Err = ""
	saveCurrentConfig()
	return a.syncV2StatusLocked(), nil
}

func (a *App) SyncV2SetCloudflareConfig(baseURL string) (syncv2.Status, error) {
	syncV2Mu.Lock()
	defer syncV2Mu.Unlock()
	syncCloudflareURL = strings.TrimSpace(baseURL)
	syncV2Mgr = nil
	syncV2ActiveFlag.Store(false)
	syncV2StartupPending.Store(false)
	syncV2Err = ""
	saveCurrentConfig()
	return a.syncV2StatusLocked(), nil
}

func syncCloudflareBaseURL() string {
	if syncCloudflareURL != "" {
		return syncCloudflareURL
	}
	return accountAPIBase()
}

func (a *App) SyncV2RequestEmailCode(email string) (SyncV2CodeResult, error) {
	syncV2Mu.Lock()
	mgr, err := a.syncV2ManagerLocked()
	syncV2Mu.Unlock()
	if err != nil {
		return SyncV2CodeResult{}, err
	}
	expires, resend, err := mgr.RequestEmailCode(context.Background(), email)
	if err != nil {
		err = syncV2CloudflareAuthError(err)
		syncV2Mu.Lock()
		syncV2Err = err.Error()
		syncV2Mu.Unlock()
		return SyncV2CodeResult{}, err
	}
	return SyncV2CodeResult{ExpiresInSec: expires, ResendAfterSec: resend}, nil
}

func (a *App) SyncV2VerifyEmailCode(email, code string) (syncv2.Status, error) {
	syncV2Mu.Lock()
	mgr, err := a.syncV2ManagerLocked()
	syncV2Mu.Unlock()
	if err != nil {
		return a.SyncV2Status(), err
	}
	status, err := mgr.VerifyEmailCode(context.Background(), email, code)
	if err != nil {
		err = syncV2CloudflareAuthError(err)
		syncV2Mu.Lock()
		syncV2Err = err.Error()
		syncV2Mu.Unlock()
		return status, err
	}
	syncV2Mu.Lock()
	syncAccountID = status.AccountID
	syncV2RememberAccount(status)
	syncV2ActiveFlag.Store(true)
	syncV2StartupPending.Store(true)
	syncV2StartupEpoch.Add(1)
	fileSyncV2LoggedOut.Store(false)
	fileSyncOnV2AccountLogin(status.AccountID, syncProviderPref)
	syncV2SettingsOnAccountSwitch(status.AccountID, syncProviderPref)
	fileSyncKick()
	syncV2Err = ""
	if syncProviderPref == "cloudflare" {
		syncV2LegacyCleanupPending.Store(true)
	}
	saveCurrentConfig()
	syncV2Mu.Unlock()
	go syncV2SettingsBackgroundOnce()
	return status, nil
}

func (a *App) SyncV2BeginOneDriveAuth() (AuthStartInfo, error) {
	syncV2Mu.Lock()
	defer syncV2Mu.Unlock()
	mgr, err := a.syncV2ManagerLocked()
	if err != nil {
		return AuthStartInfo{}, err
	}
	start, err := mgr.BeginOneDriveAuth(context.Background(), syncOneDriveRedirect)
	if err != nil {
		return AuthStartInfo{}, err
	}
	return AuthStartInfo{URL: start.URL, State: start.State, CodeVerifier: start.CodeVerifier, RedirectURI: start.RedirectURI}, nil
}

func (a *App) SyncV2CompleteOneDriveAuth(code, state, codeVerifier string) (syncv2.Status, error) {
	syncV2Mu.Lock()
	defer syncV2Mu.Unlock()
	mgr, err := a.syncV2ManagerLocked()
	if err != nil {
		return a.syncV2StatusLocked(), err
	}
	status, err := mgr.CompleteOneDriveAuth(context.Background(), syncOneDriveRedirect, code, state, codeVerifier)
	if err != nil {
		syncV2Err = err.Error()
		return status, err
	}
	syncAccountID = status.AccountID
	syncV2RememberAccount(status)
	syncV2ActiveFlag.Store(true)
	syncV2StartupPending.Store(true)
	syncV2StartupEpoch.Add(1)
	fileSyncV2LoggedOut.Store(false)
	fileSyncOnV2AccountLogin(status.AccountID, syncProviderPref)
	syncV2SettingsOnAccountSwitch(status.AccountID, syncProviderPref)
	fileSyncKick()
	syncV2Err = ""
	saveCurrentConfig()
	go syncV2SettingsBackgroundOnce()
	return status, nil
}

func (a *App) SyncV2Refresh() (syncv2.Status, error) {
	syncV2Mu.Lock()
	defer syncV2Mu.Unlock()
	mgr, err := a.syncV2ManagerLocked()
	if err != nil {
		return a.syncV2StatusLocked(), err
	}
	status, err := mgr.Refresh(context.Background())
	if err != nil {
		syncV2Err = err.Error()
		return status, err
	}
	syncV2Err = ""
	return status, nil
}

func (a *App) SyncV2Logout() (syncv2.Status, error) {
	syncV2Mu.Lock()
	defer syncV2Mu.Unlock()
	legacyLoggedIn := accountLoggedIn()
	if syncV2Mgr != nil {
		_, _ = syncV2Mgr.Logout(context.Background())
	}
	if legacyLoggedIn {
		_, _ = a.AccountLogout()
	}
	syncAccountID = ""
	syncV2Mgr = nil
	syncV2ActiveFlag.Store(false)
	syncV2StartupPending.Store(false)
	fileSyncV2LoggedOut.Store(true)
	syncV2Err = ""
	syncV2LegacyCleanupPending.Store(false)
	syncProviderPref = "onedrive"
	saveCurrentConfig()
	return a.syncV2StatusLocked(), nil
}

func (a *App) syncV2StatusLocked() syncv2.Status {
	if syncV2Mgr != nil {
		return syncV2Mgr.Status()
	}
	return syncv2.Status{Provider: syncProviderPref, Error: syncV2Err}
}

func (a *App) syncV2ManagerLocked() (*syncv2.Manager, error) {
	if syncV2Mgr != nil {
		return syncV2Mgr, nil
	}
	if syncProviderPref == "" {
		syncV2Err = "sync provider is not configured"
		return nil, fmt.Errorf("%w: sync provider is not configured", cloudsync.ErrInvalidInput)
	}
	if err := a.ensureSyncDeviceIDLocked(); err != nil {
		syncV2Err = err.Error()
		return nil, err
	}
	configPath := configFilePath()
	if configPath == "" {
		err := fmt.Errorf("%w: cannot resolve config path", cloudsync.ErrInvalidInput)
		syncV2Err = err.Error()
		return nil, err
	}
	redirect := syncOneDriveRedirect
	if redirect == "" {
		redirect = defaultOneDriveRedirect
	}
	clientID := syncOneDriveClientID
	if clientID == "" {
		clientID = defaultOneDriveClientID
	}
	tenant := syncOneDriveTenant
	if tenant == "" {
		tenant = defaultOneDriveTenant
	}
	mgr, err := syncv2.New(syncv2.Config{
		Provider: cloudsync.ProviderKind(syncProviderPref),
		OneDrive: cloudsync.OneDriveConfig{
			ClientID:    clientID,
			Tenant:      tenant,
			RedirectURI: redirect,
		},
		Cloudflare: cloudsync.CloudflareConfig{
			BaseURL: syncCloudflareBaseURL(),
		},
		CredentialPath: filepath.Join(filepath.Dir(configPath), "sync-credentials.json"),
		DeviceID:       syncDeviceID,
		AccountID:      syncAccountID,
		AccountName:    syncAccountName,
		Email:          syncAccountEmail,
	})
	if err != nil {
		syncV2Err = err.Error()
		return nil, err
	}
	syncV2Mgr = mgr
	syncV2DeviceIDValue.Store(syncDeviceID)
	syncV2Err = ""
	return mgr, nil
}

func (a *App) ensureSyncDeviceIDLocked() error {
	if syncDeviceID != "" {
		return nil
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return err
	}
	syncDeviceID = hex.EncodeToString(buf)
	saveCurrentConfig()
	return nil
}

func legacyCloudflareSnapshot() accountState {
	accountMu.Lock()
	defer accountMu.Unlock()
	return accountCur
}

// syncV2ImportLegacyCloudflare 把 1.4.1 的 Cloudflare account.json 登录态导入 v2，
// 保留本机 filesync 清单并把文件重新登记到 .dsh-systray 空间。
func syncV2ImportLegacyCloudflare(ctx context.Context) bool {
	legacy := legacyCloudflareSnapshot()
	if legacy.Token == "" || legacy.UserID == "" {
		return false
	}
	syncV2Mu.Lock()
	if syncAccountID != "" {
		syncV2Mu.Unlock()
		return false
	}
	syncProviderPref = "cloudflare"
	syncAccountID = legacy.UserID
	if syncDeviceID == "" && legacy.DeviceID != "" {
		syncDeviceID = legacy.DeviceID
	}
	mgr, err := app.syncV2ManagerLocked()
	syncV2Mu.Unlock()
	if err != nil {
		log.Printf("[syncv2] 旧账号迁移初始化失败: %v", err)
		fileSyncV2LoggedOut.Store(false)
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	token := cloudsync.TokenSet{
		AccessToken:  legacy.Token,
		RefreshToken: legacy.Token,
		TokenType:    "Bearer",
	}
	if legacy.TokenExpiresAt > 0 {
		token.ExpiresAt = time.Unix(legacy.TokenExpiresAt, 0)
	}
	st, err := mgr.ImportToken(cctx, cloudsync.ProviderCloudflare, token, legacy.UserID)
	if err != nil {
		log.Printf("[syncv2] 旧账号迁移失败，保留旧登录态: %v", err)
		fileSyncV2LoggedOut.Store(false)
		return false
	}
	if _, err := mgr.Space(cctx); err != nil {
		// 新 /v1/store 尚未部署或不可用：不要清旧账号，继续走旧后端。
		log.Printf("[syncv2] 新同步空间不可用，保留旧同步: %v", err)
		syncV2Mu.Lock()
		syncV2Mgr = nil
		syncAccountID = ""
		syncV2ActiveFlag.Store(false)
		syncV2StartupPending.Store(false)
		fileSyncV2LoggedOut.Store(false)
		syncV2Err = ""
		saveCurrentConfig()
		syncV2Mu.Unlock()
		return false
	}
	syncV2Mu.Lock()
	syncV2Mgr = mgr
	syncAccountID = st.AccountID
	syncV2RememberAccount(st)
	syncV2ActiveFlag.Store(true)
	syncV2StartupPending.Store(true)
	syncV2StartupEpoch.Add(1)
	fileSyncV2LoggedOut.Store(false)
	saveCurrentConfig()
	syncV2Mu.Unlock()

	fileSyncOnV2AccountLogin(st.AccountID, "cloudflare")
	fileSyncForceReupload()
	syncV2SettingsOnAccountSwitch(st.AccountID, "cloudflare")
	accountMu.Lock()
	accountCur = accountState{}
	accountMu.Unlock()
	_ = clearAccountState()
	syncV2LegacyCleanupPending.Store(true)
	saveCurrentConfig()
	log.Printf("[syncv2] 已迁移 1.4.1 Cloudflare 登录态与本地文件清单")
	if appCtx != nil {
		wruntime.EventsEmit(appCtx, "syncv2:changed", nil)
	}
	fileSyncKick()
	go syncV2SettingsBackgroundOnce()
	return true
}

func syncV2FilesReadyForLegacyCleanup() bool {
	fileSyncMu.Lock()
	defer fileSyncMu.Unlock()
	if fileSyncCur.LastSyncedAt == 0 || fileSyncCur.LastError != "" {
		return false
	}
	for _, e := range fileSyncCur.Entries {
		for _, m := range e.Files {
			if m.Sha256 == "" {
				continue
			}
			if m.SyncedSha != m.Sha256 || m.Error != "" || m.Blocked {
				return false
			}
		}
	}
	return true
}

func syncV2MaybeCleanupLegacy() {
	if !syncV2LegacyCleanupPending.Load() || syncProviderPref != "cloudflare" {
		return
	}
	if !syncV2FilesReadyForLegacyCleanup() {
		return
	}
	syncV2LegacyCleanupMu.Lock()
	defer syncV2LegacyCleanupMu.Unlock()
	if !syncV2LegacyCleanupPending.Load() {
		return
	}
	syncV2Mu.Lock()
	mgr := syncV2Mgr
	syncV2Mu.Unlock()
	if mgr == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	err := mgr.CleanupLegacy(ctx)
	cancel()
	if err != nil {
		log.Printf("[syncv2] 清理旧版 Cloudflare 数据失败，稍后重试: %v", err)
		return
	}
	syncV2LegacyCleanupPending.Store(false)
	saveCurrentConfig()
	log.Printf("[syncv2] 已清理旧版 Cloudflare 文件数据")
	fileSyncKick()
	if appCtx != nil {
		wruntime.EventsEmit(appCtx, "syncv2:changed", nil)
	}
}

func syncV2RestoreBackground(ctx context.Context) { // 不因启动恢复失败而主动禁用文件同步；只有显式登出才置位离线。
	syncV2StartupPending.Store(true)
	syncV2StartupEpoch.Add(1)
	fileSyncV2LoggedOut.Store(false)
	if syncV2ImportLegacyCloudflare(ctx) {
		return
	}
	syncV2Mu.Lock()
	if syncProviderPref == "" {
		syncV2Mu.Unlock()
		syncV2StartupPending.Store(false)
		return
	}
	mgr, err := app.syncV2ManagerLocked()
	syncV2Mu.Unlock()
	if err != nil {
		log.Printf("[syncv2] 初始化失败: %v", err)
		syncV2StartupPending.Store(false)
		return
	}
	go func() {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		_, restoreErr := mgr.Restore(cctx)
		if restoreErr != nil {
			log.Printf("[syncv2] 恢复登录态失败: %v", restoreErr)
		}
		st := mgr.Status()
		accountID := st.AccountID
		if accountID == "" {
			accountID = syncAccountID
		}
		syncV2Mu.Lock()
		syncV2RememberAccount(st)
		syncV2Mu.Unlock()
		if st.LoggedIn {
			// 网络/配额读取失败时 token 仍然有效：保留登录态，文件同步继续可尝试。
			syncV2ActiveFlag.Store(true)
			syncV2StartupPending.Store(true)
			syncV2StartupEpoch.Add(1)
			fileSyncV2LoggedOut.Store(false)
			if st.Provider == "cloudflare" {
				syncV2LegacyCleanupPending.Store(true)
				saveCurrentConfig()
			}
			log.Printf("[syncv2] 已恢复 %s 登录态", st.Provider)
			fileSyncOnV2AccountLogin(accountID, syncProviderPref)
			syncV2SettingsOnAccountSwitch(accountID, syncProviderPref)
			fileSyncKick()
			syncV2SettingsBackgroundOnce()
		} else {
			syncV2ActiveFlag.Store(false)
			syncV2StartupPending.Store(false)
			syncV2StartupPending.Store(false)
		}
		if appCtx != nil {
			wruntime.EventsEmit(appCtx, "syncv2:changed", nil)
		}
	}()
}
