package userauth

import "testing"

func TestCredentialNeedsMigration(t *testing.T) {
	cases := []struct {
		name    string
		version string
		want    bool
	}{
		{"absent", "", true},
		{"older without v prefix", "0.1.9", true},
		{"older with v prefix", "v0.1.9", true},
		{"at the floor", "0.2.0", false},
		{"at the floor with v prefix", "v0.2.0", false},
		{"newer patch", "0.2.1", false},
		{"newer minor compared numerically not lexically", "0.10.0", false},
		{"not valid semver", "garbage", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := credentialNeedsMigration(tc.version); got != tc.want {
				t.Fatalf("credentialNeedsMigration(%q) = %v, want %v", tc.version, got, tc.want)
			}
		})
	}
}
