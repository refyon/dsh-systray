package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"dsh-systray/internal/cloudsync"
	"dsh-systray/internal/syncv2"
	"github.com/pkg/browser"
)

// SyncV2LoginOneDrive 启动 loopback 回调、打开系统浏览器并等待授权完成。
func (a *App) SyncV2LoginOneDrive() (syncv2.Status, error) {
	syncV2Mu.Lock()
	mgr, err := a.syncV2ManagerLocked()
	if err != nil {
		syncV2Mu.Unlock()
		return a.SyncV2Status(), err
	}
	start, err := mgr.BeginOneDriveAuth(context.Background(), syncOneDriveRedirect)
	syncV2Mu.Unlock()
	if err != nil {
		syncV2Mu.Lock()
		syncV2Err = err.Error()
		syncV2Mu.Unlock()
		return a.SyncV2Status(), err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	code, state, err := waitOneDriveCallback(ctx, start.RedirectURI, start.State, start.URL)
	if err != nil {
		syncV2Mu.Lock()
		syncV2Err = err.Error()
		syncV2Mu.Unlock()
		return a.SyncV2Status(), err
	}

	syncV2Mu.Lock()
	defer syncV2Mu.Unlock()
	status, err := mgr.CompleteOneDriveAuth(context.Background(), start.RedirectURI, code, state, start.CodeVerifier)
	if err != nil {
		syncV2Err = err.Error()
		return status, err
	}
	syncAccountID = status.AccountID
	syncV2RememberAccount(status)
	syncV2ActiveFlag.Store(true)
	syncV2StartupPending.Store(true)
	fileSyncV2LoggedOut.Store(false)
	fileSyncOnV2AccountLogin(status.AccountID, syncProviderPref)
	syncV2SettingsOnAccountSwitch(status.AccountID, syncProviderPref)
	fileSyncKick()
	syncV2Err = ""
	saveCurrentConfig()
	go syncV2SettingsBackgroundOnce()
	return status, nil
}

// waitOneDriveCallback 监听 redirect_uri 的 loopback 端口，校验 state 后返回 code。
func waitOneDriveCallback(ctx context.Context, redirectURI, wantState, authURL string) (string, string, error) {
	u, err := url.Parse(redirectURI)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return "", "", fmt.Errorf("%w: invalid OneDrive redirect uri", cloudsync.ErrInvalidInput)
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return "", "", fmt.Errorf("%w: OneDrive redirect must be loopback", cloudsync.ErrInvalidInput)
	}
	port := u.Port()
	if port == "" {
		return "", "", fmt.Errorf("%w: OneDrive redirect needs a fixed port", cloudsync.ErrInvalidInput)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return "", "", fmt.Errorf("cloudsync: OneDrive callback listen: %w", err)
	}
	defer ln.Close()

	type callback struct {
		code  string
		state string
		err   error
	}
	result := make(chan callback, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if e := q.Get("error"); e != "" {
			select {
			case result <- callback{err: fmt.Errorf("cloudsync: OneDrive authorization: %s %s", e, q.Get("error_description"))}:
			default:
			}
			_, _ = io.WriteString(w, "授权失败，可以关闭此页。")
			return
		}
		code, state := q.Get("code"), q.Get("state")
		if code == "" || state != wantState {
			select {
			case result <- callback{err: fmt.Errorf("%w: OneDrive callback code/state invalid", cloudsync.ErrUnauthorized)}:
			default:
			}
			_, _ = io.WriteString(w, "授权回调无效，可以关闭此页。")
			return
		}
		select {
		case result <- callback{code: code, state: state}:
		default:
		}
		_, _ = io.WriteString(w, "登录完成，可以关闭此页。")
	})}
	go func() { _ = srv.Serve(ln) }()
	// 优雅关闭：等回调响应（「登录完成」页）写完再断开。直接 srv.Close() 会在竞态里截断响应，
	// 浏览器显示“页面加载出错”，但登录其实已成功（现场偶发）。
	defer func() {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelShutdown()
		_ = srv.Shutdown(shutdownCtx)
		_ = srv.Close()
	}()

	if err := browser.OpenURL(authURL); err != nil {
		return "", "", fmt.Errorf("cloudsync: open OneDrive login browser: %w", err)
	}
	select {
	case <-ctx.Done():
		return "", "", fmt.Errorf("cloudsync: OneDrive login timeout")
	case cb := <-result:
		if cb.err != nil {
			return "", "", cb.err
		}
		if strings.TrimSpace(cb.code) == "" {
			return "", "", fmt.Errorf("%w: empty OneDrive code", cloudsync.ErrUnauthorized)
		}
		return cb.code, cb.state, nil
	}
}
