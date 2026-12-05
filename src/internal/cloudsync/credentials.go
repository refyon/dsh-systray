package cloudsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

const credentialsVersion = 1

// CredentialStore 保存 OAuth/Basic 凭据；实现必须把数据放在用户目录且不写日志。
type CredentialStore interface {
	Load(ctx context.Context, providerID, accountID string) (TokenSet, bool, error)
	Save(ctx context.Context, providerID, accountID string, token TokenSet) error
	Delete(ctx context.Context, providerID, accountID string) error
}

// FileCredentialStore 以 0600 JSON 文件保存凭据；首版不依赖系统密钥环。
type FileCredentialStore struct {
	path string
	mu   sync.Mutex
}

func NewFileCredentialStore(path string) (*FileCredentialStore, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: empty credential path", ErrInvalidInput)
	}
	return &FileCredentialStore{path: path}, nil
}

type credentialsFile struct {
	Version  int                    `json:"version"`
	Accounts map[string]storedToken `json:"accounts"`
}

type storedToken struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken,omitempty"`
	TokenType    string `json:"tokenType,omitempty"`
	Scope        string `json:"scope,omitempty"`
	ExpiresAt    int64  `json:"expiresAt,omitempty"`
}

func (s *FileCredentialStore) Load(_ context.Context, providerID, accountID string) (TokenSet, bool, error) {
	if providerID == "" || accountID == "" {
		return TokenSet{}, false, fmt.Errorf("%w: empty provider/account id", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readLocked()
	if err != nil {
		return TokenSet{}, false, err
	}
	stored, ok := file.Accounts[credentialKey(providerID, accountID)]
	if !ok {
		return TokenSet{}, false, nil
	}
	return stored.asToken(), true, nil
}

func (s *FileCredentialStore) Save(_ context.Context, providerID, accountID string, token TokenSet) error {
	if providerID == "" || accountID == "" {
		return fmt.Errorf("%w: empty provider/account id", ErrInvalidInput)
	}
	if token.AccessToken == "" {
		return fmt.Errorf("%w: empty access token", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readLocked()
	if err != nil {
		return err
	}
	file.Accounts[credentialKey(providerID, accountID)] = storedFromToken(token)
	return s.writeLocked(file)
}

func (s *FileCredentialStore) Delete(_ context.Context, providerID, accountID string) error {
	if providerID == "" || accountID == "" {
		return fmt.Errorf("%w: empty provider/account id", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := s.readLocked()
	if err != nil {
		return err
	}
	delete(file.Accounts, credentialKey(providerID, accountID))
	return s.writeLocked(file)
}

func (s *FileCredentialStore) readLocked() (credentialsFile, error) {
	file := credentialsFile{Version: credentialsVersion, Accounts: map[string]storedToken{}}
	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return file, nil
	}
	if err != nil {
		return file, err
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return file, fmt.Errorf("cloudsync: decode credentials: %w", err)
	}
	if file.Accounts == nil {
		file.Accounts = map[string]storedToken{}
	}
	return file, nil
}

func (s *FileCredentialStore) writeLocked(file credentialsFile) error {
	file.Version = credentialsVersion
	data, err := json.Marshal(file)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".sync-credentials-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(s.path, 0o600)
	}
	return nil
}

func credentialKey(providerID, accountID string) string {
	sum := sha256.Sum256([]byte(providerID + "\x00" + accountID))
	return hex.EncodeToString(sum[:])
}

func storedFromToken(token TokenSet) storedToken {
	out := storedToken{
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		TokenType:    token.TokenType,
		Scope:        token.Scope,
	}
	if !token.ExpiresAt.IsZero() {
		out.ExpiresAt = token.ExpiresAt.Unix()
	}
	return out
}

func (s storedToken) asToken() TokenSet {
	out := TokenSet{
		AccessToken:  s.AccessToken,
		RefreshToken: s.RefreshToken,
		TokenType:    s.TokenType,
		Scope:        s.Scope,
	}
	if s.ExpiresAt > 0 {
		out.ExpiresAt = time.Unix(s.ExpiresAt, 0)
	}
	return out
}
