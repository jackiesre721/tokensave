package filter

import "regexp"

// RedactSecrets masks common credentials before tool output is stored in the
// local index or recall cache. It is intentionally pattern-based and errs on
// preserving non-secret code: assignments are only redacted when the value
// looks like a generated secret (length >= 12 with both letters and digits).
var secretPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`), "sk-[REDACTED]"},
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`), "[REDACTED_GH]"},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`), "[REDACTED_GH]"},
	{regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), "[REDACTED_AWS]"},
	{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`), "[REDACTED_SLACK]"},
	{regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`), "[REDACTED_GOOGLE]"},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`), "[REDACTED_JWT]"},
	{regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{20,}`), "Bearer [REDACTED]"},
}

var privKeyRe = regexp.MustCompile(`(?s)(-----BEGIN [A-Z ]*PRIVATE KEY-----).*?(-----END [A-Z ]*PRIVATE KEY-----)`)

var secretAssignRe = regexp.MustCompile(`(?i)\b((?:api[_-]?key|secret|token|password|passwd|access[_-]?token|auth[_-]?token|client[_-]?secret|private[_-]?key)\s*[:=]\s*["']?)([A-Za-z0-9._~+/=-]{12,})`)

func secretLike(v string) bool {
	hasDigit, hasLetter := false, false
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			hasLetter = true
		}
	}
	return hasDigit && hasLetter
}

// RedactSecrets masks API keys, tokens, JWTs, bearer tokens and private key
// blocks in s.
func RedactSecrets(s string) string {
	if s == "" {
		return s
	}
	out := privKeyRe.ReplaceAllString(s, "$1\n[REDACTED PRIVATE KEY]\n$2")
	for _, p := range secretPatterns {
		out = p.re.ReplaceAllString(out, p.repl)
	}
	out = secretAssignRe.ReplaceAllStringFunc(out, func(m string) string {
		sub := secretAssignRe.FindStringSubmatch(m)
		if len(sub) != 3 || !secretLike(sub[2]) {
			return m
		}
		return sub[1] + "[REDACTED]"
	})
	return out
}
