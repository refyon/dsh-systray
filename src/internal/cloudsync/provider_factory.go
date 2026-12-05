package cloudsync

import (
	"fmt"
	"strings"
)

type ProviderKind string

const (
	ProviderOneDrive   ProviderKind = "onedrive"
	ProviderCloudflare ProviderKind = "cloudflare"
)

type ProviderConfig struct {
	Kind       ProviderKind
	OneDrive   OneDriveConfig
	Cloudflare CloudflareConfig
}

func NewProvider(cfg ProviderConfig) (Provider, error) {
	switch ProviderKind(strings.ToLower(strings.TrimSpace(string(cfg.Kind)))) {
	case ProviderOneDrive:
		return NewOneDriveProvider(cfg.OneDrive)
	case ProviderCloudflare:
		return NewCloudflareProvider(cfg.Cloudflare)
	default:
		return nil, fmt.Errorf("%w: unknown provider %q", ErrInvalidInput, cfg.Kind)
	}
}
