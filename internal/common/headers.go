// Package common provides shared utilities for go-pugleaf
package common

import (
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/go-while/go-pugleaf/internal/models"
)

var VERBOSE_HEADERS bool = false
var IgnoreGoogleHeaders bool = false

// CopyXrefMode is set by nntp-transfer from the main DB key CopyXrefMode (copy/xref mode):
// RelayHeaders and ReconstructHeaders (with withPath) then keep the stored Xref unchanged
// instead of dropping it. Only nntp-transfer sets it; the peer feeds of nntp-server never do.
var CopyXrefMode bool = false
var UseStrictGroupValidation bool = false
var ErrNoNewsgroups = fmt.Errorf("ErrNoNewsgroups")
var unwantedChars = "\t\x00;:,<>#*()[]{}?!%$§/\\@\"'`"
var (
	// Do NOT change this here! these are needed for runtime !
	// validGroupNameRegex validates newsgroup names according to RFC standards
	// Pattern: lowercase alphanumeric start, components separated by dots, no trailing dots/hyphens
	SeparatorRegex            = regexp.MustCompile(`[,;:\s]+`)
	MultipleDots              = regexp.MustCompile(`\.{2,}`)
	validGroupNameRegexStrict = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*(?:\.[a-z0-9][a-z0-9-]*)+$`)
	validGroupNameRegexchar   = regexp.MustCompile(`^[a-zA-Z0-9]{1,255}$`)
	validGroupNameRegexLazy   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+&-]*$`)
	validGroupNameRegexSingle = regexp.MustCompile(`^[A-Za-z0-9-_+&][A-Za-z0-9-_+&]{1,64}$`)
	validGroupNameRegexCaps   = regexp.MustCompile(`^[A-Za-z0-9-_+&][A-Za-z0-9-_+&]*(?:\.[A-Za-z0-9-_+&][A-Za-z0-9-_+&]*)+$`)
)

// IgnoreHeadersMap is a map version of IgnoreHeaders for fast lookup
var IgnoreHeadersMap = map[string]bool{
	"message-id": true,
	"references": true,
	"subject":    true,
	"from":       true,
	"date":       true,
	"path":       true,
	"xref":       true,
}

// PostOnlyIgnoreHeadersMap lists the stored trace headers that must not be sent when an
// article is POSTed to another server (ReconstructHeaders with withPath == false): RFC 5537
// section 3.5 lets the injecting agent reject a proto-article that already carries
// Injection-Info (pugleaf answers "441 forged trace"), and Injection-Date is set by the
// injecting agent. Relays (IHAVE/TAKETHIS, withPath == true) keep both.
var PostOnlyIgnoreHeadersMap = map[string]bool{
	"injection-info": true,
	"injection-date": true,
}

// refers to
// https://github.com/InterNetNews/inn/blob/ba39e0ace92aea2f9e59117f1757deaf28416d91/innd/innd.c#L79
// const ARTHEADER ARTheaders[] ---> HTreq
var RequiredHeadersMap = map[string]bool{
	"date":       true,
	"from":       true,
	"message-id": true,
	"newsgroups": true,
	"path":       true,
	"subject":    true,
}

var formats = []string{
	time.RFC1123Z,                     // "Mon, 02 Jan 2006 15:04:05 -0700"
	time.RFC1123,                      // "Mon, 02 Jan 2006 15:04:05 MST"
	time.RFC822,                       // "02 Jan 06 15:04 MST"
	time.RFC822Z,                      // "02 Jan 06 15:04 -0700"
	"Mon, _2 Jan 2006 15:04:05 MST",   // Single digit day
	"Mon, _2 Jan 2006 15:04:05 -0700", // Single digit day with timezone
}

// isRFCdate checks if a date string is RFC compliant for Usenet
func isRFCdate(dateStr string) bool {
	// Try to parse with common RFC formats used in Usenet

	for _, format := range formats {
		if _, err := time.Parse(format, dateStr); err == nil {
			return true
		}
	}
	return false
}

// fallbackPath is the Path value for a stored article that has none: the local
// identity (a placeholder when no hostname is configured) and the "not-for-mail"
// tail entry (RFC 5537 §3.2.1). No ".TX" diagnostic (CLI-1, decision 1).
func fallbackPath(localHost string) string {
	if localHost == "" {
		localHost = "pugleaf.invalid"
	}
	return localHost + "!not-for-mail"
}

// extractDateReceivedHeader extracts the Date-Received header value from HeadersJSON
func extractDateReceivedHeader(headersJSON string) string {
	headerLines := strings.Split(headersJSON, "\n")
	for _, line := range headerLines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(line), "date-received:") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				return strings.TrimSpace(parts[1])
			}
		}
	}
	return ""
}

// parseDateReceivedHeader parses Date-Received header using common NNTP date formats
func parseDateReceivedHeader(dateStr string) time.Time {
	if dateStr == "" {
		return time.Time{}
	}

	// Convert common timezone abbreviations to numeric offsets
	// This handles the issue where Go's time.Parse() doesn't recognize abbreviations like EDT
	timezoneMap := map[string]string{
		"EDT": "-0400", // Eastern Daylight Time (UTC-4)
		"EST": "-0500", // Eastern Standard Time (UTC-5)
		"CDT": "-0500", // Central Daylight Time (UTC-5)
		"CST": "-0600", // Central Standard Time (UTC-6)
		"MDT": "-0600", // Mountain Daylight Time (UTC-6)
		"MST": "-0700", // Mountain Standard Time (UTC-7)
		"PDT": "-0700", // Pacific Daylight Time (UTC-7)
		"PST": "-0800", // Pacific Standard Time (UTC-8)
	}

	// Replace timezone abbreviations with numeric offsets
	normalizedDateStr := dateStr
	for abbr, offset := range timezoneMap {
		normalizedDateStr = strings.Replace(normalizedDateStr, " "+abbr, " "+offset, 1)
	}

	// Date-Received: Sat, 26-Sep-87 10:35:30 EDT -> Sat, 26-Sep-87 10:35:30 -0400
	// Common Date-Received formats seen in NNTP
	dateFormats := []string{
		"Mon, _2-Jan-06 15:04:05 -0700",   // e.g., "Sat, 26-Sep-87 10:35:30 -0400" (numeric offset)
		"Mon, 02-Jan-06 15:04:05 -0700",   // with leading zero
		"Mon, _2-Jan-2006 15:04:05 -0700", // 4-digit year version
		"Mon, 02-Jan-2006 15:04:05 -0700", // 4-digit year with leading zero
		"Mon, _2-Jan-06 15:04:05 MST",     // fallback for unrecognized abbreviations
		"Mon, 02-Jan-06 15:04:05 MST",     // fallback with leading zero
		"Mon, _2-Jan-2006 15:04:05 MST",   // fallback 4-digit year
		"Mon, 02-Jan-2006 15:04:05 MST",   // fallback 4-digit year with leading zero
		time.RFC1123Z,                     // Standard RFC format
		time.RFC1123,                      // Standard RFC format
		time.RFC822Z,                      // RFC822 with timezone
		time.RFC822,                       // RFC822
	}

	for _, format := range dateFormats {
		if t, err := time.Parse(format, normalizedDateStr); err == nil {
			return t
		}
	}

	return time.Time{}
}

func parseReferencesToContinuedLineString(input string) string {
	if len(input) < 1000 {
		return input
	}
	var builder strings.Builder
	refs := strings.Fields(input)
	lineLen := 0
	for _, ref := range refs {
		builder.WriteString(ref)
		lineLen += len(ref)
		if lineLen > 500 {
			builder.WriteString("\r\n ")
			lineLen = 1 // Account for the space added at the beginning of the new line
		}
	}
	return builder.String()
}

// firstHeaderLine returns the text of v before the first CR or LF, trimmed.
// GetHeaderFirst joins repeated fields with LF; only the first one may reach
// an outbound header line (NC-1).
func firstHeaderLine(v string) string {
	if i := strings.IndexAny(v, "\r\n"); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

// outboundDate selects the Date value sent for article: DateString when it is
// an RFC date, else DateSent, else the Date-Received header of HeadersJSON
// without mutating an article shared by concurrent peer senders. Used by ReconstructHeaders and
// RelayHeaders (a non-RFC stored Date is replaced by this value).
func outboundDate(article *models.Article) (string, error) {
	return selectOutboundDate(article, false)
}

// Only the archive repair command owns a private article to correct.
func selectOutboundDate(article *models.Article, repair bool) (string, error) {
	// Check if DateString is RFC Usenet compliant, use DateSent if not
	var dateHeader string
	if article.DateString != "" {
		// Check if DateString is RFC-compliant by trying to parse it
		if isRFCdate(article.DateString) {
			dateHeader = article.DateString
		} else {
			// DateString is not RFC compliant, try DateSent first
			if !article.DateSent.IsZero() && article.DateSent.Year() >= 1979 {
				dateHeader = article.DateSent.UTC().Format(time.RFC1123Z)
				if VERBOSE_HEADERS {
					log.Printf("Using DateSent '%s' instead of DateString '%s' for article %s", dateHeader, article.DateString, article.MessageID)
				}
			} else {
				// DateSent is zero or invalid (e.g., 1969 epoch), try Date-Received header as fallback
				dateReceivedStr := extractDateReceivedHeader(article.HeadersJSON)
				if dateReceivedStr != "" {
					parsedTime := parseDateReceivedHeader(dateReceivedStr)
					if !parsedTime.IsZero() && parsedTime.Year() >= 1979 {
						dateHeader = parsedTime.UTC().Format(time.RFC1123Z)
						if repair {
							article.DateSent, article.DateString = parsedTime, dateHeader
						}
						//if VERBOSE_HEADERS {
						log.Printf("Using Date-Received '%s' (parsed as '%s') instead of invalid DateString '%s' and invalid DateSent (year %d) for article %s", dateReceivedStr, dateHeader, article.DateString, article.DateSent.Year(), article.MessageID)
						//}
					} else {
						log.Printf("ERROR common.ReconstructHeaders: Non-compliant DateString '%s', invalid DateSent (year %d), and invalid Date-Received '%s' for article %s", article.DateString, article.DateSent.Year(), dateReceivedStr, article.MessageID)
						return "", fmt.Errorf("article has non-compliant DateString, invalid DateSent (year %d), and invalid Date-Received msgId='%s'", article.DateSent.Year(), article.MessageID)
					}
				} else {
					log.Printf("ERROR common.ReconstructHeaders: Non-compliant DateString '%s', invalid DateSent (year %d), and no Date-Received header for article %s", article.DateString, article.DateSent.Year(), article.MessageID)
					log.Printf("DEBUG article %s HeadersJSON: %s", article.MessageID, article.HeadersJSON)
					return "", fmt.Errorf("article has non-compliant DateString, invalid DateSent (year %d), and no Date-Received header msgId='%s'", article.DateSent.Year(), article.MessageID)
				}
			}
		}
	} else {
		// No DateString, try DateSent
		if !article.DateSent.IsZero() && article.DateSent.Year() >= 1979 {
			dateHeader = article.DateSent.UTC().Format(time.RFC1123)
		} else {
			// DateSent is also zero or invalid, try Date-Received header as fallback
			dateReceivedStr := extractDateReceivedHeader(article.HeadersJSON)
			if dateReceivedStr != "" {
				parsedTime := parseDateReceivedHeader(dateReceivedStr)
				if !parsedTime.IsZero() && parsedTime.Year() >= 1979 {
					dateHeader = parsedTime.UTC().Format(time.RFC1123Z)
					if repair {
						article.DateSent, article.DateString = parsedTime, dateHeader
					}
					if VERBOSE_HEADERS {
						log.Printf("Using Date-Received '%s' (parsed as '%s') when DateString is empty and DateSent is invalid (year %d) for article %s", dateReceivedStr, dateHeader, article.DateSent.Year(), article.MessageID)
					}
				} else {
					return "", fmt.Errorf("article missing Date header (DateString empty, DateSent invalid year %d, and invalid Date-Received '%s') msgId='%s'", article.DateSent.Year(), dateReceivedStr, article.MessageID)
				}
			} else {
				return "", fmt.Errorf("article missing Date header (DateString empty, DateSent invalid year %d, and no Date-Received header) msgId='%s'", article.DateSent.Year(), article.MessageID)
			}
		}
	}
	return dateHeader, nil
}

// ReconstructHeaders reconstructs the header lines from an article for transmission
func ReconstructHeaders(article *models.Article, withPath bool, nntphostname *string, newsgroup string) ([]string, error) {
	return reconstructHeaders(article, withPath, nntphostname, newsgroup, false, CopyXrefMode)
}

// ReconstructHeadersForRepair also updates the caller's private article
// when Date-Received supplies a recovered date for nntp-transfer.
func ReconstructHeadersForRepair(article *models.Article, withPath bool, nntphostname *string, newsgroup string) ([]string, error) {
	return reconstructHeaders(article, withPath, nntphostname, newsgroup, true, CopyXrefMode)
}

// keepXref (copy/xref mode) keeps the stored Xref lines of a relay (withPath).
func reconstructHeaders(article *models.Article, withPath bool, nntphostname *string, newsgroup string, repair, keepXref bool) ([]string, error) {
	var headers []string

	// Add basic headers that we know about
	if article.MessageID == "" {
		return nil, fmt.Errorf("article missing Message-ID")
	}
	if strings.HasSuffix(article.MessageID, "@msgid-missing>") {
		return nil, fmt.Errorf("article has placeholder Message-ID")
	}
	if !ValidMessageID(article.MessageID) {
		return nil, fmt.Errorf("article has invalid Message-ID %q", article.MessageID)
	}
	subject := firstHeaderLine(article.Subject)
	from := firstHeaderLine(article.FromHeader)
	if subject == "" {
		return nil, fmt.Errorf("article missing Subject")
	}
	if from == "" {
		return nil, fmt.Errorf("article missing From header")
	}

	dateHeader, err := selectOutboundDate(article, repair)
	if err != nil {
		return nil, err
	}
	headers = append(headers, "Date: "+dateHeader)
	headers = append(headers, "From: "+from)
	headers = append(headers, "Message-ID: "+article.MessageID)
	headers = append(headers, "Subject: "+subject)
	if article.References != "" {
		var refline string = "References:"
		refs := strings.Fields(article.References)
		for i, ref := range refs {
			if i > 0 {
				if len(refline)+1+len(ref) > MaxLineOctets {
					// line would exceed 998 octets, start a new line
					headers = append(headers, refline)
					refline = " " + ref // continuation line starts with space
				} else {
					refline += " " + ref
				}
			} else {
				refline += " " + ref
			}
		}
		// append remaining refline
		if strings.TrimSpace(refline) != "" {
			headers = append(headers, refline)
		}
	}
	// One Path (or X-Path) line, never folded, no ".TX" (decision 1): the stored
	// path with the local identity prepended once when it does not start with it.
	host := ""
	if nntphostname != nil {
		host = *nntphostname
	}
	if withPath {
		if article.Path != "" {
			headers = append(headers, "Path: "+EnsureLocalPathPrefix(article.Path, host))
		} else {
			headers = append(headers, "Path: "+fallbackPath(host))
		}
	} else {
		if article.Path != "" {
			headers = append(headers, "X-Path: "+EnsureLocalPathPrefix(article.Path, host))
		} else {
			headers = append(headers, "X-Path: "+fallbackPath(host))
		}
	}
	moreHeaders := strings.Split(article.HeadersJSON, "\n")
	ignoreLine := false
	isSpacedLine := false
	ignoredLines := 0
	headersMap := make(map[string]bool)
	badGroups := 0
	var validNewsgroups []string

	// An index loop (not range): the Newsgroups branch below merges its
	// continuation lines and advances i past them, so they are not emitted twice.
checkHeader:
	for i := 0; i < len(moreHeaders); i++ {
		headerLine := strings.TrimSuffix(moreHeaders[i], "\r")
		if len(headerLine) == 0 {
			log.Printf("Empty headerline=%d in msgId='%s' (continue)", i, article.MessageID)
			continue checkHeader
		}
		if strings.ContainsAny(headerLine, "\r\x00") {
			log.Printf("Invalid header (CR or NUL inside): line=%d in msgId='%s' (skip)", i, article.MessageID)
			ignoreLine = true
			ignoredLines++
			continue checkHeader
		}
		isSpacedLine = strings.HasPrefix(headerLine, " ") || strings.HasPrefix(headerLine, "\t")
		if isSpacedLine && ignoreLine {
			ignoredLines++
			continue checkHeader
		} else {
			ignoreLine = false
		}

		if !isSpacedLine {
			// copy/xref mode: a stored Xref field goes out as stored (name case and spacing
			// unchanged), its continuation lines too, before the checks and rewrites below
			if colon := strings.IndexByte(headerLine, ':'); keepXref && withPath && colon > 0 && strings.EqualFold(headerLine[:colon], "xref") {
				headers = append(headers, headerLine)
				continue checkHeader
			}
			if len(headerLine) < 4 { // "X: A"
				log.Printf("Short header: '%s' line=%d in msgId='%s' (continue)", headerLine, i, article.MessageID)
				ignoreLine = true
				ignoredLines++
				continue checkHeader
			}
			// check if first char is lowercase
			if unicode.IsLower(rune(headerLine[0])) {
				if VERBOSE_HEADERS {
					log.Printf("Lowercase header: '%s' line=%d in msgId='%s' (rewrite)", headerLine, i, article.MessageID)
				}
				headerLine = strings.ToUpper(string(headerLine[0])) + headerLine[1:]
			}

			// Check for proper header format: "name: value" (colon followed by space)
			colonIndex := strings.Index(headerLine, ":")
			if colonIndex == -1 {
				log.Printf("Invalid header (no colon): '%s' line=%d in msgId='%s' (skip)", headerLine, i, article.MessageID)
				ignoreLine = true
				ignoredLines++
				continue checkHeader
			}

			// Check if header follows RFC format "name: value" (colon-space)
			if colonIndex+1 >= len(headerLine) || headerLine[colonIndex+1] != ' ' {
				// Malformed header - missing space after colon, skip it
				log.Printf("Malformed header (no colon-space): '%s' line=%d in msgId='%s' (skip)", headerLine, i, article.MessageID)
				ignoreLine = true
				ignoredLines++
				continue checkHeader
			}

			header := strings.SplitN(headerLine, ":", 2)[0]
			// extracted header key. do some checks
			if header == "" || strings.Contains(header, " ") {
				log.Printf("Invalid header (empty or contains space): '%s' line=%d in msgId='%s' (skip)", headerLine, i, article.MessageID)
				ignoreLine = true
				ignoredLines++
				continue checkHeader
			}
			if IgnoreHeadersMap[strings.ToLower(header)] {
				ignoreLine = true
				continue checkHeader
			}
			if !withPath && PostOnlyIgnoreHeadersMap[strings.ToLower(header)] {
				ignoreLine = true
				ignoredLines++
				continue checkHeader
			}
			if IgnoreGoogleHeaders && strings.HasPrefix(strings.ToLower(header), "x-goo") {
				ignoreLine = true
				ignoredLines++
				continue checkHeader
			}
			if !strings.HasPrefix(header, "X-") {
				if headersMap[strings.ToLower(header)] {
					if RequiredHeadersMap[strings.ToLower(header)] {
						log.Printf("Duplicate header: '%s' line=%d in msgId='%s' (rewrite)", headerLine, i, article.MessageID)
						headerLine = "X-RW-" + headerLine
					}
				}
				headersMap[strings.ToLower(header)] = true
			}
			if strings.ToLower(header) == "newsgroups" {
				// Check if Newsgroups header contains at least one valid newsgroup name
				// check if next headerlines are continued lines
			getLines:
				for {
					if i+1 < len(moreHeaders) {
						next := strings.TrimSuffix(moreHeaders[i+1], "\r")
						if !strings.HasPrefix(next, " ") && !strings.HasPrefix(next, "\t") {
							break getLines
						}
						if strings.ContainsAny(next, "\r\x00") {
							break getLines // left to the loop, which drops it
						}
						headerLine += next
						i++
					} else {
						break getLines
					}
					if len(headerLine) > 1024 {
						log.Printf("Newsgroups header too long, exceeds total 1024 chars: '%s' line=%d in msgId='%s' (break)", headerLine, i, article.MessageID)
						break getLines
					}
				}

				// Extract only the newsgroups value (after "Newsgroups: ")
				parts := strings.SplitN(headerLine, ":", 2)
				if len(parts) != 2 {
					log.Printf("Invalid Newsgroups header format: '%s' line=%d in msgId='%s' (continue)", headerLine, i, article.MessageID)
					ignoreLine = true
					ignoredLines++
					continue checkHeader
				}
				newsgroupsValue := strings.TrimSpace(parts[1])
				newsgroupsValue = strings.ReplaceAll(newsgroupsValue, ":", " ")
				newsgroupsValue = strings.ReplaceAll(newsgroupsValue, ";", " ")
				newsgroupsValue = strings.TrimSpace(newsgroupsValue)
				if newsgroupsValue == "" {
					log.Printf("Invalid Empty Newsgroups header value: '%s' line=%d in msgId='%s' (skip)", headerLine, i, article.MessageID)
					return nil, ErrNoNewsgroups
				}
				newsgroups := SeparatorRegex.Split(newsgroupsValue, -1)
			checkGroups:
				for x, group := range newsgroups {
					/*
						if UseStrictGroupValidation && group != strings.ToLower(group) {
							log.Printf("Invalid newsgroup name not lowercase: '%s' in line=%d idx=%d in msgId='%s'", group, i, x, article.MessageID)
							badGroups++
							continue checkGroups
						}
					*/
					trimmedNG := strings.TrimSpace(group)
					if trimmedNG != strings.ToLower(group) {
						trimmedNG = strings.ToLower(group) // parse to lowercase
					}
					// Clean up unwanted characters (remove each character individually)
					for _, char := range unwantedChars {
						trimmedNG = strings.ReplaceAll(trimmedNG, string(char), "")
					}
					trimmedNG = MultipleDots.ReplaceAllString(trimmedNG, ".")
					trimmedNG = strings.TrimSpace(trimmedNG)
					trimmedNG = strings.TrimLeft(trimmedNG, ".")
					trimmedNG = strings.TrimLeft(trimmedNG, ",")
					trimmedNG = strings.TrimLeft(trimmedNG, ";")
					trimmedNG = strings.TrimRight(trimmedNG, ".")
					trimmedNG = strings.TrimRight(trimmedNG, ",")
					trimmedNG = strings.TrimRight(trimmedNG, ";")
					trimmedNG = strings.TrimSpace(trimmedNG)
					if trimmedNG == "" || strings.Contains(trimmedNG, " ") || !IsValidGroupName(trimmedNG) {
						if trimmedNG == "" {
							if VERBOSE_HEADERS {
								log.Printf("Invalid newsgroup name: '%s' empty after cleanup in line=%d idx=%d in msgId='%s'", group, i, x, article.MessageID)
							}
						} else {
							log.Printf("Invalid newsgroup name: '%s' in line=%d idx=%d in msgId='%s'", group, i, x, article.MessageID)
						}
						badGroups++
						continue checkGroups
					}
					if trimmedNG != group {
						badGroups++ // but passed after trimming
					}
					validNewsgroups = append(validNewsgroups, trimmedNG)
				} // end for checkGroups

				if len(validNewsgroups) == 0 && newsgroup == "" {
					log.Printf("Invalid Newsgroups header: '%s' line=%d in msgId='%s'", headerLine, i, article.MessageID)
					return nil, ErrNoNewsgroups
				}

				if badGroups > 0 {
					log.Printf("Invalid Newsgroups header: '%s' line=%d in msgId='%s' has %d invalid newsgroup names (valid=%d)", headerLine, i, article.MessageID, badGroups, len(validNewsgroups))
					ignoreLine = true
					ignoredLines++
					continue checkHeader
				}
			} // end if header Newsgroups
		} // end if !isSpacedLine

		headers = append(headers, headerLine)
	} // end for moreHeaders
	if VERBOSE_HEADERS && ignoredLines > 0 {
		log.Printf("Reconstructed %d header lines, ignored %d: msgId='%s'", len(headers), ignoredLines, article.MessageID)
	}
	fallbackNewsgroup := false
	if len(validNewsgroups) == 0 {
		if newsgroup == "" {
			log.Printf("No valid newsgroups found in article msgId='%s'", article.MessageID)
			return nil, ErrNoNewsgroups
		}
		// No Newsgroups header found, but we have a newsgroup parameter
		validNewsgroups = append(validNewsgroups, newsgroup)
		if badGroups == 0 {
			headers = append(headers, "X-pugleaf-debug: added missing newsgroups header")
		}
		fallbackNewsgroup = true
	}
	if badGroups > 0 || fallbackNewsgroup {
		if !fallbackNewsgroup {
			headers = append(headers, fmt.Sprintf("X-pugleaf-debug: badGroups=%d valid=%d", badGroups, len(validNewsgroups)))
		}
		// append newsgroups headers with line folding
		var currentLine string = "Newsgroups: "
		for i, group := range validNewsgroups {
			if i > 0 {
				if len(currentLine)+1+len(group) > 500 {
					// line would exceed 500 chars, start a new line
					headers = append(headers, currentLine)
					currentLine = " ," + group // continuation line starts with space and comma
				} else {
					currentLine += "," + group
				}
			} else {
				currentLine += group
			}
		}
		// append any remaining line (only if it has content beyond just whitespace)
		if strings.TrimSpace(currentLine) != "" {
			headers = append(headers, currentLine)
		}

		log.Printf("Reconstructed Newsgroups header with %d valid, removed %d. msgId='%s'", len(validNewsgroups), badGroups, article.MessageID)
		for i := range validNewsgroups {
			validNewsgroups[i] = "" // free memory
		}
		validNewsgroups = validNewsgroups[:0] // free memory
		validNewsgroups = nil
	}
	return headers, nil
}

func IsValidGroupName(name string) bool {
	if validGroupNameRegexchar.MatchString(name) {
		return true
	}

	if !UseStrictGroupValidation {

		if validGroupNameRegexLazy.MatchString(name) {
			return true
		}
		if validGroupNameRegexSingle.MatchString(name) {
			return true
		}
		// Allow both lowercase and mixed case group names
		if validGroupNameRegexCaps.MatchString(name) {
			return true
		}
		return false
	}
	if len(name) < 1 {
		log.Printf("IsValidGroupName: Group name '%s' is too short (%d characters)", name, len(name))
		return false
	}
	if len(name) > 255 {
		log.Printf("IsValidGroupName: Group name '%s' is too long (%d characters)", name, len(name))
		return false
	}
	name = strings.ToLower(name)
	// Special case for programming language groups ending with ++
	if strings.HasSuffix(name, "++") || strings.HasSuffix(name, "+") {
		// Allow C++, C+, etc. in programming contexts
		if validGroupNameRegexLazy.MatchString(strings.ReplaceAll(name, "+", "")) {
			return true
		}
	}
	if validGroupNameRegexStrict.MatchString(name) {
		return true
	}
	return false
}

func multiLineHeaderToMergedString(vals []string) string {
	if len(vals) == 0 {
		return ""
	}
	if len(vals) == 1 {
		return vals[0] // Fast path for single-line headers (most common case)
	}
	return strings.Join(vals, "\n") // Ultra fast for multi-line
}

// getHeaderFirst returns the first value for a header, or "" if not present
func GetHeaderFirst(headers map[string][]string, key string) string {
	if vals, ok := headers[key]; ok && len(vals) > 0 {
		// For headers that can be folded across multiple lines (like References),
		// we need to join with spaces instead of newlines to properly unfold them
		if strings.ToLower(key) == "references" || strings.ToLower(key) == "in-reply-to" {
			return multiLineHeaderToStringSpaced(vals)
		}
		return multiLineHeaderToMergedString(vals)
	}
	return ""
}

// multiLineHeaderToStringSpaced joins multi-line headers with spaces (for RFC-compliant header unfolding)
func multiLineHeaderToStringSpaced(vals []string) string {
	if len(vals) == 0 {
		return ""
	}
	if len(vals) == 1 {
		return vals[0] // Fast path for single-line headers
	}
	var sb strings.Builder
	for i, line := range vals {
		// Trim each line and add spaces between them
		line = strings.TrimSpace(line)
		if line == "" {
			continue // Skip empty lines
		}
		if i > 0 {
			sb.WriteString(" ")
		}
		sb.WriteString(line)
	}
	return sb.String()
}

func multiLineStringToSlice(input string) []string {
	// Replace newlines with spaces, trim leading/trailing spaces
	result := strings.Split(input, "\n")
	return result
}
