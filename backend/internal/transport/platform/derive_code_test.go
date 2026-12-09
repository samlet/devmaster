package platform

import "testing"

func TestDeriveCode(t *testing.T) {
	cases := map[string]string{
		"tenant_123e4567-e89b-12d3-a456-426614174000": "tenant-123e4567-e89b-12d3-a456-426614174000",
		"ACME_Co": "acme-co",
		"--":      "",
	}
	for input, want := range cases {
		if got := deriveCode(input); got != want {
			t.Fatalf("deriveCode(%q)=%q want %q", input, got, want)
		}
	}
}
