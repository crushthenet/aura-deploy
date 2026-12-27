package redact

import (
	"regexp"
	"strings"
)

var (
	dsnRe      = regexp.MustCompile(`(?i)\b(postgres(?:ql)?|mysql|redis|amqp|mongodb(?:\+srv)?)://[^\s"'` + "`" + `]+`)
	bearerRe   = regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._~+/=-]{8,}`)
	tokenKeyRe = regexp.MustCompile(`\b(sk-or-[A-Za-z0-9_-]{8,}|sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{16,}|gho_[A-Za-z0-9]{16,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|DO00[0-9A-Z]{16,})\b`)
	envPairRe  = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:PASSWORD|PASSWD|SECRET|TOKEN|API_KEY|ACCESS_KEY_ID|PRIVATE_KEY|DATABASE_URL|CREDENTIAL|AUTH_KEY)[A-Z0-9_]*)=([^\s"'` + "`" + `]+)`)
	amzQueryRe = regexp.MustCompile(`(?i)(X-Amz-(?:Signature|Credential|Security-Token)=)[^&\s"'` + "`" + `]+`)
)

// Text scrubs database URLs, bearer tokens, known API key formats, and sensitive KEY=VALUE pairs.
func Text(s string) string {
	if s == "" {
		return ""
	}
	out := dsnRe.ReplaceAllStringFunc(s, func(m string) string {
		if idx := strings.Index(m, "://"); idx != -1 {
			return m[:idx+3] + "<redacted>"
		}
		return "<redacted>"
	})
	out = bearerRe.ReplaceAllString(out, "${1}<redacted>")
	out = tokenKeyRe.ReplaceAllString(out, "<redacted>")
	out = envPairRe.ReplaceAllString(out, "${1}=<redacted>")
	out = amzQueryRe.ReplaceAllString(out, "${1}<redacted>")
	return out
}

// Error returns a redacted error string, or empty string if err is nil.
func Error(err error) string {
	if err == nil {
		return ""
	}
	return Text(err.Error())
}
