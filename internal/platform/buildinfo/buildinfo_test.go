package buildinfo

import "testing"

func TestFormat(t *testing.T) {
	tests := []struct {
		revision string
		dirty    bool
		want     string
	}{
		{"", false, "dev"},
		{"", true, "dev"},
		{"9ac0d70e1b2c3d4e5f60718293a4b5c6d7e8f901", false, "9ac0d70"},
		{"9ac0d70e1b2c3d4e5f60718293a4b5c6d7e8f901", true, "9ac0d70-dirty"},
		{"abc", false, "abc"},
	}
	for _, tt := range tests {
		if got := format(tt.revision, tt.dirty); got != tt.want {
			t.Errorf("format(%q, %v) = %q, want %q", tt.revision, tt.dirty, got, tt.want)
		}
	}
}

func TestVersionIsNeverEmpty(t *testing.T) {
	// Under go test there is no git revision, so this is "dev".
	if Version() == "" {
		t.Error("Version returned an empty string")
	}
}
