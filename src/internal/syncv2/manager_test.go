package syncv2

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"dsh-systray/internal/cloudsync"
)

func TestManagerOneDriveLifecycle(t *testing.T) {
	ctx := context.Background()
	cur := cloudsync.NewFakeProvider()
	path := filepath.Join(t.TempDir(), "sync-credentials.json")
	creds, err := cloudsync.NewFileCredentialStore(path)
	if err != nil {
		t.Fatalf("NewFileCredentialStore: %v", err)
	}
	mgr := &Manager{cfg: Config{Provider: cloudsync.ProviderOneDrive, DeviceID: "dev-a"}, provider: cur, creds: creds}

	status, err := mgr.CompleteOneDriveAuth(ctx, "", "fake-code", "state", "verifier")
	if err != nil {
		t.Fatalf("CompleteOneDriveAuth: %v", err)
	}
	if !status.LoggedIn || status.AccountID != "fake-user" || !status.QuotaKnown {
		t.Fatalf("status = %+v", status)
	}
	if mgr.Config().AccountID != "fake-user" {
		t.Fatalf("account id not recorded: %+v", mgr.Config())
	}

	settings, err := mgr.Settings(ctx)
	if err != nil {
		t.Fatalf("Settings: %v", err)
	}
	if _, err := settings.Put(ctx, "autostart", true); err != nil {
		t.Fatalf("Put: %v", err)
	}

	reloaded := &Manager{cfg: Config{Provider: cloudsync.ProviderOneDrive, DeviceID: "dev-a", AccountID: "fake-user"}, provider: cur, creds: creds}
	status, err = reloaded.Restore(ctx)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !status.LoggedIn || status.AccountName == "" {
		t.Fatalf("restored status = %+v", status)
	}
	settings2, err := reloaded.Settings(ctx)
	if err != nil {
		t.Fatalf("Settings reloaded: %v", err)
	}
	merged, err := settings2.ReadMerged(ctx)
	if err != nil {
		t.Fatalf("ReadMerged: %v", err)
	}
	if got := string(merged["autostart"].Value); got != "true" {
		t.Fatalf("autostart = %s", got)
	}

	if _, err := reloaded.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	oldSpace, err := reloaded.Space(ctx)
	if err != nil {
		t.Fatalf("Space before refresh: %v", err)
	}
	reloaded.mu.Lock()
	reloaded.token.ExpiresAt = time.Now().Add(time.Minute)
	reloaded.token.RefreshToken = "fake-refresh"
	reloaded.mu.Unlock()
	if _, err := reloaded.Space(ctx); err != nil {
		t.Fatalf("Space after expired token: %v", err)
	}
	reloaded.mu.Lock()
	gotAccess := reloaded.token.AccessToken
	newSpace := reloaded.space
	reloaded.mu.Unlock()
	if oldSpace == newSpace {
		t.Fatal("Space cache was not invalidated after token refresh")
	}
	if gotAccess != "fake-access-refreshed" {
		t.Fatalf("token was not refreshed: %q", gotAccess)
	}
	if _, err := reloaded.Logout(ctx); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if _, ok, err := creds.Load(ctx, cur.ID(), "fake-user"); err != nil || ok {
		t.Fatalf("credential after logout = %v, %v", ok, err)
	}
}

// flakyProvider 在 FakeProvider 上注入 Account/Quota 失败（模拟 graph.microsoft.com 网络异常）。
type flakyProvider struct {
	*cloudsync.FakeProvider
	accountErr error
	quotaErr   error
}

func (p *flakyProvider) Account(ctx context.Context, token cloudsync.TokenSet) (cloudsync.AccountInfo, error) {
	if p.accountErr != nil {
		return cloudsync.AccountInfo{}, p.accountErr
	}
	return p.FakeProvider.Account(ctx, token)
}

func (p *flakyProvider) Quota(ctx context.Context, token cloudsync.TokenSet) (cloudsync.Quota, error) {
	if p.quotaErr != nil {
		return cloudsync.Quota{}, p.quotaErr
	}
	return p.FakeProvider.Quota(ctx, token)
}

// newRestoreTestManager 造一个带有效凭据的 Manager（账号信息按 cfg 缓存）。
func newRestoreTestManager(t *testing.T, p cloudsync.Provider, cfg Config) *Manager {
	t.Helper()
	if cfg.DeviceID == "" {
		cfg.DeviceID = "dev-a"
	}
	cfg.CredentialPath = filepath.Join(t.TempDir(), "sync-credentials.json")
	mgr, err := NewWithProvider(cfg, p)
	if err != nil {
		t.Fatalf("NewWithProvider: %v", err)
	}
	if err := mgr.creds.Save(context.Background(), p.ID(), cfg.AccountID, cloudsync.TokenSet{
		AccessToken:  "fake-access",
		RefreshToken: "fake-refresh",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("save credentials: %v", err)
	}
	return mgr
}

// TestRestoreToleratesAccountRefreshNetworkError 启动恢复时 /me 网络失败（EOF）不应变成界面错误：
// token 与缓存账号仍有效，同步继续（2026-12-06 现场：OneDrive 卡片下方常驻原始 Go 错误）。
func TestRestoreToleratesAccountRefreshNetworkError(t *testing.T) {
	provider := &flakyProvider{
		FakeProvider: cloudsync.NewFakeProvider(),
		accountErr:   errors.New(`Get "https://graph.microsoft.com/v1.0/me": EOF`),
	}
	mgr := newRestoreTestManager(t, provider, Config{
		Provider:    cloudsync.ProviderOneDrive,
		AccountID:   "fake-user",
		AccountName: "缓存账号",
		Email:       "cached@example.invalid",
	})
	status, err := mgr.Restore(context.Background())
	if err != nil {
		t.Fatalf("网络类失败不应让恢复报错: %v", err)
	}
	if !status.LoggedIn || status.Error != "" {
		t.Fatalf("status = %+v，应保持登录且不挂错误", status)
	}
	if status.AccountName != "缓存账号" || status.Email != "cached@example.invalid" {
		t.Fatalf("应沿用缓存账号信息: %+v", status)
	}
}

// TestRestoreToleratesQuotaRefreshError 容量读取失败不是登录失败：账号信息照常刷新，容量保留旧值。
func TestRestoreToleratesQuotaRefreshError(t *testing.T) {
	provider := &flakyProvider{
		FakeProvider: cloudsync.NewFakeProvider(),
		quotaErr:     errors.New("EOF"),
	}
	mgr := newRestoreTestManager(t, provider, Config{
		Provider:    cloudsync.ProviderOneDrive,
		AccountID:   "fake-user",
		AccountName: "缓存账号",
	})
	status, err := mgr.Restore(context.Background())
	if err != nil || status.Error != "" {
		t.Fatalf("容量失败不应让恢复报错: status=%+v err=%v", status, err)
	}
	if status.AccountName != "Fake User" {
		t.Fatalf("账号信息应刷新成功: %+v", status)
	}
}

// TestRestoreLogsOutOnUnauthorized /me 401 仍必须清除凭据（令牌已失效）。
func TestRestoreLogsOutOnUnauthorized(t *testing.T) {
	provider := &flakyProvider{
		FakeProvider: cloudsync.NewFakeProvider(),
		accountErr:   fmt.Errorf("%w: OneDrive http 401", cloudsync.ErrUnauthorized),
	}
	mgr := newRestoreTestManager(t, provider, Config{
		Provider:  cloudsync.ProviderOneDrive,
		AccountID: "fake-user",
	})
	status, err := mgr.Restore(context.Background())
	if err == nil {
		t.Fatal("401 应返回错误")
	}
	if status.LoggedIn {
		t.Fatalf("401 后不应仍是登录态: %+v", status)
	}
	if _, ok, _ := mgr.creds.Load(context.Background(), provider.ID(), "fake-user"); ok {
		t.Fatal("401 后应删除本地凭据")
	}
}

// fakeUsageProvider 在 FakeProvider 之上补 AppUsage，用于验证「已用取应用目录占用」。
type fakeUsageProvider struct {
	*cloudsync.FakeProvider
	appUsed    int64
	total      int64
	quotaCalls int
}

func (p *fakeUsageProvider) Quota(context.Context, cloudsync.TokenSet) (cloudsync.Quota, error) {
	p.quotaCalls++
	return cloudsync.Quota{Used: 1000, Total: p.total, Free: p.total - 1000, Known: true}, nil
}

func (p *fakeUsageProvider) AppUsage(context.Context, cloudsync.TokenSet) (int64, error) {
	return p.appUsed, nil
}

// TestManagerQuotaUsesAppUsageAndThrottles 「已用」取应用目录自身占用（服务端 quota.used 会长时间
// 停在旧值），总量取服务端 quota.total；刷新按 5 分钟节流，强制刷新可立即拿到最新值。
func TestManagerQuotaUsesAppUsageAndThrottles(t *testing.T) {
	ctx := context.Background()
	cur := cloudsync.NewFakeProvider()
	p := &fakeUsageProvider{FakeProvider: cur, appUsed: 2048, total: 5000}
	creds, err := cloudsync.NewFileCredentialStore(filepath.Join(t.TempDir(), "sync-credentials.json"))
	if err != nil {
		t.Fatalf("NewFileCredentialStore: %v", err)
	}
	mgr := &Manager{cfg: Config{Provider: cloudsync.ProviderOneDrive, DeviceID: "dev-a"}, provider: p, creds: creds}
	token := cloudsync.TokenSet{AccessToken: "access", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour)}
	if _, err := mgr.ImportToken(ctx, cloudsync.ProviderOneDrive, token, "fake-user"); err != nil {
		t.Fatalf("ImportToken: %v", err)
	}

	st := mgr.Status()
	if st.QuotaUsed != 2048 || st.QuotaTotal != 5000 || st.QuotaFree != 2952 {
		t.Fatalf("登录后容量 = %+v（应为应用目录占用 2048 / 总量 5000）", st)
	}

	calls := p.quotaCalls
	if _, err := mgr.RefreshQuota(ctx); err != nil {
		t.Fatalf("RefreshQuota: %v", err)
	}
	if p.quotaCalls != calls {
		t.Fatalf("节流期内不应重新请求服务端，calls=%d", p.quotaCalls)
	}

	p.appUsed = 4096
	q, err := mgr.RefreshQuotaNow(ctx)
	if err != nil {
		t.Fatalf("RefreshQuotaNow: %v", err)
	}
	if q.Used != 4096 || q.Free != 904 {
		t.Fatalf("强制刷新后 = %+v", q)
	}
}
