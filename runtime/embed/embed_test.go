package embedded

import "testing"

func TestGuestAgentArchitectureSelection(t *testing.T) {
	if _, err := GuestAgent("mips"); err == nil {
		t.Fatal("GuestAgent(mips) should fail")
	}
	amd64, err := GuestAgent("x86_64")
	if err != nil || len(amd64) == 0 {
		t.Fatalf("GuestAgent(x86_64) error = %v, len = %d", err, len(amd64))
	}
	arm64, err := GuestAgent("aarch64")
	if err != nil || len(arm64) == 0 {
		t.Fatalf("GuestAgent(aarch64) error = %v, len = %d", err, len(arm64))
	}
	if string(amd64) == string(arm64) {
		t.Fatal("amd64 and arm64 guest-agent assets are identical")
	}
}
