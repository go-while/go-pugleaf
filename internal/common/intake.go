package common

// Pure helpers for article intake (POST/IHAVE/TAKETHIS and the bulk fetch paths).
// Stdlib only: this file must not import database, nntp or processor.

import (
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// ErrIntakeRejected marks a permanent rejection of an article (validation or policy).
// Producers wrap it as fmt.Errorf("%w: <reason>", ErrIntakeRejected); the reason after
// the first ": " is one of a fixed set of short strings (never client input), for example
// "invalid header block", "missing mandatory header", "invalid message-id", "invalid newsgroups".
var ErrIntakeRejected = errors.New("article rejected")

// ErrCleanfeed identifies a deliberate Cleanfeed policy refusal.
var ErrCleanfeed = errors.New("Cleanfeed")

// ErrIntakeTemporary marks a temporary intake failure (history or database error); the
// sender may retry the article later. Producers wrap it like ErrIntakeRejected.
var ErrIntakeTemporary = errors.New("temporary intake failure")

// ErrIntakeNotRemembered marks a permanent rejection of this offer that must NOT be
// remembered in the history index (INN remembertrash): the refusal depends on a setting, not
// on the article, so the same article must be judged again when it is offered later. Today
// only the peer age cutoff (PeerArticleMaxAgeHours) uses it: raising or disabling the setting
// must bring the refused articles back. The reply is the same as for any other rejection.
var ErrIntakeNotRemembered = errors.New("rejection not remembered")

// NotRemembered marks err (a rejection wrapping ErrIntakeRejected) as one the history index
// must not remember. The message is unchanged, so the NNTP reply keeps its reason, and
// errors.Is reports both ErrIntakeRejected and ErrIntakeNotRemembered.
func NotRemembered(err error) error {
	if err == nil {
		return nil
	}
	return notRememberedError{err: err}
}

// notRememberedError is the wrapper NotRemembered returns.
type notRememberedError struct{ err error }

func (e notRememberedError) Error() string        { return e.err.Error() }
func (e notRememberedError) Unwrap() error        { return e.err }
func (e notRememberedError) Is(target error) bool { return target == ErrIntakeNotRemembered }

// maximum lengths used by the intake helpers
const (
	intakeMaxMessageIDLen = 250 // RFC 5536 §3.1.3
	intakeMaxGroupNameLen = 255 // RFC 5536 §3.1.4 (D8)
)

// MaxLineOctets is the longest article line RFC 5322 §2.1.1 allows, without CRLF. A header
// line (the Path field and its continuation lines excepted: the Path grows by our own
// identity) or a body line longer than this refuses the article on POST and peer intake
// (the bulk path of the fetcher and the importers takes it, go-while 2026-12-13) and makes a
// stored article unsendable to peers; it is never truncated or split.
const MaxLineOctets = 998

// ErrLineTooLong is the intake refusal of an article with a line longer than MaxLineOctets.
var ErrLineTooLong = fmt.Errorf("%w: line longer than 998 octets", ErrIntakeRejected)

// HasLongHeaderLine reports whether a header line other than the Path field line and its
// continuation lines is longer than MaxLineOctets.
func HasLongHeaderLine(lines []string) bool {
	inPath := false
	for _, l := range lines {
		if l == "" || (l[0] != ' ' && l[0] != '\t') {
			colon := strings.IndexByte(l, ':')
			inPath = colon > 0 && strings.EqualFold(l[:colon], "Path")
		}
		if !inPath && len(l) > MaxLineOctets {
			return true
		}
	}
	return false
}

// HasLongBodyLine reports whether a body line is longer than MaxLineOctets: one of lines
// (without CRLF), or one of text, the stored form joined by "\n" (one trailing CR per line
// is not counted, it is the line end on the wire).
func HasLongBodyLine(lines []string, text string) bool {
	for _, l := range lines {
		if len(l) > MaxLineOctets {
			return true
		}
	}
	for text != "" {
		l := text
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			l, text = text[:i], text[i+1:]
		} else {
			text = ""
		}
		if len(strings.TrimSuffix(l, "\r")) > MaxLineOctets {
			return true
		}
	}
	return false
}

// laxMessageID switches ValidMessageID from RFC 5536 to RFC 3977 message-id syntax (INN's
// laxmid). It is set once at program start (-laxmid of nntp-fetcher and nntp-server) before
// any connection or worker starts; the atomic only keeps a late reader race-free.
var laxMessageID atomic.Bool

// SetLaxMessageID turns the lax message-id syntax on or off for the whole process (see
// ValidMessageID). Call it once at program start; the default is strict.
func SetLaxMessageID(on bool) { laxMessageID.Store(on) }

// LaxMessageID reports whether the lax message-id syntax is on.
func LaxMessageID() bool { return laxMessageID.Load() }

// ValidMessageID reports whether s is a syntactically valid message-id. By default
// (strict) that is the RFC 5536 msg-id of ValidStrictMessageID. POST always uses the strict
// check (a poster must not claim a gateway's guessable id). With SetLaxMessageID(true)
// it is the RFC 3977 §3.6 message-id of ValidLaxMessageID instead: no "@" is needed, so
// the ids of old mailing-list gateways such as <12799969_70875456> pass. Every id the
// strict syntax accepts is also accepted in lax mode.
func ValidMessageID(s string) bool {
	if laxMessageID.Load() {
		return ValidLaxMessageID(s)
	}
	return ValidStrictMessageID(s)
}

// ValidLaxMessageID reports whether s is an RFC 3977 §3.6 message-id, whatever
// SetLaxMessageID says: "<" 1*248(%x21-3D / %x3F-7E) ">", that is 3..250 octets, enclosed in
// "<" and ">", every inner octet visible US-ASCII (no SP, no control) except ">".
func ValidLaxMessageID(s string) bool {
	if len(s) > intakeMaxMessageIDLen || len(s) < 3 || s[0] != '<' || s[len(s)-1] != '>' {
		return false
	}
	for i := 1; i < len(s)-1; i++ {
		if c := s[i]; c < 0x21 || c > 0x7E || c == '>' {
			return false
		}
	}
	return true
}

// ValidStrictMessageID reports whether s is a syntactically valid RFC 5536 message-id
// (RFC 5536 §3.1.3, RFC 3977 §3.6), whatever SetLaxMessageID says: at most 250 octets,
// enclosed in "<" and ">", every inner octet in %x21-7E, no ">" and no "<" except inside
// a no-fold-literal id-right (decision D3: "<" is RFC 5536 mdtext, so "<x@[a<b]>" is
// valid), exactly one "@" outside a "[...]" literal, a non-empty left part and a right
// part that is either dot-atom-text or a no-fold-literal "[...]".
func ValidStrictMessageID(s string) bool {
	if len(s) > intakeMaxMessageIDLen || len(s) < 5 || s[0] != '<' || s[len(s)-1] != '>' {
		return false
	}
	inner := s[1 : len(s)-1]
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		// ">" would end the message-id on the wire, so it is never valid inside one;
		// "<" is checked per part below.
		if c < 0x21 || c > 0x7E || c == '>' {
			return false
		}
	}
	at := strings.IndexByte(inner, '@')
	if at <= 0 || at == len(inner)-1 {
		return false
	}
	if strings.IndexByte(inner[:at], '<') >= 0 {
		return false // id-left: no-fold-quote has no mdtext, so "<" is invalid there
	}
	right := inner[at+1:]
	if right[0] == '[' {
		// no-fold-literal = "[" *( mdtext / "\[" / "\]" / "\\" ) "]"; mdtext excludes
		// "[", "\" and "]", which may only appear as these escaped pairs
		if len(right) < 2 || right[len(right)-1] != ']' {
			return false
		}
		end := len(right) - 1 // index of the closing "]"
		for i := 1; i < end; i++ {
			switch right[i] {
			case '[', ']':
				return false
			case '\\':
				if i+1 >= end {
					return false
				}
				switch right[i+1] {
				case '[', ']', '\\':
					i++
				default:
					return false
				}
			}
		}
		return true
	}
	return isDotAtomText(right)
}

// isDotAtomText reports whether s is RFC 5322 dot-atom-text: 1*atext *("." 1*atext).
func isDotAtomText(s string) bool {
	if s == "" || s[0] == '.' || s[len(s)-1] == '.' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if s[i-1] == '.' {
				return false
			}
			continue
		}
		if !isAtext(c) {
			return false
		}
	}
	return true
}

// isAtext reports whether c is an RFC 5322 atext octet.
func isAtext(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-/=?^_`{|}~", c) >= 0
}

// ValidGroupNameSyntax reports whether name follows the RFC 5536 §3.1.4 grammar
// (decision D8): component *("." component), component = 1*(ALPHA / DIGIT / "+" / "-" / "_"),
// at most 255 octets. Upper case is syntactically valid.
func ValidGroupNameSyntax(name string) bool {
	if name == "" || len(name) > intakeMaxGroupNameLen {
		return false
	}
	compLen := 0
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '.':
			if compLen == 0 {
				return false
			}
			compLen = 0
			continue
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '+', c == '-', c == '_':
			compLen++
		default:
			return false
		}
	}
	return compLen > 0
}

// IsReservedGroupName reports whether name is reserved (decision D8, compared lower-case):
// first component "example", "to" or "control"; whole name "junk" or "poster";
// any component "all" or "ctl".
func IsReservedGroupName(name string) bool {
	lname := strings.ToLower(name)
	switch lname {
	case "junk", "poster":
		return true
	}
	comps := strings.Split(lname, ".")
	switch comps[0] {
	case "example", "to", "control":
		return true
	}
	for _, comp := range comps {
		if comp == "all" || comp == "ctl" {
			return true
		}
	}
	return false
}

// ParseNewsgroups splits a Newsgroups header value on ",", trims SP/TAB around each
// element, skips empty elements and removes duplicates (keeping the first occurrence).
// It returns an error wrapping ErrIntakeRejected ("invalid newsgroups") on the first name
// that fails ValidGroupNameSyntax and when no name is left.
func ParseNewsgroups(value string) ([]string, error) {
	var names []string
	seen := make(map[string]struct{})
	for _, elem := range strings.Split(value, ",") {
		name := strings.Trim(elem, " \t")
		if name == "" {
			continue
		}
		if !ValidGroupNameSyntax(name) {
			return nil, fmt.Errorf("%w: invalid newsgroups", ErrIntakeRejected)
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%w: invalid newsgroups", ErrIntakeRejected)
	}
	return names, nil
}

// HeaderBlockMode selects the rules of CheckHeaderBlock. Strict and relay mode refuse a line
// longer than MaxLineOctets, the Path field excepted; fetch mode has no line limit (rule 5 of
// CheckHeaderBlockDefects).
type HeaderBlockMode int

const (
	// HeaderBlockStrict mirrors nnrpd (INN): POST, and a peer whose header_check is
	// "strict". Every defect rejects: a bare CR or LF, any C0 control except TAB, a field
	// name not followed by exactly ": ", an empty field value, a malformed continuation line
	// and a duplicate core header. It is the zero value.
	HeaderBlockStrict HeaderBlockMode = iota
	// HeaderBlockFetch is used for fetched and imported articles (the bulk path): NUL and
	// duplicate core headers reject, malformed lines are dropped (normalized), and a bare
	// CR or LF is kept verbatim and counted (decision 2026-11-11, "Fetch = relay rules";
	// the NUL of a fetched body is refused by the caller). No line length limit.
	HeaderBlockFetch
	// HeaderBlockRelay mirrors innd (INN): a peer whose header_check is "relay" (the
	// default), so a relaying agent does not lose articles another server accepted. A bare
	// CR or LF is kept verbatim and counted, the other C0 controls and 8-bit octets pass,
	// and a field value may be empty; NUL, a field name
	// whose colon is not followed by SP or HTAB, a malformed continuation line and a
	// duplicate core header still reject.
	HeaderBlockRelay
)

// headers that must not appear twice in strict and relay mode (lower-case names)
var intakeStrictUniqueHeaders = map[string]struct{}{
	"date": {}, "from": {}, "message-id": {}, "newsgroups": {}, "path": {}, "subject": {},
	"references": {}, "injection-date": {}, "injection-info": {}, "xref": {}, "control": {},
	"supersedes": {}, "approved": {},
}

// headers that must not appear twice in fetch mode (lower-case names)
var intakeFetchUniqueHeaders = map[string]struct{}{
	"date": {}, "from": {}, "message-id": {}, "newsgroups": {}, "path": {}, "subject": {},
}

// HeaderDefects counts the defects a lax mode (relay, fetch) accepted in the header block it
// kept. innd logs them once per article instead of refusing the article.
type HeaderDefects struct {
	BareCR int // CR octets inside a kept header line (innd "CR without LF")
	BareLF int // LF octets inside a kept header line (innd "LF without CR")
}

// CheckHeaderBlock is CheckHeaderBlockDefects without the defect counts.
func CheckHeaderBlock(lines []string, mode HeaderBlockMode) ([]string, error) {
	out, _, err := CheckHeaderBlockDefects(lines, mode)
	return out, err
}

// CheckHeaderBlockDefects validates an article header block. The lines are un-stuffed,
// without CRLF and without the empty separator line. Rules:
//  1. a line containing NUL rejects in every mode. A bare CR or LF rejects in strict mode;
//     relay and fetch mode keep the line verbatim and count the octet in the returned
//     HeaderDefects (innd art.c: "Article accepted but includes CR without LF"). Strict
//     mode also rejects every other C0 control except TAB; relay and fetch let them pass
//     (ESC in ISO-2022-JP headers), and no mode looks at 8-bit octets.
//  2. a line starting with SP/TAB without a preceding field line (first line, or after a
//     dropped line), or a continuation line made only of SP/TAB (RFC 5322 §3.2.2):
//     strict and relay reject, fetch drops it (a dropped whitespace-only line keeps the
//     field open).
//  3. a non-continuation line without ":", with an empty field name, or with a name octet
//     outside %x21-39 / %x3B-7E (this covers a lone "."): strict and relay reject, fetch
//     drops it and its continuation lines. Strict needs exactly ": " after the name and a
//     non-empty value (RFC 5536 §2.2, nnrpd); relay needs SP or HTAB after the colon and
//     accepts an empty value (innd "No colon-space in header"); fetch requires neither.
//  4. a second copy (case-insensitive name) of Date, From, Message-ID, Newsgroups, Path,
//     Subject rejects in every mode; strict and relay mode also reject a second References,
//     Injection-Date, Injection-Info, Xref, Control, Supersedes or Approved.
//  5. strict and relay mode: a line longer than MaxLineOctets (998) rejects with
//     ErrLineTooLong, except the Path field line and its continuation lines. Fetch mode has
//     no length limit (go-while 2026-12-13: old archives hold long lines; the feed to peers
//     skips such articles). The server prepends its own Path
//     identity (feedPath on the feed path, injectProtoArticle on POST) before intake sees
//     the block, so that length is not the sender's doing.
//
// A mode value that is none of the three constants is treated as strict (the safe default).
// Errors wrap ErrIntakeRejected with the reason "invalid header block" (rule 5: ErrLineTooLong).
// The input slice is returned unchanged when nothing was dropped, otherwise a new slice; the
// input is never modified.
func CheckHeaderBlockDefects(lines []string, mode HeaderBlockMode) ([]string, HeaderDefects, error) {
	var defects HeaderDefects
	switch mode {
	case HeaderBlockFetch, HeaderBlockRelay:
	default:
		mode = HeaderBlockStrict // an unknown mode value is strict
	}
	strict := mode == HeaderBlockStrict
	dropsBadLines := mode == HeaderBlockFetch
	lengthLimit := mode != HeaderBlockFetch // rule 5
	unique := intakeStrictUniqueHeaders
	if mode == HeaderBlockFetch {
		unique = intakeFetchUniqueHeaders
	}
	reject := func() ([]string, HeaderDefects, error) {
		return nil, HeaderDefects{}, fmt.Errorf("%w: invalid header block", ErrIntakeRejected)
	}
	var out []string // nil until the first dropped line
	dropped := false
	drop := func(i int) {
		if !dropped {
			dropped = true
			out = make([]string, 0, len(lines)-1)
			out = append(out, lines[:i]...)
		}
	}
	keep := func(line string, cr, lf int) {
		defects.BareCR += cr // only the lines that stay are "accepted" with their defects
		defects.BareLF += lf
		if dropped {
			out = append(out, line)
		}
	}
	seen := make(map[string]struct{})
	havePrevField := false
	inPathField := false // the current field is Path: rule 5 does not apply to it
	for i, line := range lines {
		// rule 1
		cr, lf := 0, 0
		for j := 0; j < len(line); j++ {
			c := line[j]
			switch {
			case c == 0:
				return reject()
			case c == '\r':
				if strict {
					return reject()
				}
				cr++
			case c == '\n':
				if strict {
					return reject()
				}
				lf++
			case c < 0x20 && c != '\t':
				if strict {
					return reject()
				}
			}
		}
		// rule 2
		if line != "" && (line[0] == ' ' || line[0] == '\t') {
			// rule 5 (a continuation of the Path field is exempt, see below)
			if lengthLimit && !inPathField && len(line) > MaxLineOctets {
				return nil, HeaderDefects{}, ErrLineTooLong
			}
			if !havePrevField || strings.Trim(line, " \t") == "" {
				if !dropsBadLines {
					return reject()
				}
				drop(i)
				continue
			}
			keep(line, cr, lf)
			continue
		}
		// rule 3
		colon := strings.IndexByte(line, ':')
		if colon <= 0 || !validFieldName(line[:colon]) || !validColonSpacing(line, colon, mode) {
			// rule 5 for a line that is no field line at all
			if lengthLimit && len(line) > MaxLineOctets {
				return nil, HeaderDefects{}, ErrLineTooLong
			}
			if !dropsBadLines {
				return reject()
			}
			drop(i)
			havePrevField = false
			inPathField = false
			continue
		}
		// rule 4
		lname := strings.ToLower(line[:colon])
		// rule 5: the Path line carries the identity this server prepended, so its length
		// is never the sender's doing (plan e2e-gap-tests, review item 8)
		inPathField = lname == "path"
		if lengthLimit && !inPathField && len(line) > MaxLineOctets {
			return nil, HeaderDefects{}, ErrLineTooLong
		}
		if _, ok := unique[lname]; ok {
			if _, dup := seen[lname]; dup {
				return reject()
			}
			seen[lname] = struct{}{}
		}
		havePrevField = true
		keep(line, cr, lf)
	}
	if !dropped {
		return lines, defects, nil
	}
	return out, defects, nil
}

// validColonSpacing reports whether the colon at index colon of a field line is followed by
// the white space its mode requires (decision D4): strict needs exactly ": " and a value
// that is not only white space (RFC 5536 §2.2, nnrpd IsValidHeaderField), relay needs SP or
// HTAB and accepts an empty value (innd rejects "X:value" and "X:" as "No colon-space in
// header"), fetch requires nothing (archives carry both forms). An unknown mode value is
// treated as strict.
func validColonSpacing(line string, colon int, mode HeaderBlockMode) bool {
	switch mode {
	case HeaderBlockRelay:
		return colon+1 < len(line) && (line[colon+1] == ' ' || line[colon+1] == '\t')
	case HeaderBlockFetch:
		return true
	default: // strict
		return colon+1 < len(line) && line[colon+1] == ' ' && strings.Trim(line[colon+1:], " \t") != ""
	}
}

// validFieldName reports whether every octet of name is RFC 5322 ftext (%x21-39 / %x3B-7E).
func validFieldName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x21 || c > 0x7E || c == ':' {
			return false
		}
	}
	return name != ""
}

// isContinuationLine reports whether line continues the previous header field.
func isContinuationLine(line string) bool {
	return line != "" && (line[0] == ' ' || line[0] == '\t')
}

// headerFieldMatches reports whether line is a field line (not a continuation) named name
// (case-insensitive, surrounding whitespace of the name ignored) and returns the colon index.
func headerFieldMatches(line, name string) (int, bool) {
	if line == "" || isContinuationLine(line) {
		return -1, false
	}
	colon := strings.IndexByte(line, ':')
	if colon == -1 || !strings.EqualFold(strings.TrimSpace(line[:colon]), name) {
		return -1, false
	}
	return colon, true
}

// unfoldHeaderAt returns the value of the field line at index i (colon at colon), joined
// with its continuation lines by single spaces and trimmed.
func unfoldHeaderAt(lines []string, i, colon int) string {
	value := strings.TrimSpace(lines[i][colon+1:])
	for _, cont := range lines[i+1:] {
		if !isContinuationLine(cont) {
			break
		}
		if part := strings.TrimSpace(cont); part != "" {
			if value != "" {
				value += " "
			}
			value += part
		}
	}
	return value
}

// HeaderValue returns the value of the first field named name (case-insensitive),
// unfolded with single spaces and trimmed; "" when absent.
func HeaderValue(lines []string, name string) string {
	for i, line := range lines {
		if colon, ok := headerFieldMatches(line, name); ok {
			return unfoldHeaderAt(lines, i, colon)
		}
	}
	return ""
}

// HeaderValues returns the unfolded values of every field named name, in order.
func HeaderValues(lines []string, name string) []string {
	var values []string
	for i, line := range lines {
		if colon, ok := headerFieldMatches(line, name); ok {
			values = append(values, unfoldHeaderAt(lines, i, colon))
		}
	}
	return values
}

// ReplaceHeader replaces the first field named name, including its continuation lines,
// with one "Name: value" line, keeping the spelling of the existing field name. When the
// field is absent, "name: value" is inserted at index 0. It returns a new slice; the
// input is not modified.
func ReplaceHeader(lines []string, name, value string) []string {
	for i, line := range lines {
		colon, ok := headerFieldMatches(line, name)
		if !ok {
			continue
		}
		end := i + 1
		for end < len(lines) && isContinuationLine(lines[end]) {
			end++
		}
		out := make([]string, 0, len(lines)-(end-i)+1)
		out = append(out, lines[:i]...)
		out = append(out, strings.TrimSpace(line[:colon])+": "+value)
		out = append(out, lines[end:]...)
		return out
	}
	out := make([]string, 0, len(lines)+1)
	out = append(out, name+": "+value)
	out = append(out, lines...)
	return out
}

// RemoveHeaders drops every field named name together with its continuation lines.
// It returns the input unchanged when no such field exists, otherwise a new slice.
func RemoveHeaders(lines []string, name string) []string {
	var out []string
	removed := false
	skipping := false
	for i, line := range lines {
		if skipping && isContinuationLine(line) {
			continue
		}
		skipping = false
		if _, ok := headerFieldMatches(line, name); ok {
			if !removed {
				removed = true
				out = make([]string, 0, len(lines)-1)
				out = append(out, lines[:i]...)
			}
			skipping = true
			continue
		}
		if removed {
			out = append(out, line)
		}
	}
	if !removed {
		return lines
	}
	return out
}

// BodyHasNUL reports whether any body line holds a NUL octet (decision D2: INN refuses such
// an article on every path, so POST answers 441, IHAVE 437, TAKETHIS 439 and the fetch path
// stores nothing).
func BodyHasNUL(lines []string) bool {
	for _, l := range lines {
		if strings.IndexByte(l, 0) >= 0 {
			return true
		}
	}
	return false
}

// WireArticleSize returns the size of the article on the wire without dot-stuffing
// (RFC 3977 §8.1.1 ":bytes"): every head and body line plus CRLF, plus the CRLF of the
// separator line.
func WireArticleSize(head, body []string) int {
	size := 2
	for _, l := range head {
		size += len(l) + 2
	}
	for _, l := range body {
		size += len(l) + 2
	}
	return size
}

// intakeMsgIDEncoding is RFC 4648 base32 with the lower-case alphabet and no padding.
var intakeMsgIDEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// GenerateMessageID returns a new message-id "<" + base32(16 random octets) + "@" + identity + ">"
// (decision D4). It fails when identity is empty, the random source fails or the result is
// not a valid message-id (for example an identity containing spaces).
func GenerateMessageID(identity string) (string, error) {
	if identity == "" {
		return "", errors.New("generate message-id: empty identity")
	}
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate message-id: %w", err)
	}
	id := "<" + intakeMsgIDEncoding.EncodeToString(buf[:]) + "@" + identity + ">"
	// always RFC 5536: an id this server makes must be valid for every peer, lax or not
	if !ValidStrictMessageID(id) {
		return "", fmt.Errorf("generate message-id: invalid identity %q", identity)
	}
	return id, nil
}

// FormatNewsDate formats t as an RFC 5322 date in UTC ("Mon, 02 Jan 2006 15:04:05 +0000").
func FormatNewsDate(t time.Time) string {
	return t.UTC().Format("Mon, 02 Jan 2006 15:04:05 +0000")
}
