package cloudsync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestOneDriveAuthAndStore(t *testing.T) {
	var tokenForm url.Values
	var downloadAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/oauth2/v2.0/token"):
			_ = r.ParseForm()
			tokenForm = r.PostForm
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-2",
				"refresh_token": "refresh-2",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		case path == "/v1.0/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "displayName": "User One", "mail": "user@example.invalid"})
		case path == "/v1.0/me/drive":
			_ = json.NewEncoder(w).Encode(map[string]any{"quota": map[string]any{"total": 100, "used": 40, "remaining": 60}})
		case path == "/v1.0/me/drive/special/approot" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "root-id", "name": "root", "folder": map[string]any{}})
		case path == "/v1.0/me/drive/special/approot:/logs:" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "logs-id", "name": "logs", "folder": map[string]any{}})
		case path == "/v1.0/me/drive/special/approot:/.dsh-systray:" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "dsh-id", "name": ".dsh-systray", "folder": map[string]any{}})
		case path == "/v1.0/me/drive/special/approot/children" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
				map[string]any{"name": "logs", "folder": map[string]any{}},
				map[string]any{"name": "space.json", "file": map[string]any{}, "size": 2, "lastModifiedDateTime": "2026-12-05T00:00:00Z"},
			}})
		case strings.Contains(path, "special/approot:/logs:/children") && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
				map[string]any{"name": "a.txt", "file": map[string]any{}, "size": 5, "lastModifiedDateTime": "2026-12-05T00:00:00Z"},
			}})
		case strings.Contains(path, "a.txt") && strings.HasSuffix(path, "/content") && r.Method == http.MethodGet:
			http.Redirect(w, r, srvURL(r)+"/download/file", http.StatusFound)
		case path == "/download/file":
			downloadAuth = r.Header.Get("Authorization")
			_, _ = io.WriteString(w, "hello")
		case strings.Contains(path, "a.txt") && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "a.txt", "file": map[string]any{}, "size": 5, "lastModifiedDateTime": "2026-12-05T00:00:00Z"})
		case strings.HasSuffix(path, "/content") && r.Method == http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			if string(data) != "hello" {
				t.Errorf("PUT body = %q", data)
			}
			w.WriteHeader(http.StatusCreated)
		case strings.HasSuffix(path, "/children") && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
		case strings.Contains(path, "a.txt") && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Logf("unexpected OneDrive request: %s %s", r.Method, path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p, err := NewOneDriveProvider(OneDriveConfig{
		ClientID:     "test-client",
		Tenant:       "common",
		RedirectURI:  "http://localhost:53682/oauth/callback",
		HTTPClient:   srv.Client(),
		GraphBaseURL: srv.URL + "/v1.0",
		LoginBaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("NewOneDriveProvider: %v", err)
	}
	ctx := context.Background()
	auth, err := p.BeginAuth(ctx, "")
	if err != nil {
		t.Fatalf("BeginAuth: %v", err)
	}
	u, err := url.Parse(auth.URL)
	if err != nil {
		t.Fatalf("auth URL: %v", err)
	}
	if u.Query().Get("code_challenge_method") != "S256" || u.Query().Get("client_id") != "test-client" {
		t.Fatalf("auth URL query = %v", u.Query())
	}
	if auth.State == "" || auth.CodeVerifier == "" {
		t.Fatalf("auth state/verifier missing: %+v", auth)
	}

	token, err := p.CompleteAuth(ctx, auth.RedirectURI, "code", auth.State, auth.CodeVerifier)
	if err != nil {
		t.Fatalf("CompleteAuth: %v", err)
	}
	if token.AccessToken != "access-2" || token.RefreshToken != "refresh-2" || !token.ExpiresAt.After(time.Now()) {
		t.Fatalf("token = %+v", token)
	}
	if tokenForm.Get("code_verifier") != auth.CodeVerifier || tokenForm.Get("code") != "code" {
		t.Fatalf("token form = %v", tokenForm)
	}
	refreshed, err := p.Refresh(ctx, token.RefreshToken)
	if err != nil || refreshed.AccessToken != "access-2" {
		t.Fatalf("Refresh = %+v, %v", refreshed, err)
	}

	account, err := p.Account(ctx, token)
	if err != nil || account.Name != "User One" {
		t.Fatalf("Account = %+v, %v", account, err)
	}
	quota, err := p.Quota(ctx, token)
	if err != nil || !quota.Known || quota.Used != 40 || quota.Free != 60 {
		t.Fatalf("Quota = %+v, %v", quota, err)
	}

	store, err := p.Store(ctx, token)
	if err != nil {
		t.Fatalf("Store: %v", err)
	}
	if err := store.Put(ctx, ".dsh-systray/logs/a.txt", strings.NewReader("hello"), 5, time.Now()); err != nil {
		t.Fatalf("Put: %v", err)
	}
	rc, err := store.Get(ctx, ".dsh-systray/logs/a.txt")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "hello" || downloadAuth != "" {
		t.Fatalf("Get = %q, download auth = %q", data, downloadAuth)
	}
	objects, err := store.List(ctx, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(objects) != 2 || objects[0].Path != "logs/a.txt" || objects[1].Path != "space.json" {
		t.Fatalf("List = %+v", objects)
	}
	stat, err := store.Stat(ctx, ".dsh-systray/logs/a.txt")
	if err != nil || stat.Size != 5 {
		t.Fatalf("Stat = %+v, %v", stat, err)
	}
	if err := store.Delete(ctx, ".dsh-systray/logs/a.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

func srvURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s", scheme, r.Host)
}

func TestOneDriveChunkedUpload(t *testing.T) {
	data := bytes.Repeat([]byte("a"), oneDriveSimpleUploadLimit+1)
	var uploadAuth string
	var uploaded int
	var contentRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1.0/me/drive/special/approot" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "root-id", "name": "root", "folder": map[string]any{}})
		case strings.Contains(r.URL.Path, "/createUploadSession") && r.Method == http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]any{"uploadUrl": srvURL(r) + "/upload/session"})
		case r.URL.Path == "/upload/session" && r.Method == http.MethodPut:
			uploadAuth = r.Header.Get("Authorization")
			contentRange = r.Header.Get("Content-Range")
			n, _ := io.Copy(io.Discard, r.Body)
			uploaded += int(n)
			if uploaded >= len(data) {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusAccepted)
			}
		case strings.HasSuffix(r.URL.Path, "/children") && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p, err := NewOneDriveProvider(OneDriveConfig{
		ClientID: "test-client", Tenant: "common", RedirectURI: "http://localhost:53682/oauth/callback",
		HTTPClient: srv.Client(), GraphBaseURL: srv.URL + "/v1.0", LoginBaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("NewOneDriveProvider: %v", err)
	}
	store, err := p.Store(context.Background(), TokenSet{AccessToken: "access"})
	if err != nil {
		t.Fatalf("Store: %v", err)
	}
	if err := store.Put(context.Background(), ".dsh-systray/big.bin", bytes.NewReader(data), int64(len(data)), time.Now()); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if uploaded != len(data) {
		t.Fatalf("uploaded = %d, want %d", uploaded, len(data))
	}
	if uploadAuth != "" {
		t.Fatalf("upload session must not receive Bearer token, got %q", uploadAuth)
	}
	if !strings.Contains(contentRange, fmt.Sprintf("/%d", len(data))) {
		t.Fatalf("content-range = %q", contentRange)
	}
}
