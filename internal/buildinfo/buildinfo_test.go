package buildinfo

import "testing"

func TestDefaults(t *testing.T) {
	if Version != "dev" {
		t.Fatalf("Version = %q, want %q", Version, "dev")
	}
	if BuildTime != "" {
		t.Fatalf("BuildTime = %q, want empty", BuildTime)
	}
}
