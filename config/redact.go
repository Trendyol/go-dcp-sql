package config

import (
	"regexp"
	"strings"
)

var (
	kvSecretPattern    = regexp.MustCompile(`(?i)\b(password|pwd)\s*=\s*(?:'(?:\\.|[^'])*'|"[^"]*"|[^\s;]+)`)
	querySecretPattern = regexp.MustCompile(`(?i)([?&](?:password|pwd|token|secret|access_token)=)([^&#\s]+)`)
	mysqlDSNPattern    = regexp.MustCompile(`(^|[\s"'(\[])([^:\s"'/@]+):([^@\s"']+)@((?:tcp|unix|udp)\([^)]*\)|/)`)
)

// RedactDSN masks embedded passwords across URL, libpq key-value, ODBC, and Go-MySQL DSN formats.
func RedactDSN(dsn string) string {
	if strings.TrimSpace(dsn) == "" {
		return dsn
	}
	return SanitizeCredentialsInText(dsn)
}

// SanitizeCredentialsInText scrubs credentials from embedded URLs, query parameters,
// libpq/ODBC password fields, and Go-MySQL DSN tokens in arbitrary error or log text.
func SanitizeCredentialsInText(text string) string {
	if text == "" {
		return text
	}
	out := redactURLsInText(text)
	out = mysqlDSNPattern.ReplaceAllString(out, "${1}${2}:"+redactedValue+"@${4}")
	out = querySecretPattern.ReplaceAllString(out, "${1}"+redactedValue)
	out = kvSecretPattern.ReplaceAllStringFunc(out, func(m string) string {
		eq := strings.IndexByte(m, '=')
		if eq < 0 {
			return redactedValue
		}
		return m[:eq+1] + redactedValue
	})
	return out
}

func isSchemeChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') || b == '+' || b == '-' || b == '.' || b == '_'
}

func isHardURLStopByte(b byte) bool {
	return b <= 0x20 || b == '"' || b == '<' || b == '>' || b == '`' || b == 0x7f
}

func isSoftURLStopByte(b byte) bool {
	switch b {
	case ')', ']', '}', ',', ';', '\'':
		return true
	default:
		return false
	}
}

func findURLStart(s string, sepIdx int) int {
	start := sepIdx
	for start > 0 && isSchemeChar(s[start-1]) {
		start--
	}
	if start == sepIdx {
		return -1
	}
	first := s[start]
	if (first < 'a' || first > 'z') && (first < 'A' || first > 'Z') {
		return -1
	}
	return start
}

func findAuthorityAtIndex(candidate string) int {
	atRel := -1
	for i := range len(candidate) {
		if candidate[i] == '/' || candidate[i] == '?' || candidate[i] == '#' {
			break
		}
		if candidate[i] == '@' {
			atRel = i
		}
	}
	return atRel
}

func findBalancedURLStop(candidate string, scanStart int) int {
	var parenDepth, bracketDepth, braceDepth int
	for i := scanStart; i < len(candidate); i++ {
		switch candidate[i] {
		case '(':
			parenDepth++
		case ')':
			if parenDepth == 0 {
				return i
			}
			parenDepth--
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth == 0 {
				return i
			}
			bracketDepth--
		case '{':
			braceDepth++
		case '}':
			if braceDepth == 0 {
				return i
			}
			braceDepth--
		default:
			if isSoftURLStopByte(candidate[i]) && candidate[i] != ',' {
				return i
			}
		}
	}
	return -1
}

func findURLEnd(s string, afterSep int) int {
	// Include any '@' userinfo segment even if the password contains soft-stop chars like ), ], }.
	limit := afterSep
	for limit < len(s) && !isHardURLStopByte(s[limit]) {
		if s[limit] == '\\' && limit+1 < len(s) && s[limit+1] == '"' {
			break
		}
		limit++
	}
	candidate := s[afterSep:limit]
	// Stop at balanced closing delimiters only after any authority userinfo '@'.
	scanStart := 0
	if atRel := findAuthorityAtIndex(candidate); atRel >= 0 {
		scanStart = atRel + 1
	}
	if stop := findBalancedURLStop(candidate, scanStart); stop >= 0 {
		return afterSep + stop
	}
	end := limit
	for end > afterSep && (s[end-1] == '.' || s[end-1] == ',' || s[end-1] == ':') {
		end--
	}
	return end
}

func redactURLsInText(s string) string {
	var b strings.Builder
	pos := 0
	for pos < len(s) {
		rel := strings.Index(s[pos:], "://")
		if rel < 0 {
			if b.Len() == 0 {
				return s
			}
			b.WriteString(s[pos:])
			return b.String()
		}
		sepIdx := pos + rel
		start := findURLStart(s, sepIdx)
		if start < 0 {
			if b.Len() > 0 {
				b.WriteString(s[pos : sepIdx+3])
			}
			pos = sepIdx + 3
			continue
		}
		afterSep := sepIdx + 3
		end := findURLEnd(s, afterSep)
		token := s[afterSep:end]
		atIdx := -1
		for i := range len(token) {
			if token[i] == '/' || token[i] == '?' || token[i] == '#' {
				break
			}
			if token[i] == '@' {
				atIdx = i
			}
		}
		if atIdx >= 0 {
			if b.Len() == 0 {
				b.Grow(len(s))
				b.WriteString(s[:afterSep])
			} else {
				b.WriteString(s[pos:afterSep])
			}
			b.WriteString(redactedValue)
			b.WriteString(token[atIdx:])
		} else if b.Len() > 0 {
			b.WriteString(s[pos:end])
		}
		pos = end
	}
	if b.Len() == 0 {
		return s
	}
	return b.String()
}
