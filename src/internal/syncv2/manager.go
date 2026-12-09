// Package syncv2 负责 Provider 登录、凭据恢复与 SyncSpace/Settings 的生命周期。
package syncv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"dsh-systray/internal/cloudsync"
)

type Config struct {
	Provider       cloudsync.ProviderKind
	OneDrive       cloudsync.OneDriveConfig
	Cloudflare     cloudsync.CloudflareConfig
	CredentialPath string
	DeviceID       string
	AccountID      string
	AccountName    string
	Email          string
}

type Status struct {
	Provider    string `json:"provider"`
	LoggedIn    bool   `json:"loggedIn"`
	AccountID   string `json:"accountId"`
	AccountName string `json:"accountName"`
	Email       string `json:"email"`
	QuotaUsed   int64  `json:"quotaUsed"`
	QuotaTotal  int64  `json:"quotaTotal"`
	QuotaFree   int64  `json:"quotaFree"`
	QuotaKnown  bool   `json:"quotaKnown"`
	Legacy      bool   `json:"legacy,omitempty"`
	Error       string `json:"error"`
}

type Manager struct {
	mu         sync.Mutex
	spaceMu    sync.Mutex
	cfg        Config
	provider   cloudsync.Provider
	creds      *cloudsync.FileCredentialStore
	token      cloudsync.TokenSet
	account    cloudsync.AccountInfo
	quota      cloudsync.Quota
	lastErr    string
	space      *cloudsync.Space
	spaceGen   uint64
	generation uint64
	// quotaAt 上次成功读取容量的时间（节流用，见 quotaRefreshTTL）
	quotaAt time.Time
}

func New(cfg Config) (*Manager, error) {
	provider, err := cloudsync.NewProvider(cloudsync.ProviderConfig{
		Kind:       cfg.Provider,
		OneDrive:   cfg.OneDrive,
		Cloudflare: cfg.Cloudflare,
	})
	if err != nil {
		return nil, err
	}
	return NewWithProvider(cfg, provider)
}

// NewWithProvider 用已构造的 Provider 创建 Manager（测试或自定义 Provider 用）。
func NewWithProvider(cfg Config, provider cloudsync.Provider) (*Manager, error) {
	if strings.TrimSpace(cfg.DeviceID) == "" {
		return nil, fmt.Errorf("%w: empty device id", cloudsync.ErrInvalidInput)
	}
	if provider == nil {
		return nil, fmt.Errorf("%w: nil provider", cloudsync.ErrInvalidInput)
	}
	creds, err := cloudsync.NewFileCredentialStore(cfg.CredentialPath)
	if err != nil {
		return nil, err
	}
	m := &Manager{cfg: cfg, provider: provider, creds: creds}
	m.account = cloudsync.AccountInfo{ID: cfg.AccountID, Name: cfg.AccountName, Email: cfg.Email}
	return m, nil
}

func (m *Manager) Config() Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

func (m *Manager) DeviceID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg.DeviceID
}

// quotaRefreshTTL 容量刷新的最短间隔：读容量要 1–2 个请求，而它只在界面上展示，没必要每轮同步都拉。
const quotaRefreshTTL = 5 * time.Minute

func (m *Manager) RefreshQuota(ctx context.Context) (cloudsync.Quota, error) {
	return m.refreshQuota(ctx, false)
}

// RefreshQuotaNow 强制刷新容量：删除条目/文件后云端已释放空间，界面要立刻反映（用户要求）。
func (m *Manager) RefreshQuotaNow(ctx context.Context) (cloudsync.Quota, error) {
	return m.refreshQuota(ctx, true)
}

func (m *Manager) refreshQuota(ctx context.Context, force bool) (cloudsync.Quota, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ensureFreshTokenLocked(ctx); err != nil {
		return m.quota, err
	}
	if m.token.AccessToken == "" {
		return m.quota, fmt.Errorf("%w: empty access token", cloudsync.ErrUnauthorized)
	}
	if !force && m.quota.Known && time.Since(m.quotaAt) < quotaRefreshTTL {
		return m.quota, nil
	}
	quota, err := m.provider.Quota(ctx, m.token)
	if err != nil {
		return m.quota, err
	}
	m.quota = m.withAppUsageLocked(ctx, quota)
	m.quotaAt = time.Now()
	return m.quota, nil
}

// withAppUsageLocked 用「应用目录自身占用」覆盖 quota.used。
//
// 服务端的 /me/drive quota.used 是异步聚合的，实测会停旧值十几小时（2026-12-09：目录实际 72.8 MB，
// 服务端仍报 64.4 MB），而应用目录的 size 是实时的。总容量仍用服务端的 quota.total。
// Provider 不支持（如 Cloudflare 由服务端自报配额）时原样返回。
func (m *Manager) withAppUsageLocked(ctx context.Context, quota cloudsync.Quota) cloudsync.Quota {
	usager, ok := m.provider.(interface {
		AppUsage(context.Context, cloudsync.TokenSet) (int64, error)
	})
	if !ok {
		return quota
	}
	used, err := usager.AppUsage(ctx, m.token)
	if err != nil {
		log.Printf("[syncv2] 读取同步目录占用失败（沿用服务端容量值）: %v", err)
		return quota
	}
	quota.Used = used
	if quota.Total > 0 {
		quota.Free = quota.Total - used
		if quota.Free < 0 {
			quota.Free = 0
		}
	}
	quota.Known = quota.Total > 0 || used > 0
	return quota
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *Manager) statusLocked() Status {
	providerID := string(m.cfg.Provider)
	if m.provider != nil {
		providerID = m.provider.ID()
	}
	return Status{
		Provider:    providerID,
		LoggedIn:    m.token.AccessToken != "",
		AccountID:   m.account.ID,
		AccountName: m.account.Name,
		Email:       m.account.Email,
		QuotaUsed:   m.quota.Used,
		QuotaTotal:  m.quota.Total,
		QuotaFree:   m.quota.Free,
		QuotaKnown:  m.quota.Known,
		Error:       m.lastErr,
	}
}

// Restore 从凭据文件恢复登录态；网络错误保留 token，401/403 视为失效。
func (m *Manager) Restore(ctx context.Context) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.generation++
	if m.cfg.AccountID == "" {
		return m.statusLocked(), nil
	}
	if m.provider == nil {
		return m.statusLocked(), fmt.Errorf("%w: provider is not configured", cloudsync.ErrInvalidInput)
	}
	token, ok, err := m.creds.Load(ctx, m.provider.ID(), m.cfg.AccountID)
	if err != nil {
		return m.statusLocked(), err
	}
	if !ok {
		return m.statusLocked(), nil
	}
	m.token = token
	if err := m.ensureFreshTokenLocked(ctx); err != nil {
		return m.statusLocked(), err
	}
	if err := m.refreshAccountLocked(ctx); err != nil {
		if isUnauthorized(err) {
			_ = m.creds.Delete(ctx, m.provider.ID(), m.cfg.AccountID)
			m.token = cloudsync.TokenSet{}
			m.lastErr = err.Error()
			return m.statusLocked(), err
		}
		// 账号信息刷新失败（Graph 连接被重置/EOF 等）不影响 token 与已缓存的账号：
		// 不把原始错误挂到界面，留给后台同步重试（2026-12-06 现场）。
		log.Printf("[syncv2] 恢复时刷新账号信息失败（沿用本机缓存）: %v", err)
	}
	m.lastErr = ""
	return m.statusLocked(), nil
}

func (m *Manager) ImportToken(ctx context.Context, provider cloudsync.ProviderKind, token cloudsync.TokenSet, accountID string) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.generation++
	if m.provider == nil {
		return m.statusLocked(), fmt.Errorf("%w: provider is not configured", cloudsync.ErrInvalidInput)
	}
	m.cfg.Provider = provider
	m.cfg.AccountID = accountID
	m.token = token
	if err := m.ensureFreshTokenLocked(ctx); err != nil {
		return m.statusLocked(), err
	}
	account, err := m.provider.Account(ctx, m.token)
	if err != nil {
		m.lastErr = err.Error()
		return m.statusLocked(), err
	}
	m.account = account
	if account.ID != "" {
		m.cfg.AccountID = account.ID
	}
	// 旧 Cloudflare 服务没有 /v1/store/quota；容量失败不影响恢复登录与本地文件列表。
	if quota, qerr := m.provider.Quota(ctx, m.token); qerr == nil {
		m.quota = m.withAppUsageLocked(ctx, quota)
		m.quotaAt = time.Now()
	}
	if err := m.creds.Save(ctx, m.provider.ID(), m.cfg.AccountID, m.token); err != nil {
		m.lastErr = err.Error()
		return m.statusLocked(), err
	}
	m.lastErr = ""
	return m.statusLocked(), nil
}

func (m *Manager) RequestEmailCode(ctx context.Context, email string) (int, int, error) {
	m.mu.Lock()
	provider := m.provider
	m.mu.Unlock()
	auth, ok := provider.(cloudsync.EmailAuth)
	if !ok {
		return 0, 0, fmt.Errorf("%w: provider does not support email auth", cloudsync.ErrUnsupported)
	}
	return auth.RequestEmailCode(ctx, email)
}

func (m *Manager) VerifyEmailCode(ctx context.Context, email, code string) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	auth, ok := m.provider.(cloudsync.EmailAuth)
	if !ok {
		return m.statusLocked(), fmt.Errorf("%w: provider does not support email auth", cloudsync.ErrUnsupported)
	}
	token, err := auth.VerifyEmailCode(ctx, email, code)
	if err != nil {
		return m.statusLocked(), err
	}
	m.generation++
	m.token = token
	if err := m.ensureFreshTokenLocked(ctx); err != nil {
		return m.statusLocked(), err
	}
	if err := m.refreshAccountLocked(ctx); err != nil {
		return m.statusLocked(), err
	}
	m.cfg.AccountID = m.account.ID
	if m.cfg.AccountID == "" {
		return m.statusLocked(), fmt.Errorf("%w: Cloudflare account id is empty", cloudsync.ErrInvalidInput)
	}
	if err := m.creds.Save(ctx, m.provider.ID(), m.cfg.AccountID, token); err != nil {
		return m.statusLocked(), err
	}
	m.lastErr = ""
	return m.statusLocked(), nil
}

func (m *Manager) BeginOneDriveAuth(ctx context.Context, redirectURI string) (cloudsync.AuthStart, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.provider == nil || m.provider.ID() != "onedrive" {
		return cloudsync.AuthStart{}, fmt.Errorf("%w: active provider is not OneDrive", cloudsync.ErrUnsupported)
	}
	return m.provider.BeginAuth(ctx, redirectURI)
}

func (m *Manager) CompleteOneDriveAuth(ctx context.Context, redirectURI, code, state, verifier string) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.generation++
	if m.provider == nil {
		return m.statusLocked(), fmt.Errorf("%w: provider is not configured", cloudsync.ErrInvalidInput)
	}
	token, err := m.provider.CompleteAuth(ctx, redirectURI, code, state, verifier)
	if err != nil {
		return m.statusLocked(), err
	}
	m.token = token
	if err := m.ensureFreshTokenLocked(ctx); err != nil {
		return m.statusLocked(), err
	}
	if err := m.refreshAccountLocked(ctx); err != nil {
		return m.statusLocked(), err
	}
	m.cfg.AccountID = m.account.ID
	if m.cfg.AccountID == "" {
		return m.statusLocked(), fmt.Errorf("%w: OneDrive account id is empty", cloudsync.ErrInvalidInput)
	}
	if err := m.creds.Save(ctx, m.provider.ID(), m.cfg.AccountID, token); err != nil {
		return m.statusLocked(), err
	}
	m.lastErr = ""
	return m.statusLocked(), nil
}

// Refresh 在 token 临近过期时刷新并保存。
func (m *Manager) Refresh(ctx context.Context) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.provider == nil {
		return m.statusLocked(), fmt.Errorf("%w: provider is not configured", cloudsync.ErrInvalidInput)
	}
	if m.token.RefreshToken == "" {
		return m.statusLocked(), fmt.Errorf("%w: no refresh token", cloudsync.ErrUnauthorized)
	}
	token, err := m.provider.Refresh(ctx, m.token.RefreshToken)
	if err != nil {
		return m.statusLocked(), err
	}
	m.token = token
	if m.cfg.AccountID != "" {
		if err := m.creds.Save(ctx, m.provider.ID(), m.cfg.AccountID, token); err != nil {
			return m.statusLocked(), err
		}
	}
	return m.statusLocked(), nil
}

func (m *Manager) Logout(ctx context.Context) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.generation++
	if m.cfg.AccountID != "" {
		_ = m.creds.Delete(ctx, m.provider.ID(), m.cfg.AccountID)
	}
	m.token = cloudsync.TokenSet{}
	m.account = cloudsync.AccountInfo{}
	m.quota = cloudsync.Quota{}
	m.lastErr = ""
	return m.statusLocked(), nil
}

func (m *Manager) CleanupLegacy(ctx context.Context) error {
	m.mu.Lock()
	token := m.token
	provider := m.provider
	m.mu.Unlock()
	if token.AccessToken == "" {
		return fmt.Errorf("%w: empty access token", cloudsync.ErrUnauthorized)
	}
	cleaner, ok := provider.(interface {
		CleanupLegacy(context.Context, cloudsync.TokenSet) error
	})
	if !ok {
		return fmt.Errorf("%w: legacy cleanup", cloudsync.ErrUnsupported)
	}
	return cleaner.CleanupLegacy(ctx, token)
}

func (m *Manager) Space(ctx context.Context) (*cloudsync.Space, error) {
	m.spaceMu.Lock()
	defer m.spaceMu.Unlock()

	m.mu.Lock()
	if err := m.ensureFreshTokenLocked(ctx); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if m.space != nil && m.spaceGen == m.generation {
		space := m.space
		m.mu.Unlock()
		return space, nil
	}
	generation := m.generation
	token := m.token
	deviceID := m.cfg.DeviceID
	provider := m.provider
	m.mu.Unlock()
	if token.AccessToken == "" {
		return nil, fmt.Errorf("%w: not logged in", cloudsync.ErrUnauthorized)
	}
	if provider == nil {
		return nil, fmt.Errorf("%w: provider is not configured", cloudsync.ErrInvalidInput)
	}
	store, err := provider.Store(ctx, token)
	if err != nil {
		return nil, err
	}
	space, err := cloudsync.NewSpace(store, deviceID, nil)
	if err != nil {
		return nil, err
	}
	if path := m.opCachePath(); path != "" {
		space.SetCachePath(path)
	}
	if err := space.Ensure(ctx); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.generation == generation {
		m.space = space
		m.spaceGen = generation
	}
	m.mu.Unlock()
	return space, nil
}

func (m *Manager) Settings(ctx context.Context) (*cloudsync.SettingsStore, error) {
	space, err := m.Space(ctx)
	if err != nil {
		return nil, err
	}
	return cloudsync.NewSettingsStore(space)
}

// opCachePath 操作日志本地缓存文件路径（与凭据同目录；按 provider + 账号分文件，切换账号/后端互不污染）。
//
// 冷启动时没有这份缓存，Space 只能把所有日志段逐个 GET 回来——几百个文件的空间在国内网络下要几分钟。
func (m *Manager) opCachePath() string {
	m.mu.Lock()
	cred := m.cfg.CredentialPath
	account := m.cfg.AccountID
	provider := string(m.cfg.Provider)
	if m.provider != nil {
		provider = m.provider.ID()
	}
	m.mu.Unlock()
	if strings.TrimSpace(cred) == "" || strings.TrimSpace(account) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(provider + "\x00" + account))
	return filepath.Join(filepath.Dir(cred), "opcache-"+hex.EncodeToString(sum[:8])+".json")
}

func (m *Manager) ensureFreshTokenLocked(ctx context.Context) error {
	if m.token.AccessToken == "" || m.token.ExpiresAt.IsZero() {
		return nil
	}
	if time.Until(m.token.ExpiresAt) > 5*time.Minute {
		return nil
	}
	if m.token.RefreshToken == "" {
		return nil
	}
	token, err := m.provider.Refresh(ctx, m.token.RefreshToken)
	if err != nil {
		return err
	}
	m.token = token
	// Access token 已更换：旧 Space 缓存仍持有旧 token，必须丢弃，否则后续设置/文件同步会持续 401。
	m.space = nil
	m.spaceGen = 0
	m.generation++
	if m.cfg.AccountID != "" {
		if err := m.creds.Save(ctx, m.provider.ID(), m.cfg.AccountID, token); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) refreshAccountLocked(ctx context.Context) error {
	account, err := m.provider.Account(ctx, m.token)
	if err != nil {
		return err
	}
	m.account = account
	// 容量不是登录必需（AppFolder 权限甚至读不到 /me/drive），失败时保留旧值。
	if quota, qerr := m.provider.Quota(ctx, m.token); qerr == nil {
		m.quota = m.withAppUsageLocked(ctx, quota)
		m.quotaAt = time.Now()
	}
	return nil
}

func isUnauthorized(err error) bool {
	return errors.Is(err, cloudsync.ErrUnauthorized)
}
