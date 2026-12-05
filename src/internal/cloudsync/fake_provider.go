package cloudsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

// FakeProvider 是内存实现，供同步核心单测与本地集成测试使用。
type FakeProvider struct {
	mu      sync.RWMutex
	objects map[string]fakeObject
	quota   Quota
	account AccountInfo
}

type fakeObject struct {
	data    []byte
	modTime time.Time
}

func NewFakeProvider() *FakeProvider {
	return &FakeProvider{
		objects: make(map[string]fakeObject),
		quota:   Quota{Used: 0, Total: 1 << 30, Known: true},
		account: AccountInfo{ID: "fake-user", Name: "Fake User", Email: "fake@example.invalid"},
	}
}

func (f *FakeProvider) ID() string          { return "fake" }
func (f *FakeProvider) DisplayName() string { return "Fake" }
func (f *FakeProvider) Capabilities() Capabilities {
	return Capabilities{SupportsDirs: true, MaxUploadBytes: 1 << 30, CaseSensitive: true}
}

func (f *FakeProvider) BeginAuth(_ context.Context, redirectURI string) (AuthStart, error) {
	return AuthStart{URL: "https://example.invalid/oauth", State: "fake-state", CodeVerifier: "fake-verifier", RedirectURI: redirectURI}, nil
}

func (f *FakeProvider) CompleteAuth(_ context.Context, _, code, _, _ string) (TokenSet, error) {
	if code != "fake-code" {
		return TokenSet{}, fmt.Errorf("%w: bad fake code", ErrInvalidInput)
	}
	return TokenSet{AccessToken: "fake-access", RefreshToken: "fake-refresh", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (f *FakeProvider) Refresh(_ context.Context, refreshToken string) (TokenSet, error) {
	if refreshToken == "" {
		return TokenSet{}, fmt.Errorf("%w: empty refresh token", ErrInvalidInput)
	}
	return TokenSet{AccessToken: "fake-access-refreshed", RefreshToken: refreshToken, TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (f *FakeProvider) Revoke(_ context.Context, _ TokenSet) error { return nil }

func (f *FakeProvider) Account(_ context.Context, token TokenSet) (AccountInfo, error) {
	if err := validateToken(token); err != nil {
		return AccountInfo{}, err
	}
	return f.account, nil
}

func (f *FakeProvider) Quota(_ context.Context, token TokenSet) (Quota, error) {
	if err := validateToken(token); err != nil {
		return Quota{}, err
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.quota, nil
}

func (f *FakeProvider) Store(_ context.Context, token TokenSet) (ObjectStore, error) {
	if err := validateToken(token); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *FakeProvider) List(_ context.Context, prefix string) ([]ObjectInfo, error) {
	prefix = strings.TrimPrefix(prefix, "/")
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make([]ObjectInfo, 0)
	for path, obj := range f.objects {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		sum := sha256.Sum256(obj.data)
		out = append(out, ObjectInfo{Path: path, Size: int64(len(obj.data)), ModTime: obj.modTime, ETag: fmt.Sprintf("%x", sum)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (f *FakeProvider) Stat(_ context.Context, path string) (ObjectInfo, error) {
	path = strings.TrimPrefix(path, "/")
	f.mu.RLock()
	defer f.mu.RUnlock()
	obj, ok := f.objects[path]
	if !ok {
		return ObjectInfo{}, fmt.Errorf("%w: %s", ErrNotFound, path)
	}
	sum := sha256.Sum256(obj.data)
	return ObjectInfo{Path: path, Size: int64(len(obj.data)), ModTime: obj.modTime, ETag: fmt.Sprintf("%x", sum)}, nil
}

func (f *FakeProvider) Get(_ context.Context, path string) (io.ReadCloser, error) {
	path = strings.TrimPrefix(path, "/")
	f.mu.RLock()
	defer f.mu.RUnlock()
	obj, ok := f.objects[path]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, path)
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), obj.data...))), nil
}

func (f *FakeProvider) Put(_ context.Context, path string, r io.Reader, _ int64, modTime time.Time) error {
	path = strings.TrimPrefix(path, "/")
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if modTime.IsZero() {
		modTime = time.Now()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[path] = fakeObject{data: append([]byte(nil), data...), modTime: modTime}
	return nil
}

func (f *FakeProvider) Delete(_ context.Context, path string) error {
	path = strings.TrimPrefix(path, "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.objects[path]; !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, path)
	}
	delete(f.objects, path)
	return nil
}
