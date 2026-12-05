package cloudsync

import "testing"

func TestNewProviderFactory(t *testing.T) {
	od, err := NewProvider(ProviderConfig{Kind: ProviderOneDrive, OneDrive: OneDriveConfig{ClientID: "client", RedirectURI: "http://localhost/cb"}})
	if err != nil || od.ID() != "onedrive" {
		t.Fatalf("OneDrive = %v, %v", od, err)
	}
	if _, err := NewProvider(ProviderConfig{Kind: "unknown"}); err == nil {
		t.Fatal("expected unknown provider error")
	}
}
