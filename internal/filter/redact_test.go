package filter

import "testing"

func TestRedactSecrets(t *testing.T) {
	cases := []struct {
		name, in string
		wantSub  string
		leak     string
	}{
		{"openai", "OPENAI_API_KEY=sk-abcdefghijklmnopqrstuvwxyz123456", "sk-[REDACTED]", "sk-abcdef"},
		{"github", "token: ghp_1234567890abcdefghijklmnopqrstuvwxyz", "[REDACTED_GH]", "ghp_123456"},
		{"aws", "aws=AKIAABCDEFGHIJKLMNOP", "[REDACTED_AWS]", "AKIAABCDEFGHIJKLMNOP"},
		{"bearer", "Authorization: Bearer abcdefghijklmnopqrstuvwxyz012345", "Bearer [REDACTED]", "abcdefghijklmnopqrstuvwxyz012345"},
		{"jwt", "x=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature123456", "[REDACTED_JWT]", "eyJhbGciOiJIUzI1NiJ9"},
		{"assign", "client_secret=AbCdEf1234567890xyz", "client_secret=[REDACTED]", "AbCdEf1234567890xyz"},
		{"privatekey", "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----", "[REDACTED PRIVATE KEY]", "MIIEowIBAAKCAQEA"},
	}
	for _, c := range cases {
		got := RedactSecrets(c.in)
		if !contains(got, c.wantSub) {
			t.Fatalf("%s: missing %q in %q", c.name, c.wantSub, got)
		}
		if contains(got, c.leak) {
			t.Fatalf("%s: leaked %q in %q", c.name, c.leak, got)
		}
	}
	// Non-secret code should be preserved.
	for _, keep := range []string{
		"const token = getToken()",
		"type Vessel struct {\n\tpassword string\n}",
		"if password == \"\" { return }",
	} {
		if got := RedactSecrets(keep); got != keep {
			t.Fatalf("redacted non-secret code:\n in: %q\nout: %q", keep, got)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
