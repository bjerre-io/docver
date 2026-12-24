package service

import "regexp"

// Redaction of secret shapes in transcripts (changes/agent-runs.md, 4. Before upload).
// The uploader redacts on the laptop; docver does it again before storing, so a
// client that forgot can't leave a known shape in R2.
var secretShapes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)https?://hc-ping\.com/[A-Za-z0-9_/-]+`),
	regexp.MustCompile(`AGE-SECRET-KEY-1[0-9A-Z]{20,}`),
	regexp.MustCompile(`dvp_[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`\b(ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{30,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{40,}`),
	regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`), // JWTs
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`(?i)\b(password|passwd|secret|token|api[_-]?key)(\\?["']?\s*[:=]\s*\\?["']?)[^\s"'\\]{8,}`),
}

// Redact replaces every known secret shape with [redacted].
func Redact(b []byte) []byte {
	for _, re := range secretShapes[:len(secretShapes)-1] {
		b = re.ReplaceAll(b, []byte("[redacted]"))
	}
	return secretShapes[len(secretShapes)-1].ReplaceAll(b, []byte("$1$2[redacted]"))
}
