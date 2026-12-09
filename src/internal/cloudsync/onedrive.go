package cloudsync

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const oneDriveScope = "offline_access Files.ReadWrite.AppFolder User.Read openid profile"

const (
	oneDriveSimpleUploadLimit = 4 << 20
	oneDriveChunkSize         = 10 << 20
)

type OneDriveConfig struct {
	ClientID     string
	Tenant       string
	RedirectURI  string
	HTTPClient   *http.Client
	GraphBaseURL string
	LoginBaseURL string
}

type OneDriveProvider struct {
	client    *http.Client
	clientID  string
	tenant    string
	redirect  string
	graphBase string
	loginBase string
}

func NewOneDriveProvider(cfg OneDriveConfig) (*OneDriveProvider, error) {
	if strings.TrimSpace(cfg.ClientID) == "" {
		return nil, fmt.Errorf("%w: empty OneDrive client id", ErrInvalidInput)
	}
	if cfg.Tenant == "" {
		cfg.Tenant = "common"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = newHTTPClient(60 * time.Second)
	}
	if cfg.GraphBaseURL == "" {
		cfg.GraphBaseURL = "https://graph.microsoft.com/v1.0"
	}
	if cfg.LoginBaseURL == "" {
		cfg.LoginBaseURL = "https://login.microsoftonline.com"
	}
	return &OneDriveProvider{
		client:    cfg.HTTPClient,
		clientID:  cfg.ClientID,
		tenant:    cfg.Tenant,
		redirect:  cfg.RedirectURI,
		graphBase: strings.TrimRight(cfg.GraphBaseURL, "/"),
		loginBase: strings.TrimRight(cfg.LoginBaseURL, "/"),
	}, nil
}

func (p *OneDriveProvider) ID() string          { return "onedrive" }
func (p *OneDriveProvider) DisplayName() string { return "OneDrive" }
func (p *OneDriveProvider) Capabilities() Capabilities {
	return Capabilities{SupportsDirs: true, SupportsChunkedUpload: true, MaxUploadBytes: 250 << 20, CaseSensitive: false, AppFolder: true}
}

func (p *OneDriveProvider) BeginAuth(ctx context.Context, redirectURI string) (AuthStart, error) {
	if redirectURI == "" {
		redirectURI = p.redirect
	}
	if redirectURI == "" {
		return AuthStart{}, fmt.Errorf("%w: empty OneDrive redirect uri", ErrInvalidInput)
	}
	state, err := randomHex(16)
	if err != nil {
		return AuthStart{}, err
	}
	verifierBytes := make([]byte, 32)
	if _, err := rand.Read(verifierBytes); err != nil {
		return AuthStart{}, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(verifierBytes)
	challenge := sha256.Sum256([]byte(verifier))
	q := url.Values{}
	q.Set("client_id", p.clientID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", redirectURI)
	q.Set("response_mode", "query")
	q.Set("scope", oneDriveScope)
	q.Set("state", state)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	q.Set("code_challenge_method", "S256")
	authURL := p.loginBase + "/" + url.PathEscape(p.tenant) + "/oauth2/v2.0/authorize?" + q.Encode()
	return AuthStart{URL: authURL, State: state, CodeVerifier: verifier, RedirectURI: redirectURI}, nil
}

func (p *OneDriveProvider) CompleteAuth(ctx context.Context, redirectURI, code, state, codeVerifier string) (TokenSet, error) {
	if code == "" || codeVerifier == "" {
		return TokenSet{}, fmt.Errorf("%w: missing OneDrive authorization code/verifier", ErrInvalidInput)
	}
	if redirectURI == "" {
		redirectURI = p.redirect
	}
	form := url.Values{}
	form.Set("client_id", p.clientID)
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", codeVerifier)
	form.Set("scope", oneDriveScope)
	return p.tokenRequest(ctx, form, "")
}

func (p *OneDriveProvider) Refresh(ctx context.Context, refreshToken string) (TokenSet, error) {
	if refreshToken == "" {
		return TokenSet{}, fmt.Errorf("%w: empty OneDrive refresh token", ErrInvalidInput)
	}
	form := url.Values{}
	form.Set("client_id", p.clientID)
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("scope", oneDriveScope)
	return p.tokenRequest(ctx, form, refreshToken)
}

func (p *OneDriveProvider) Revoke(_ context.Context, _ TokenSet) error { return nil }

func (p *OneDriveProvider) Account(ctx context.Context, token TokenSet) (AccountInfo, error) {
	if err := validateToken(token); err != nil {
		return AccountInfo{}, err
	}
	var out struct {
		ID                string `json:"id"`
		DisplayName       string `json:"displayName"`
		UserPrincipalName string `json:"userPrincipalName"`
		Mail              string `json:"mail"`
	}
	endpoint := p.graphBase + "/me?$select=id,displayName,userPrincipalName,mail"
	if err := p.doJSON(ctx, http.MethodGet, endpoint, token, nil, &out); err != nil {
		return AccountInfo{}, err
	}
	name := out.DisplayName
	if name == "" {
		name = out.Mail
	}
	if name == "" {
		name = out.UserPrincipalName
	}
	return AccountInfo{ID: out.ID, Name: name, Email: firstNonEmpty(out.Mail, out.UserPrincipalName)}, nil
}

func (p *OneDriveProvider) Quota(ctx context.Context, token TokenSet) (Quota, error) {
	if err := validateToken(token); err != nil {
		return Quota{}, err
	}
	var out struct {
		Quota *struct {
			Total     int64 `json:"total"`
			Used      int64 `json:"used"`
			Remaining int64 `json:"remaining"`
		} `json:"quota"`
	}
	if err := p.doJSON(ctx, http.MethodGet, p.graphBase+"/me/drive?$select=quota", token, nil, &out); err != nil {
		// Files.ReadWrite.AppFolder 只授权应用目录，不包含 /me/drive 的容量读取；
		// 容量不可知不应导致登录失败，文件同步仍使用 app folder。
		if errors.Is(err, ErrUnauthorized) {
			return Quota{}, nil
		}
		return Quota{}, err
	}
	if out.Quota == nil {
		return Quota{}, nil
	}
	return Quota{Used: out.Quota.Used, Total: out.Quota.Total, Free: out.Quota.Remaining, Known: out.Quota.Total > 0 || out.Quota.Used > 0}, nil
}

// AppUsage 应用目录当前占用（字节，递归）。
//
// 为什么不用 /me/drive 的 quota.used：个人版 OneDrive 的用量是服务端异步聚合的，实测会长时间停在
// 旧值上（2026-12-09：应用目录实际 72.8 MB，quota.used 仍报 64.4 MB，十几个小时没动）。而应用目录
// 自身的 size 是实时的——「已用」用它才准确；总容量仍取 /me/drive 的 quota.total。
func (p *OneDriveProvider) AppUsage(ctx context.Context, token TokenSet) (int64, error) {
	if err := validateToken(token); err != nil {
		return 0, err
	}
	var out struct {
		Size int64 `json:"size"`
	}
	if err := p.doJSON(ctx, http.MethodGet, p.graphBase+"/me/drive/special/approot?$select=size", token, nil, &out); err != nil {
		return 0, err
	}
	return out.Size, nil
}

func (p *OneDriveProvider) Store(_ context.Context, token TokenSet) (ObjectStore, error) {
	if err := validateToken(token); err != nil {
		return nil, err
	}
	return &oneDriveStore{provider: p, token: token}, nil
}

func (p *OneDriveProvider) tokenRequest(ctx context.Context, form url.Values, oldRefresh string) (TokenSet, error) {
	endpoint := p.loginBase + "/" + url.PathEscape(p.tenant) + "/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return TokenSet{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.client.Do(req)
	if err != nil {
		return TokenSet{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return TokenSet{}, err
	}
	var tr struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		Scope        string `json:"scope"`
		ExpiresIn    int64  `json:"expires_in"`
		Error        string `json:"error"`
		Description  string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		return TokenSet{}, fmt.Errorf("cloudsync: decode OneDrive token: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || tr.Error != "" {
		return TokenSet{}, fmt.Errorf("cloudsync: OneDrive token http %d: %s %s", resp.StatusCode, tr.Error, tr.Description)
	}
	if tr.AccessToken == "" {
		return TokenSet{}, fmt.Errorf("%w: empty OneDrive access token", ErrUnauthorized)
	}
	if tr.RefreshToken == "" {
		tr.RefreshToken = oldRefresh
	}
	token := TokenSet{AccessToken: tr.AccessToken, RefreshToken: tr.RefreshToken, TokenType: tr.TokenType, Scope: tr.Scope}
	if tr.ExpiresIn > 0 {
		token.ExpiresAt = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	}
	return token, nil
}

func (p *OneDriveProvider) doJSON(ctx context.Context, method, endpoint string, token TokenSet, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: OneDrive http %d", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: OneDrive object not found", ErrNotFound)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("cloudsync: OneDrive http %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("cloudsync: decode OneDrive response: %w", err)
	}
	return nil
}

type oneDriveStore struct {
	provider *OneDriveProvider
	token    TokenSet
}

type oneDriveItem struct {
	ID                   string    `json:"id"`
	Name                 string    `json:"name"`
	Size                 int64     `json:"size"`
	LastModifiedDateTime string    `json:"lastModifiedDateTime"`
	ETag                 string    `json:"eTag"`
	File                 *struct{} `json:"file"`
	Folder               *struct{} `json:"folder"`
}

func (s *oneDriveStore) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	prefix = strings.Trim(prefix, "/")
	var out []ObjectInfo
	if err := s.walk(ctx, prefix, &out); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (s *oneDriveStore) walk(ctx context.Context, path string, out *[]ObjectInfo) error {
	endpoint := s.provider.graphBase + "/me/drive/special/approot"
	if path == "" {
		endpoint += "/children"
	} else {
		endpoint += ":/" + escapeOneDrivePath(path) + ":/children"
	}
	for endpoint != "" {
		var page struct {
			Value    []oneDriveItem `json:"value"`
			NextLink string         `json:"@odata.nextLink"`
		}
		if err := s.provider.doJSON(ctx, http.MethodGet, endpoint, s.token, nil, &page); err != nil {
			return err
		}
		for _, item := range page.Value {
			child := item.Name
			if path != "" {
				child = path + "/" + item.Name
			}
			if item.Folder != nil {
				if err := s.walk(ctx, child, out); err != nil {
					return err
				}
				continue
			}
			*out = append(*out, objectInfoFromOneDrive(child, item))
		}
		endpoint = page.NextLink
	}
	return nil
}

func (s *oneDriveStore) Stat(ctx context.Context, path string) (ObjectInfo, error) {
	path = strings.Trim(path, "/")
	var item oneDriveItem
	if err := s.provider.doJSON(ctx, http.MethodGet, s.itemURL(path), s.token, nil, &item); err != nil {
		return ObjectInfo{}, err
	}
	return objectInfoFromOneDrive(path, item), nil
}

func (s *oneDriveStore) Get(ctx context.Context, path string) (io.ReadCloser, error) {
	path = strings.Trim(path, "/")
	endpoint := s.itemURL(path) + "/content"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token.AccessToken)
	client := *s.provider.client
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		location := resp.Header.Get("Location")
		resp.Body.Close()
		if location == "" {
			return nil, fmt.Errorf("cloudsync: OneDrive download redirect without location")
		}
		// 下载 URL 通常指向 files.1drv.com，不能把 Bearer token 发给它。
		dl, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
		if err != nil {
			return nil, err
		}
		resp, err = s.provider.client.Do(dl)
		if err != nil {
			return nil, err
		}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: OneDrive download http %d", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: OneDrive object not found", ErrNotFound)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, fmt.Errorf("cloudsync: OneDrive download http %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func (s *oneDriveStore) Put(ctx context.Context, path string, r io.Reader, size int64, _ time.Time) error {
	path = strings.Trim(path, "/")
	if path == "" {
		return fmt.Errorf("%w: empty OneDrive path", ErrInvalidInput)
	}
	if size < 0 || size > s.provider.Capabilities().MaxUploadBytes {
		return fmt.Errorf("%w: OneDrive upload limit is %d bytes", ErrInvalidInput, s.provider.Capabilities().MaxUploadBytes)
	}
	if err := s.ensureParents(ctx, path); err != nil {
		return err
	}
	if size > oneDriveSimpleUploadLimit {
		return s.putChunked(ctx, path, r, size)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.itemURL(path)+"/content", r)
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
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: OneDrive upload http %d", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("cloudsync: OneDrive upload http %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return nil
}

func (s *oneDriveStore) putChunked(ctx context.Context, path string, r io.Reader, size int64) error {
	uploadURL, err := s.createUploadSession(ctx, path)
	if err != nil {
		return err
	}
	buf := make([]byte, oneDriveChunkSize)
	var offset int64
	for offset < size {
		want := int64(oneDriveChunkSize)
		if remain := size - offset; remain < want {
			want = remain
		}
		n, rerr := io.ReadFull(r, buf[:want])
		if rerr != nil && rerr != io.ErrUnexpectedEOF && rerr != io.EOF {
			return rerr
		}
		if n == 0 {
			break
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(buf[:n]))
		if err != nil {
			return err
		}
		req.ContentLength = int64(n)
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+int64(n)-1, size))
		// 上传会话 URL 已预授权，不能把 Bearer token 发给 upload 域名。
		resp, err := s.provider.client.Do(req)
		if err != nil {
			return err
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("cloudsync: OneDrive chunk http %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
		}
		offset += int64(n)
	}
	if offset != size {
		return fmt.Errorf("cloudsync: OneDrive chunked upload incomplete: %d/%d", offset, size)
	}
	return nil
}

func (s *oneDriveStore) createUploadSession(ctx context.Context, path string) (string, error) {
	body := strings.NewReader(`{"item":{"@microsoft.graph.conflictBehavior":"replace"}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.itemURL(path)+"/createUploadSession", body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+s.token.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.provider.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", fmt.Errorf("%w: OneDrive upload session http %d", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("cloudsync: OneDrive upload session http %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var out struct {
		UploadURL string `json:"uploadUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("cloudsync: decode OneDrive upload session: %w", err)
	}
	if out.UploadURL == "" {
		return "", fmt.Errorf("%w: empty OneDrive upload URL", ErrInvalidInput)
	}
	return out.UploadURL, nil
}

func (s *oneDriveStore) Delete(ctx context.Context, path string) error {
	path = strings.Trim(path, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.itemURL(path), nil)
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
		return fmt.Errorf("%w: OneDrive object not found", ErrNotFound)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: OneDrive delete http %d", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("cloudsync: OneDrive delete http %d", resp.StatusCode)
	}
	return nil
}

func (s *oneDriveStore) ensureParents(ctx context.Context, path string) error {
	parts := strings.Split(path, "/")
	if len(parts) <= 1 {
		return nil
	}
	for i := 0; i < len(parts)-1; i++ {
		parent := strings.Join(parts[:i+1], "/")
		if err := s.ensureDir(ctx, parent); err != nil {
			return err
		}
	}
	return nil
}

func (s *oneDriveStore) itemID(ctx context.Context, path string) (string, error) {
	var item oneDriveItem
	if err := s.provider.doJSON(ctx, http.MethodGet, s.itemURL(path), s.token, nil, &item); err != nil {
		return "", err
	}
	if item.ID == "" {
		return "", fmt.Errorf("cloudsync: OneDrive item %q has no id", path)
	}
	return item.ID, nil
}

func (s *oneDriveStore) ensureDir(ctx context.Context, dir string) error {
	dir = strings.Trim(dir, "/")
	if dir == "" {
		return nil
	}
	parts := strings.Split(dir, "/")
	name := parts[len(parts)-1]
	parent := ""
	if len(parts) > 1 {
		parent = strings.Join(parts[:len(parts)-1], "/")
	}
	parentID, err := s.itemID(ctx, parent)
	if err != nil {
		return err
	}
	endpoint := s.provider.graphBase + "/me/drive/items/" + url.PathEscape(parentID) + "/children"
	body := map[string]any{"name": name, "folder": map[string]any{}, "@microsoft.graph.conflictBehavior": "fail"}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	data, _ := json.Marshal(body)
	req.Body = io.NopCloser(bytes.NewReader(data))
	req.ContentLength = int64(len(data))
	req.Header.Set("Authorization", "Bearer "+s.token.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.provider.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: OneDrive mkdir http %d", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("cloudsync: OneDrive mkdir http %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return nil
}

func (s *oneDriveStore) itemURL(path string) string {
	base := s.provider.graphBase + "/me/drive/special/approot"
	if path == "" {
		return base
	}
	return base + ":/" + escapeOneDrivePath(path) + ":"
}

func escapeOneDrivePath(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func objectInfoFromOneDrive(path string, item oneDriveItem) ObjectInfo {
	info := ObjectInfo{Path: path, Size: item.Size, ETag: item.ETag}
	if item.LastModifiedDateTime != "" {
		if t, err := time.Parse(time.RFC3339, item.LastModifiedDateTime); err == nil {
			info.ModTime = t
		}
	}
	return info
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
