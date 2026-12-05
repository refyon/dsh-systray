package cloudsync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type CloudflareConfig struct {
	BaseURL    string
	HTTPClient *http.Client
	DeviceName string
	Platform   string
	AppVersion string
}

type CloudflareProvider struct {
	base       string
	client     *http.Client
	deviceName string
	platform   string
	appVersion string
}

type cloudflareSession struct {
	Token          string `json:"token"`
	TokenExpiresAt int64  `json:"tokenExpiresAt"`
	DeviceID       string `json:"deviceId"`
	User           struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	} `json:"user"`
}

func NewCloudflareProvider(cfg CloudflareConfig) (*CloudflareProvider, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("%w: invalid Cloudflare base url", ErrInvalidInput)
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	return &CloudflareProvider{
		base: strings.TrimRight(cfg.BaseURL, "/"), client: cfg.HTTPClient,
		deviceName: cfg.DeviceName, platform: cfg.Platform, appVersion: cfg.AppVersion,
	}, nil
}

func (p *CloudflareProvider) ID() string          { return "cloudflare" }
func (p *CloudflareProvider) DisplayName() string { return "Cloudflare 账号同步" }
func (p *CloudflareProvider) Capabilities() Capabilities {
	return Capabilities{SupportsDirs: true, MaxUploadBytes: 10 << 20, CaseSensitive: true}
}

func (p *CloudflareProvider) BeginAuth(context.Context, string) (AuthStart, error) {
	return AuthStart{}, fmt.Errorf("%w: Cloudflare uses email OTP", ErrUnsupported)
}

func (p *CloudflareProvider) CompleteAuth(context.Context, string, string, string, string) (TokenSet, error) {
	return TokenSet{}, fmt.Errorf("%w: Cloudflare uses email OTP", ErrUnsupported)
}

func (p *CloudflareProvider) RequestEmailCode(ctx context.Context, email string) (int, int, error) {
	body := map[string]string{"email": strings.TrimSpace(email)}
	var out struct {
		ExpiresInSec   int `json:"expiresInSec"`
		ResendAfterSec int `json:"resendAfterSec"`
	}
	if err := p.doJSON(ctx, http.MethodPost, "/v1/auth/otp/request", "", body, &out); err != nil {
		return 0, 0, err
	}
	return out.ExpiresInSec, out.ResendAfterSec, nil
}

func (p *CloudflareProvider) VerifyEmailCode(ctx context.Context, email, code string) (TokenSet, error) {
	device := map[string]string{
		"name": p.deviceName, "platform": p.platform, "appVersion": p.appVersion,
	}
	var out cloudflareSession
	body := map[string]any{"email": strings.TrimSpace(email), "code": strings.TrimSpace(code), "device": device}
	if err := p.doJSON(ctx, http.MethodPost, "/v1/auth/otp/verify", "", body, &out); err != nil {
		return TokenSet{}, err
	}
	if out.Token == "" {
		return TokenSet{}, fmt.Errorf("%w: empty Cloudflare token", ErrUnauthorized)
	}
	token := TokenSet{AccessToken: out.Token, RefreshToken: out.Token, TokenType: "Bearer"}
	if out.TokenExpiresAt > 0 {
		token.ExpiresAt = time.Unix(out.TokenExpiresAt, 0)
	}
	return token, nil
}

func (p *CloudflareProvider) Refresh(ctx context.Context, refreshToken string) (TokenSet, error) {
	if refreshToken == "" {
		return TokenSet{}, fmt.Errorf("%w: empty Cloudflare token", ErrUnauthorized)
	}
	var out cloudflareSession
	if err := p.doJSON(ctx, http.MethodPost, "/v1/auth/refresh", refreshToken, nil, &out); err != nil {
		return TokenSet{}, err
	}
	token := TokenSet{AccessToken: refreshToken, RefreshToken: refreshToken, TokenType: "Bearer"}
	if out.Token != "" {
		token.AccessToken = out.Token
	}
	if out.TokenExpiresAt > 0 {
		token.ExpiresAt = time.Unix(out.TokenExpiresAt, 0)
	}
	return token, nil
}

func (p *CloudflareProvider) Revoke(ctx context.Context, token TokenSet) error {
	if token.AccessToken == "" {
		return nil
	}
	return p.doJSON(ctx, http.MethodPost, "/v1/auth/logout", token.AccessToken, nil, nil)
}

func (p *CloudflareProvider) Account(ctx context.Context, token TokenSet) (AccountInfo, error) {
	var out struct {
		User struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		} `json:"user"`
	}
	if err := p.doJSON(ctx, http.MethodGet, "/v1/me", token.AccessToken, nil, &out); err != nil {
		return AccountInfo{}, err
	}
	return AccountInfo{ID: out.User.ID, Name: out.User.Email, Email: out.User.Email}, nil
}

func (p *CloudflareProvider) Quota(ctx context.Context, token TokenSet) (Quota, error) {
	var out struct {
		Used  int64  `json:"used"`
		Limit int64  `json:"limit"`
		Tier  string `json:"tier"`
	}
	if err := p.doJSON(ctx, http.MethodGet, "/v1/store/quota", token.AccessToken, nil, &out); err != nil {
		return Quota{}, err
	}
	return Quota{Used: out.Used, Total: out.Limit, Free: max64(0, out.Limit-out.Used), Known: out.Limit > 0}, nil
}

func (p *CloudflareProvider) CleanupLegacy(ctx context.Context, token TokenSet) error {
	if err := validateToken(token); err != nil {
		return err
	}
	return p.doJSON(ctx, http.MethodPost, "/v1/store/legacy/cleanup", token.AccessToken, nil, nil)
}

func (p *CloudflareProvider) Store(_ context.Context, token TokenSet) (ObjectStore, error) {
	if token.AccessToken == "" {
		return nil, fmt.Errorf("%w: empty Cloudflare token", ErrUnauthorized)
	}
	return &cloudflareStore{provider: p, token: token}, nil
}

func (p *CloudflareProvider) doJSON(ctx context.Context, method, path, token string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: Cloudflare network: %v", ErrNetwork, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%w: Cloudflare network: %v", ErrNetwork, err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: Cloudflare http %d: %s", ErrUnauthorized, resp.StatusCode, cloudflareErrorText(data))
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		seconds := 60
		if v := strings.TrimSpace(resp.Header.Get("Retry-After")); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				seconds = n
			}
		}
		return &RateLimitError{RetryAfterSec: seconds}
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: Cloudflare path %s", ErrNotFound, path)
	}
	if resp.StatusCode == http.StatusPaymentRequired {
		return fmt.Errorf("%w: %s", ErrQuotaExceeded, cloudflareErrorText(data))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("cloudsync: Cloudflare http %d: %s", resp.StatusCode, cloudflareErrorText(data))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("cloudsync: decode Cloudflare response: %w", err)
	}
	return nil
}

type cloudflareStore struct {
	provider *CloudflareProvider
	token    TokenSet
}

func (s *cloudflareStore) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	var out []ObjectInfo
	cursor := ""
	for {
		q := url.Values{}
		q.Set("prefix", prefix)
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var page struct {
			Objects []struct {
				Path  string `json:"path"`
				Size  int64  `json:"size"`
				MTime int64  `json:"mtime"`
			} `json:"objects"`
			Cursor string `json:"cursor"`
		}
		if err := s.provider.doJSON(ctx, http.MethodGet, "/v1/store/list?"+q.Encode(), s.token.AccessToken, nil, &page); err != nil {
			return nil, err
		}
		for _, obj := range page.Objects {
			info := ObjectInfo{Path: obj.Path, Size: obj.Size}
			if obj.MTime > 0 {
				info.ModTime = time.Unix(obj.MTime, 0)
			}
			out = append(out, info)
		}
		if page.Cursor == "" || page.Cursor == cursor {
			break
		}
		cursor = page.Cursor
	}
	return out, nil
}

func (s *cloudflareStore) Stat(ctx context.Context, path string) (ObjectInfo, error) {
	var out struct {
		Path  string `json:"path"`
		Size  int64  `json:"size"`
		MTime int64  `json:"mtime"`
	}
	if err := s.provider.doJSON(ctx, http.MethodGet, "/v1/store/stat?path="+url.QueryEscape(path), s.token.AccessToken, nil, &out); err != nil {
		return ObjectInfo{}, err
	}
	info := ObjectInfo{Path: out.Path, Size: out.Size}
	if out.MTime > 0 {
		info.ModTime = time.Unix(out.MTime, 0)
	}
	return info, nil
}

func (s *cloudflareStore) Get(ctx context.Context, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.provider.base+"/v1/store/object?path="+url.QueryEscape(path), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token.AccessToken)
	resp, err := s.provider.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: Cloudflare download http %d", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: Cloudflare object not found", ErrNotFound)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, fmt.Errorf("cloudsync: Cloudflare download http %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func (s *cloudflareStore) Put(ctx context.Context, path string, r io.Reader, size int64, _ time.Time) error {
	if size < 0 || size > s.provider.Capabilities().MaxUploadBytes {
		return fmt.Errorf("%w: Cloudflare upload limit", ErrInvalidInput)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.provider.base+"/v1/store/object?path="+url.QueryEscape(path), r)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+s.token.AccessToken)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := s.provider.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: Cloudflare upload http %d", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusPaymentRequired {
		return fmt.Errorf("%w: %s", ErrQuotaExceeded, cloudflareErrorText(data))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("cloudsync: Cloudflare upload http %d: %s", resp.StatusCode, cloudflareErrorText(data))
	}
	return nil
}

func (s *cloudflareStore) Delete(ctx context.Context, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.provider.base+"/v1/store/object?path="+url.QueryEscape(path), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.token.AccessToken)
	resp, err := s.provider.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: Cloudflare object not found", ErrNotFound)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: Cloudflare delete http %d", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("cloudsync: Cloudflare delete http %d", resp.StatusCode)
	}
	return nil
}

func cloudflareErrorText(data []byte) string {
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &env) == nil && env.Error.Code != "" {
		return env.Error.Code + ": " + env.Error.Message
	}
	return strings.TrimSpace(string(data))
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
