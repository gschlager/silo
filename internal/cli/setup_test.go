package cli

import "testing"

func TestHasRootSubIDs(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{"empty", "", false},
		{"only regular users", "gerhard:524288:65536\n", false},
		{"root by name", "gerhard:524288:65536\nroot:1000000:1000000000\n", true},
		{"root by uid", "0:1000000:1000000000\n", true},
		{"no trailing newline", "gerhard:524288:65536\nroot:1000000:1000000000", true},
		{"user named like root", "rootless:524288:65536\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasRootSubIDs(tt.content); got != tt.want {
				t.Errorf("hasRootSubIDs(%q) = %v, want %v", tt.content, got, tt.want)
			}
		})
	}
}
