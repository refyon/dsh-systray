// Package cloudsync 提供 dsh-systray 的后端无关同步原语。
package cloudsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

var (
	ErrNotFound      = errors.New("cloudsync: object not found")
	ErrInvalidInput  = errors.New("cloudsync: invalid input")
	ErrUnauthorized  = errors.New("cloudsync: unauthorized")
	ErrUnsupported   = errors.New("cloudsync: unsupported operation")
	ErrQuotaExceeded = errors.New("cloudsync: quota exceeded")
	ErrNetwork       = errors.New("cloudsync: network error")
)

type RateLimitError struct {
	RetryAfterSec int
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("cloudsync: rate limited (retry after %ds)", e.RetryAfterSec)
}

type ObjectInfo struct {
	Path    string
	Size    int64
	ModTime time.Time
	ETag    string
}

type Capabilities struct {
	SupportsDirs          bool
	SupportsChunkedUpload bool
	MaxUploadBytes        int64
	SupportsHash          bool
	CaseSensitive         bool
	AppFolder             bool
}

type AuthStart struct {
	URL          string
	State        string
	CodeVerifier string
	RedirectURI  string
}

func (a AuthStart) String() string { return "AuthStart{redacted}" }

// TokenSet holds OAuth credentials. Do not log or serialize it through String.
type TokenSet struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	Scope        string
	ExpiresAt    time.Time
}

func (t TokenSet) String() string { return "TokenSet{redacted}" }

// MarshalJSON 拒绝序列化，避免 token 被误写进日志、配置或同步空间。
func (t TokenSet) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("cloudsync: refusing to serialize TokenSet")
}

type AccountInfo struct {
	ID        string
	Name      string
	Email     string
	AvatarURL string
}

type Quota struct {
	Used  int64
	Total int64
	Free  int64
	Known bool
}

// ObjectStore is the only storage surface a sync backend must provide.
type ObjectStore interface {
	List(ctx context.Context, prefix string) ([]ObjectInfo, error)
	Stat(ctx context.Context, path string) (ObjectInfo, error)
	Get(ctx context.Context, path string) (io.ReadCloser, error)
	Put(ctx context.Context, path string, r io.Reader, size int64, modTime time.Time) error
	Delete(ctx context.Context, path string) error
}

type Provider interface {
	ID() string
	DisplayName() string
	Capabilities() Capabilities

	BeginAuth(ctx context.Context, redirectURI string) (AuthStart, error)
	CompleteAuth(ctx context.Context, redirectURI, code, state, codeVerifier string) (TokenSet, error)
	Refresh(ctx context.Context, refreshToken string) (TokenSet, error)
	Revoke(ctx context.Context, token TokenSet) error

	Account(ctx context.Context, token TokenSet) (AccountInfo, error)
	Quota(ctx context.Context, token TokenSet) (Quota, error)
	Store(ctx context.Context, token TokenSet) (ObjectStore, error)
}

// EmailAuth 供 Cloudflare 邮箱验证码后端使用。
type EmailAuth interface {
	RequestEmailCode(ctx context.Context, email string) (expiresInSec, resendAfterSec int, err error)
	VerifyEmailCode(ctx context.Context, email, code string) (TokenSet, error)
}

func validateToken(token TokenSet) error {
	if token.AccessToken == "" {
		return fmt.Errorf("%w: empty access token", ErrInvalidInput)
	}
	return nil
}
