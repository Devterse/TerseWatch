package ai

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

// Masker redacts PII and secrets from text before it is sent to the external
// AI API. It is immutable after construction and safe for concurrent use.
//
// Masking policy (applied in this order):
//   - SQL string literals (see maskSQL): only quoted string literals INSIDE an
//     SQL statement become '?'. Keywords, table/column names and numeric
//     literals are kept because they are what root-cause analysis needs
//     (which statement on which table waits for which). The one numeric
//     exception: a number compared against a column whose name looks
//     sensitive (password, pin, secret, token, phone, mobile, tel, ssn, rrn,
//     jumin, resident, card, account, acct, birth, dob — as a whole name or
//     an _-separated part, e.g. phone_no, u.card_number) becomes ?. Numeric
//     PII elsewhere is caught by the phone/card/RRN rules below. Text outside
//     SQL statements (metric key=number pairs, log prose) is never touched by
//     this step.
//   - PEM private keys (-----BEGIN ... PRIVATE KEY----- ... END ...) ->
//     <private-key>, also when the prompt renderer turned its newlines into
//     " ⏎ "; a truncated block without END is masked up to the end of its
//     base64 body.
//   - URLs with credentials: scheme://user:pass@host (also scheme://:pass@host,
//     e.g. redis-cli -u redis://:pass@cache) -> scheme://<redacted>@host; Go
//     MySQL DSNs user:pass@tcp(host)/db. The password may hold a raw "@" or "/"
//   - MySQL IDENTIFIED BY '...' (CREATE/ALTER USER), CLI flags
//     (--password X, --password=X, --pass X, -pX, --requirepass X, ...),
//     redis-cli -a X, Redis "AUTH [user] pass" commands and
//     requirepass/masterauth settings
//   - Authorization / Cookie headers, Bearer/Basic credentials
//   - JWTs (eyJ...x.y.z), AWS access key IDs, well-known token prefixes
//     (sk-ant-, sk-, ghp_, gho_, github_pat_, xoxb-/xoxp-, glpat-) and
//     Telegram bot tokens (123456789:AA...)
//   - generic key/value secrets: password=, passwd=, pwd=, secret=, token=,
//     api_key=, apikey=, access_key=, secret_access_key=, client_secret=,
//     private_key=, session_id=, REDISCLI_AUTH= (also JSON "password": "...").
//     A quoted value is masked up to its closing quote (or the end of the line
//     when cut off), an unquoted one up to the next space or double quote:
//     "&", "," and ";" may be part of a password, so what follows them is
//     masked too
//   - the value in MySQL "Duplicate entry '...' for key" errors (user data)
//   - email addresses
//   - Korean resident registration numbers (주민등록번호, YYMMDD-[1-8]NNNNNN)
//   - credit-card-like numbers (13-19 digits, Luhn-valid)
//   - phone numbers (Korean 0XX-XXXX-XXXX, unseparated 01X mobile numbers and
//     +CC international forms)
//   - IPv4 / IPv6 addresses: ALL addresses are masked, including private
//     ranges, except loopback (127.0.0.0/8, ::1) and unspecified (0.0.0.0, ::).
//     Rationale: internal addressing is infrastructure topology that we do
//     not need to share; targets are identified by their configured names.
//     A dotted quad is NOT an address but a version (kept) when
//     (a) it is part of a longer dotted number (preceded by "<digit>." or
//     followed by ".<digit>", e.g. 1.2.3.4.5), or
//     (b) it directly follows a version word, optionally with ":", "=", "_",
//     "-", spaces or a quote: v, ver, version (also redis_version, ...),
//     release, rel, build, tag, rev, revision, kernel, java, jdk, node,
//     ubuntu, windows, or a database/server product name (mariadb, mysql,
//     redis, postgres, nginx) — e.g. "mariadb 10.11.6.1", "version=1.4.2.10";
//     ("v1.4.2.10" is never matched: no word boundary after v), or
//     (c) it is a container image tag: "<repo-with-/>:1.4.2.10" or the tag of
//     an image after "image"/"이미지" ("image=app:1.4.2.10",
//     "이미지 app:1.4.2.9→app:1.4.2.10").
//     A quad followed by ":<digit>" (ip:port) is always an address.
//     Anything else ("addr:10.1.2.3", "host=10.0.0.5", a bare 1.4.2.10) is
//     masked: when in doubt we mask.
//   - user-supplied extra patterns (cfg.ExtraMaskPatterns): whole match -> <masked>
//
// Placeholders use angle brackets (<email>, <ip>, <redacted>, ...) so the
// evidence ID prefixes ("[E1]") are never touched. Masking is idempotent:
// masked text passes through unchanged (the eval fixtures rely on this).
type Masker struct {
	rules []maskRule
	extra []*regexp.Regexp
}

type maskRule struct {
	re   *regexp.Regexp
	repl func(re *regexp.Regexp, s string) string
}

func replaceWith(tmpl string) func(*regexp.Regexp, string) string {
	return func(re *regexp.Regexp, s string) string { return re.ReplaceAllString(s, tmpl) }
}

var (
	reURLCreds   = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://)[^/\s:@'"]*(?::[^/\s'"]*)?@`)
	reURLSlashPw = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://)[^/\s:@'"]*:([^\s@'"]*/[^\s@'"]*)@`)
	reHTTPPort   = regexp.MustCompile(`^(?i:https?|wss?)://[^/:]*:\d{1,5}/`)
	reGoDSN      = regexp.MustCompile(`([A-Za-z0-9_.\-]*):[^\s'"]*@((?:tcp|tcp6|unix|udp)\()`)
	reIdentBy    = regexp.MustCompile(`(?i)(\bidentified\s+(?:with\s+\S+\s+)?(?:by|as)\s+(?:password\s+)?)('[^']*'|"[^"]*"|<redacted>|\S+)`)
	reCLIFlag    = regexp.MustCompile(`(?i)(--?(?:password|passwd|pass|pwd|secret|token|api-key|apikey|auth|requirepass|masterauth)(?:\s+|=))("[^"]*"|'[^']*'|<redacted>|\S+)`)
	reShortP     = regexp.MustCompile(`(^|\s)-p("[^"]*"|'[^']*'|<redacted>|[^\s\-]\S*)`)
	reRedisAuth  = regexp.MustCompile(`"?\bAUTH"?\s+\S+(?:\s+\S+)?`)
	reRedisPass  = regexp.MustCompile(`(?i)\b(requirepass|masterauth)(\s+|\s*[:=]\s*)("[^"]*"|'[^']*'|\S+)`)
	reAuthHeader = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization\s*[:=]\s*)[^\n,;]+`)
	reCookie     = regexp.MustCompile(`(?i)\b((?:set-)?cookie\s*:\s*)[^\n]+`)
	reBearer     = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9\-._~+/]{8,}=*`)
	reJWT        = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]*`)
	reAWSKey     = regexp.MustCompile(`\b(?:AKIA|ASIA|AGPA|AIDA|AROA)[0-9A-Z]{16}\b`)
	reTokenPfx   = regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9_\-]{8,}|sk-[A-Za-z0-9]{20,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[abposr]-[A-Za-z0-9\-]{10,}|glpat-[A-Za-z0-9_\-]{16,})`)
	reTelegram   = regexp.MustCompile(`\d{8,10}:[A-Za-z0-9_-]{35}\b`)
	reKVSecret   = regexp.MustCompile(`(?i)((?:rediscli[_-]?auth|password|passwd|pwd|secret[_-]?access[_-]?key|client[_-]?secret|secret|access[_-]?token|refresh[_-]?token|token|api[_-]?key|apikey|access[_-]?key|private[_-]?key|session[_-]?id)(?:\\?["'])?\s*[:=]\s*)(\\"(?:[^"\\\n]|\\[^"\n])*(?:\\")?|"(?:[^"\\\n]|\\.)*"?|'[^'\n]*'?|[^\s"]+)`)
	reDupEntry   = regexp.MustCompile(`(?i)(\bduplicate entry )'(?:[^\n]*?'( for key)|[^\n]*)`)
	// rePlaceholder: a value an earlier rule (or an earlier pass) already masked.
	rePlaceholder = regexp.MustCompile(`^\\?["']?<(?:redacted|token|jwt|aws-key|private-key)>\\?["']?$`)
	reEmail       = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reRRN         = regexp.MustCompile(`\b\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])-?[1-8]\d{6}\b`)
	reCard        = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	rePhoneKR     = regexp.MustCompile(`\b0\d{1,2}[-. ]\d{3,4}[-. ]\d{4}\b`)
	reMobileKR    = regexp.MustCompile(`\b01[016789]\d{7,8}\b`)
	rePhoneIntl   = regexp.MustCompile(`\+\d{1,3}[-. ]?\(?\d{1,4}\)?(?:[-. ]?\d{2,4}){2,3}\b`)
	reIPv4        = regexp.MustCompile(`\b(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b`)
	reIPv6Cand    = regexp.MustCompile(`[0-9A-Fa-f:]*:[0-9A-Fa-f:]*:[0-9A-Fa-f:.]*`)
	reRedisCLIA   = regexp.MustCompile(`(\bredis-cli\b[^\n]*?\s-a\s+)([^\s<]\S*)`)
	rePEM         = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(?:[A-Za-z0-9+/=\s\\:,.⏎\-]*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|[A-Za-z0-9+/=\s\\:,.⏎]*)`)
	// reSQLStart finds the start of an SQL statement. Lower/mixed case needs
	// the clause that makes it unambiguous (SELECT..FROM, UPDATE..SET,
	// INSERT/REPLACE INTO, DELETE FROM) so English prose like "failed to
	// update order where ..." is not SQL; an all-caps keyword followed by a
	// space is enough.
	reSQLStart = regexp.MustCompile(`(?i:\bselect\b[^\n]*?\bfrom\b|\binsert\s+(?:ignore\s+)?into\b|\bupdate\b[^\n]*?\bset\b|\bdelete\s+(?:\w+\s+)?from\b|\breplace\s+into\b)|\b(?:SELECT|INSERT|UPDATE|DELETE|REPLACE|CALL)\s`)
	// reSQLLiteral matches a quoted SQL string literal, including a literal
	// cut off by truncation (no closing quote: runs to the end of the text).
	reSQLLiteral = regexp.MustCompile(`'(?:[^'\\]|\\.|'')*(?:'|$)|"(?:[^"\\]|\\.|"")*(?:"|$)`)
	// reSQLSensitiveNum matches a number compared against a sensitive-looking
	// column (see the Masker policy).
	reSQLSensitiveNum = regexp.MustCompile(`(?i)(\b(?:\w+\.)?(?:\w+_)?(?:password|passwd|pwd|pin|secret|token|phone|mobile|tel|ssn|rrn|jumin|resident|card|account|acct|birth|birthday|dob)(?:_\w+|no|num|number)?\s*(?:=|<>|!=|<=|>=|<|>)\s*)-?\d+(?:\.\d+)?\b`)
	// reVersionCtx: text right before a dotted quad that makes it a version.
	reVersionCtx = regexp.MustCompile(`(?i)(?:(?:\b|_)(?:v|ver|version|release|rel|build|tag|rev|revision|kernel|java|jdk|node|ubuntu|windows|mariadb|mysql|redis|postgres|postgresql|nginx)[\s:=_\-]*["']?|[\w.\-]+/[\w.\-/]*:|(?:\bimage|이미지)[=:\s]+\S*:)$`)
)

// NewMasker builds a Masker. extra are additional regular expressions whose
// whole match is replaced by "<masked>"; an invalid pattern is an error.
func NewMasker(extra []string) (*Masker, error) {
	m := &Masker{
		rules: []maskRule{
			{rePEM, replaceWith(`<private-key>`)},
			{reURLCreds, replaceWith(`${1}<redacted>@`)},
			{reURLSlashPw, maskURLSlashPassword},
			{reGoDSN, replaceWith(`${1}:<redacted>@${2}`)},
			{reIdentBy, replaceWith(`${1}<redacted>`)},
			{reCLIFlag, replaceWith(`${1}<redacted>`)},
			{reShortP, replaceWith(`${1}-p<redacted>`)},
			{reRedisCLIA, replaceWith(`${1}<redacted>`)},
			{reRedisPass, replaceWith(`${1} <redacted>`)},
			{reRedisAuth, replaceWith(`AUTH <redacted>`)},
			{reAuthHeader, replaceWith(`${1}<redacted>`)},
			{reCookie, replaceWith(`${1}<redacted>`)},
			{reBearer, replaceWith(`${1} <redacted>`)},
			{reJWT, replaceWith(`<jwt>`)},
			{reAWSKey, replaceWith(`<aws-key>`)},
			{reTokenPfx, replaceWith(`<token>`)},
			{reTelegram, replaceWith(`<token>`)},
			{reKVSecret, maskKVSecret},
			{reDupEntry, replaceWith(`${1}'?'${2}`)},
			{reEmail, replaceWith(`<email>`)},
			{reRRN, replaceWith(`<rrn>`)},
			{reCard, maskCards},
			{rePhoneKR, replaceWith(`<phone>`)},
			{reMobileKR, replaceWith(`<phone>`)},
			{rePhoneIntl, replaceWith(`<phone>`)},
			{reIPv4, maskIPv4},
			{reIPv6Cand, maskIPv6},
		},
	}
	for i, p := range extra {
		if strings.TrimSpace(p) == "" {
			continue
		}
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("extra mask pattern #%d: %w", i+1, err)
		}
		m.extra = append(m.extra, re)
	}
	return m, nil
}

// Mask returns s with PII and secrets replaced by placeholders.
func (m *Masker) Mask(s string) string {
	if s == "" {
		return s
	}
	s = maskSQL(s)
	for _, r := range m.rules {
		s = r.repl(r.re, s)
	}
	for _, re := range m.extra {
		s = re.ReplaceAllString(s, "<masked>")
	}
	return s
}

// maskSQL masks string literals inside SQL statements only, line by line.
// Two shapes are recognised:
//   - a Go-quoted value key="..." (the MySQL collector renders SQL with %q:
//     sql="...", waiting_sql="...", blocking_sql="..."): the value is
//     unquoted, masked as SQL if it contains a statement, and re-quoted, so
//     the surrounding key=value structure is kept byte for byte. A value cut
//     off by truncation (no closing quote) is handled the same way;
//   - an unquoted statement in free text (a log line): masked from the
//     statement keyword to the end of the line.
//
// Everything outside a statement is left alone.
func maskSQL(s string) string {
	if !reSQLStart.MatchString(s) {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		if reSQLStart.MatchString(ln) {
			lines[i] = maskSQLLine(ln)
		}
	}
	return strings.Join(lines, "\n")
}

func maskSQLLine(ln string) string {
	var b strings.Builder
	i := 0
	for i < len(ln) {
		rest := ln[i:]
		q := strings.Index(rest, `="`)
		loc := reSQLStart.FindStringIndex(rest)
		if loc != nil && (q < 0 || loc[0] < q) {
			// A statement in free text: mask to the end of the line.
			b.WriteString(rest[:loc[0]])
			b.WriteString(maskSQLText(rest[loc[0]:]))
			return b.String()
		}
		if q < 0 {
			b.WriteString(rest)
			break
		}
		open := i + q + 1 // index of the opening quote
		b.WriteString(ln[i:open])
		end, closed := goQuotedEnd(ln, open)
		raw := ln[open:end]
		lit := raw
		if !closed {
			lit += `"`
		}
		if dec, err := strconv.Unquote(lit); err == nil {
			if reSQLStart.MatchString(dec) {
				enc := strconv.Quote(maskSQLText(dec))
				if !closed {
					enc = strings.TrimSuffix(enc, `"`)
				}
				raw = enc
			}
			b.WriteString(raw)
			i = end
			continue
		}
		// Undecodable (e.g. cut inside an escape): fall back to masking the
		// remainder as free-text SQL if it contains a statement.
		if loc := reSQLStart.FindStringIndex(raw); loc != nil {
			b.WriteString(raw[:loc[0]])
			b.WriteString(maskSQLText(raw[loc[0]:]))
		} else {
			b.WriteString(raw)
		}
		i = end
	}
	return b.String()
}

// goQuotedEnd returns the index just past the Go-quoted string starting at
// s[open] == '"' and whether it was closed; an unclosed string runs to the
// end of s.
func goQuotedEnd(s string, open int) (int, bool) {
	for j := open + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '"':
			return j + 1, true
		}
	}
	return len(s), false
}

// maskSQLText masks the literals of one SQL text (a statement and whatever
// follows it on the line).
func maskSQLText(sql string) string {
	sql = reSQLLiteral.ReplaceAllString(sql, "'?'")
	return reSQLSensitiveNum.ReplaceAllString(sql, "${1}?")
}

// maskURLSlashPassword masks scheme://user:pass@ when pass holds a raw "/".
// http://host:8080/path@x has the same shape, so a port on a web scheme is kept.
func maskURLSlashPassword(re *regexp.Regexp, s string) string {
	return re.ReplaceAllStringFunc(s, func(match string) string {
		if reHTTPPort.MatchString(match) {
			return match
		}
		return re.ReplaceAllString(match, `${1}<redacted>@`)
	})
}

// maskKVSecret masks the value of a secret key and keeps its quotes.
func maskKVSecret(re *regexp.Regexp, s string) string {
	return re.ReplaceAllStringFunc(s, func(match string) string {
		m := re.FindStringSubmatch(match)
		key, val := m[1], m[2]
		if rePlaceholder.MatchString(val) {
			return match
		}
		for _, q := range []string{`\"`, `"`, `'`} {
			if strings.HasPrefix(val, q) {
				return key + q + "<redacted>" + q
			}
		}
		return key + "<redacted>"
	})
}

func maskCards(re *regexp.Regexp, s string) string {
	return re.ReplaceAllStringFunc(s, func(match string) string {
		digits := make([]int, 0, len(match))
		for _, r := range match {
			if r >= '0' && r <= '9' {
				digits = append(digits, int(r-'0'))
			}
		}
		if len(digits) < 13 || len(digits) > 19 || !luhn(digits) {
			return match
		}
		return "<card>"
	})
}

func luhn(d []int) bool {
	sum := 0
	double := false
	for i := len(d) - 1; i >= 0; i-- {
		v := d[i]
		if double {
			v *= 2
			if v > 9 {
				v -= 9
			}
		}
		sum += v
		double = !double
	}
	return sum%10 == 0
}

func maskIPv4(re *regexp.Regexp, s string) string {
	locs := re.FindAllStringIndex(s, -1)
	if locs == nil {
		return s
	}
	var b strings.Builder
	last := 0
	for _, l := range locs {
		ip := net.ParseIP(s[l[0]:l[1]])
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || isVersionQuad(s[:l[0]], s[l[1]:]) {
			continue
		}
		b.WriteString(s[last:l[0]])
		b.WriteString("<ip>")
		last = l[1]
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// isVersionQuad reports whether a dotted quad between before and after is a
// version rather than an address (see the Masker policy).
func isVersionQuad(before, after string) bool {
	if len(after) >= 2 && after[0] == ':' && isDigit(after[1]) {
		return false // ip:port
	}
	if len(after) >= 2 && after[0] == '.' && isDigit(after[1]) {
		return true
	}
	if n := len(before); n >= 2 && before[n-1] == '.' && isDigit(before[n-2]) {
		return true
	}
	if len(before) > 64 {
		before = before[len(before)-64:]
	}
	return reVersionCtx.MatchString(before)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func maskIPv6(re *regexp.Regexp, s string) string {
	return re.ReplaceAllStringFunc(s, func(match string) string {
		cand := strings.TrimRight(match, ".")
		suffix := match[len(cand):]
		// Avoid times (10:23:45) and Go/Rust paths: require "::" or >= 5 colons.
		if !strings.Contains(cand, "::") && strings.Count(cand, ":") < 5 {
			return match
		}
		ip := net.ParseIP(cand)
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
			return match
		}
		return "<ip>" + suffix
	})
}
