package cloudsync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCloudflareNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	baseURL := srv.URL
	srv.Close()
	p, err := NewCloudflareProvider(CloudflareConfig{BaseURL: baseURL, HTTPClient: &http.Client{Timeout: time.Second}})
	if err != nil {
		t.Fatalf("NewCloudflareProvider: %v", err)
	}
	_, _, err = p.RequestEmailCode(context.Background(), "u@example.invalid")
	if !errors.Is(err, ErrNetwork) {
		t.Fatalf("RequestEmailCode error = %v, want ErrNetwork", err)
	}
}

func TestCloudflareProviderAndStore(t *testing.T) {
	var mu sync.Mutex
	files := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/auth/otp/request":
			_ = json.NewEncoder(w).Encode(map[string]any{"expiresInSec": 600, "resendAfterSec": 60})
		case r.URL.Path == "/v1/auth/otp/verify":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": "token-1", "tokenExpiresAt": 1765000000, "deviceId": "d1",
				"user": map[string]any{"id": "u1", "email": "u@example.invalid"},
			})
		case r.URL.Path == "/v1/auth/refresh":
			_ = json.NewEncoder(w).Encode(map[string]any{"tokenExpiresAt": 1765000001})
		case r.URL.Path == "/v1/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{"id": "u1", "email": "u@example.invalid"}})
		case r.URL.Path == "/v1/store/quota":
			_ = json.NewEncoder(w).Encode(map[string]any{"used": 5, "limit": 100, "tier": "free"})
		case r.URL.Path == "/v1/store/list":
			mu.Lock()
			defer mu.Unlock()
			var objects []any
			prefix := r.URL.Query().Get("prefix")
			for path, data := range files {
				if strings.HasPrefix(path, prefix) {
					objects = append(objects, map[string]any{"path": path, "size": len(data), "mtime": 100})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"objects": objects, "cursor": ""})
		case r.URL.Path == "/v1/store/stat":
			path := r.URL.Query().Get("path")
			mu.Lock()
			data, ok := files[path]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"path": path, "size": len(data), "mtime": 100})
		case r.URL.Path == "/v1/store/object" && r.Method == http.MethodPut:
			path := r.URL.Query().Get("path")
			data, _ := io.ReadAll(r.Body)
			if r.Header.Get("Authorization") != "Bearer token-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			mu.Lock()
			files[path] = data
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v1/store/object" && r.Method == http.MethodGet:
			path := r.URL.Query().Get("path")
			mu.Lock()
			data, ok := files[path]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(data)
		case r.URL.Path == "/v1/store/object" && r.Method == http.MethodDelete:
			path := r.URL.Query().Get("path")
			mu.Lock()
			delete(files, path)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p, err := NewCloudflareProvider(CloudflareConfig{BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewCloudflareProvider: %v", err)
	}
	ctx := context.Background()
	expires, resend, err := p.RequestEmailCode(ctx, "u@example.invalid")
	if err != nil || expires != 600 || resend != 60 {
		t.Fatalf("RequestEmailCode = %d/%d, %v", expires, resend, err)
	}
	token, err := p.VerifyEmailCode(ctx, "u@example.invalid", "123456")
	if err != nil || token.AccessToken != "token-1" {
		t.Fatalf("VerifyEmailCode = %+v, %v", token, err)
	}
	account, err := p.Account(ctx, token)
	if err != nil || account.ID != "u1" {
		t.Fatalf("Account = %+v, %v", account, err)
	}
	quota, err := p.Quota(ctx, token)
	if err != nil || !quota.Known || quota.Used != 5 || quota.Total != 100 {
		t.Fatalf("Quota = %+v, %v", quota, err)
	}
	store, err := p.Store(ctx, token)
	if err != nil {
		t.Fatalf("Store: %v", err)
	}
	if err := store.Put(ctx, ".dsh-systray/a.txt", bytes.NewReader([]byte("hello")), 5, time.Time{}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	objects, err := store.List(ctx, ".dsh-systray/")
	if err != nil || len(objects) != 1 || objects[0].Size != 5 {
		t.Fatalf("List = %+v, %v", objects, err)
	}
	rc, err := store.Get(ctx, ".dsh-systray/a.txt")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "hello" {
		t.Fatalf("Get = %q", data)
	}
	stat, err := store.Stat(ctx, ".dsh-systray/a.txt")
	if err != nil || stat.Size != 5 {
		t.Fatalf("Stat = %+v, %v", stat, err)
	}
	if err := store.Delete(ctx, ".dsh-systray/a.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}
