package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-while/go-cleanfeed-ng"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
)

const cleanfeedAdminURL = "/admin?tab=cleanfeed"
const cleanfeedSavePath = "/admin/cleanfeed"
const maxCleanfeedPrefixBytes = 32 * 1024
const maxCleanfeedLegacyBytes = 256 * 1024

func cleanfeedFormBodyLimit() int64 {
	// The browser can turn LF into CRLF before percent-encoding the form.
	return int64(6*(len(cleanfeed.ListNames())*cleanfeed.ListMaxBytes+5*maxCleanfeedPrefixBytes+maxCleanfeedLegacyBytes) + 4096)
}

// authorizeCleanfeedForm runs before the router reads a potentially large body.
func (s *WebServer) authorizeCleanfeedForm(c *Context) {
	if c.Request.Method == http.MethodPost && c.Request.URL.Path == cleanfeedSavePath && !s.requireAdminAuth(c) {
		c.Abort()
		return
	}
	c.Next()
}

const cleanfeedDraftKey = "cleanfeed-admin-draft"

type cleanfeedOption struct {
	Name, Label, Help string
	Checked           bool
}

type cleanfeedField struct {
	Name, Label, Help, Value string
}

type cleanfeedEditor struct {
	Revision, Error, LegacyWarning string
	Legacy, Profile, Notice        string
	Intakes, Rules                 []cleanfeedOption
	Limits, Groups                 []cleanfeedField
	Lists                          []cleanfeedField
}

var cleanfeedIntakes = [...]cleanfeedOption{
	{Name: config.CleanfeedNNTP, Label: "NNTP server", Help: "POST, IHAVE, and TAKETHIS, including incoming nntp-transfer. A server running with -pure-transit relays articles unfiltered."},
	{Name: config.CleanfeedWeb, Label: "Web posting"},
	{Name: config.CleanfeedImporter, Label: "mbox-importer"},
	{Name: config.CleanfeedFetcher, Label: "pugleaf-fetcher"},
}

var cleanfeedListHelp = map[string]string{
	"binary_groups":       "Group expressions that allow binaries. The original built-in expressions appear here on first load.",
	"bad_paths":           "Literal Path hops.",
	"bad_hosts":           "Literal posting hosts or injectors.",
	"bad_hosts_central":   "Additional literal hosts from a central list.",
	"bad_from":            "Expressions matched against From, and also Sender and Reply-To when site policy is set.",
	"bad_agents":          "Expressions matched against the posting program: User-Agent, X-Newsreader, X-Newsposter and X-Mailer, each on its own.",
	"bad_subject":         "Expressions matched against the Subject header.",
	"bad_body":            "Expressions matched within the first 64 KiB of text.",
	"bad_url":             "Expressions matched against URLs found in the body preview.",
	"bad_url_central":     "Additional URL expressions from a central list.",
	"trusted_paths":       "Expressions matched against the complete Path header.",
	"trusted_hosts":       "Expressions matched against the posting host.",
	"trusted_from":        "Expressions matched against the From header.",
	"trusted_message_ids": "Expressions matched against the Message-ID.",
}

func newCleanfeedEditor(settings database.CleanfeedSettings, formError string) *cleanfeedEditor {
	p := settings.Policy
	limits := p.Thresholds
	if limits == nil {
		limits = cleanfeed.DefaultConfig().Thresholds
	}
	editor := &cleanfeedEditor{
		Revision:      settings.Revision,
		LegacyWarning: settings.LegacyWarning,
		Error:         formError,
		Intakes:       append([]cleanfeedOption(nil), cleanfeedIntakes[:]...),
		Rules: []cleanfeedOption{
			{Name: "reject_binary", Label: "Reject misplaced binaries", Checked: p.RejectBinary},
			{Name: "reject_all_binary", Label: "Reject binaries even in binary groups", Checked: p.RejectAllBinary},
			{Name: "reject_html", Label: "Reject HTML outside allowed groups", Checked: p.RejectHTML},
			{Name: "audit_path", Label: "Audit malformed Path separators", Checked: !p.SkipPathAudit},
			{Name: "reject_repeats", Label: "Reject repeat matches", Help: "Exact bodies and strong posting identities. Shared injectors are always audit-only.", Checked: p.RejectRepeats},
			{Name: "trusted_bypass_content", Label: "Let trusted matches bypass content deny lists", Help: "Applies to From, Subject, body, and URL rules.", Checked: p.TrustedBypassContent},
		},
		Limits: []cleanfeedField{
			{Name: "max_followups", Label: "Maximum followup targets", Value: strconv.Itoa(p.MaxFollowups)},
			{Name: "raw_base64_lines", Label: "Raw Base64 line limit", Help: "Set to 0 to disable the raw Base64 heuristic. MIME, yEnc, and uuencode checks still follow the binary policy.", Value: strconv.Itoa(limits.RawBase64Lines)},
			{Name: "repeat_body_cutoff", Label: "Identical body cutoff", Help: "0–84. Matches start above this count.", Value: strconv.Itoa(limits.RepeatBody)},
			{Name: "repeat_poster_cutoff", Label: "Poster and destination cutoff", Help: "0–199. Matches start above this count.", Value: strconv.Itoa(limits.RepeatPoster)},
			{Name: "repeat_entries", Label: "Repeat history entries per table", Help: "0–65,536.", Value: strconv.Itoa(p.RepeatEntries)},
		},
		Groups: []cleanfeedField{
			{Name: "exclude_groups", Label: "Exclude from Cleanfeed", Value: strings.Join(p.ExcludeGroupPrefixes, "\n")},
			{Name: "binary_prefixes", Label: "Allow binaries", Value: strings.Join(p.BinaryGroupPrefixes, "\n")},
			{Name: "text_patterns", Label: "Never allow binaries", Help: "Expressions, not prefixes. They win over the two lists that allow binaries.", Value: strings.Join(p.TextGroupPatterns, "\n")},
			{Name: "html_prefixes", Label: "Allow top-level HTML", Value: strings.Join(p.HTMLGroupPrefixes, "\n")},
			{Name: "multipart_html_prefixes", Label: "Allow multipart HTML", Value: strings.Join(p.MultipartHTMLGroupPrefixes, "\n")},
		},
	}
	if p.Legacy != nil {
		raw, _ := json.MarshalIndent(p.Legacy, "", "  ")
		editor.Legacy = string(raw)
	}
	for i := range editor.Intakes {
		editor.Intakes[i].Checked = settings.Enabled[editor.Intakes[i].Name]
	}
	for _, name := range cleanfeed.ListNames() {
		editor.Lists = append(editor.Lists, cleanfeedField{Name: name, Help: cleanfeedListHelp[name], Value: settings.Lists[name]})
	}
	return editor
}

func (s *WebServer) loadCleanfeedEditor() *cleanfeedEditor {
	settings, err := s.DB.CleanfeedSettings()
	if err != nil {
		return &cleanfeedEditor{Error: fmt.Sprintf("Could not load Cleanfeed settings: %v", err)}
	}
	return newCleanfeedEditor(settings, "")
}

func (s *WebServer) adminSaveCleanfeed(c *Context) {
	if !s.requireAdminAuth(c) {
		return
	}
	if c.PostForm("action") == "load_profile" {
		s.adminLoadCleanfeedProfile(c)
		return
	}
	settings, err := parseCleanfeedForm(c)
	if settings.Revision == "" {
		current, readErr := s.DB.CleanfeedSettings()
		settings.LegacyWarning = current.LegacyWarning
		if err == nil {
			switch {
			case readErr != nil:
				err = readErr
			case settings.LegacyWarning != "" && c.PostForm("replace_unreadable") != "1":
				err = fmt.Errorf("confirm that the saved policy should replace the unreadable legacy lists")
			}
		}
	}
	if err == nil {
		err = s.DB.SaveCleanfeedSettings(settings)
	}
	if err != nil {
		editor := newCleanfeedEditor(settings, err.Error())
		editor.Legacy = c.PostForm("legacy_policy")
		for i := range editor.Limits {
			field := &editor.Limits[i]
			field.Value = c.PostForm(field.Name)
		}
		c.Set(cleanfeedDraftKey, editor)
		s.adminPage(c)
		return
	}
	s.getWebSession(c).SetSuccess("Cleanfeed settings saved. Running processes refresh about every 15 seconds.")
	c.Redirect(http.StatusSeeOther, cleanfeedAdminURL)
}

func parseCleanfeedForm(c *Context) (database.CleanfeedSettings, error) {
	settings := database.CleanfeedSettings{
		Revision: c.PostForm("revision"),
		Enabled:  make(map[string]bool),
		Lists:    make(map[string]string),
	}
	for _, option := range cleanfeedIntakes {
		settings.Enabled[option.Name] = c.PostForm(option.Name) == "1"
	}
	limits := &cleanfeed.Thresholds{}
	settings.Policy = cleanfeed.Config{
		RejectBinary:               c.PostForm("reject_binary") == "1",
		RejectAllBinary:            c.PostForm("reject_all_binary") == "1",
		RejectHTML:                 c.PostForm("reject_html") == "1",
		SkipPathAudit:              c.PostForm("audit_path") != "1",
		RejectRepeats:              c.PostForm("reject_repeats") == "1",
		TrustedBypassContent:       c.PostForm("trusted_bypass_content") == "1",
		ExcludeGroupPrefixes:       strings.Fields(c.PostForm("exclude_groups")),
		BinaryGroupPrefixes:        strings.Fields(c.PostForm("binary_prefixes")),
		TextGroupPatterns:          strings.Fields(c.PostForm("text_patterns")),
		HTMLGroupPrefixes:          strings.Fields(c.PostForm("html_prefixes")),
		MultipartHTMLGroupPrefixes: strings.Fields(c.PostForm("multipart_html_prefixes")),
		Thresholds:                 limits,
	}
	var invalid error
	if raw := strings.TrimSpace(strings.ReplaceAll(c.PostForm("legacy_policy"), "\r\n", "\n")); raw != "" {
		var legacy *cleanfeed.LegacyPolicy
		if len(raw) > maxCleanfeedLegacyBytes {
			invalid = fmt.Errorf("site policy exceeds %d bytes", maxCleanfeedLegacyBytes)
		} else if err := decodeCleanfeedJSON(raw, &legacy); err != nil {
			invalid = fmt.Errorf("site policy: %w", err)
		} else {
			settings.Policy.Legacy = legacy
		}
	}
	if c.formErr != nil {
		invalid = fmt.Errorf("invalid Cleanfeed form: %w", c.formErr)
	}
	for _, name := range [...]string{"revision", "exclude_groups", "binary_prefixes", "text_patterns", "html_prefixes", "multipart_html_prefixes"} {
		value, present := c.GetPostForm(name)
		if !present && invalid == nil {
			invalid = fmt.Errorf("missing Cleanfeed field %q", name)
		}
		if len(strings.ReplaceAll(value, "\r\n", "\n")) > maxCleanfeedPrefixBytes && invalid == nil {
			invalid = fmt.Errorf("Cleanfeed field %q exceeds %d bytes", name, maxCleanfeedPrefixBytes)
		}
	}
	for _, name := range cleanfeed.ListNames() {
		value, present := c.GetPostForm(name)
		if !present && invalid == nil {
			invalid = fmt.Errorf("missing Cleanfeed list %q", name)
		}
		settings.Lists[name] = strings.ReplaceAll(value, "\r\n", "\n")
	}
	for _, field := range []struct {
		name, label string
		dest        *int
		max         int // 0 means no upper bound
	}{
		{"max_followups", "Maximum followup targets", &settings.Policy.MaxFollowups, 0},
		{"raw_base64_lines", "Raw Base64 line limit", &limits.RawBase64Lines, 0},
		{"repeat_body_cutoff", "Identical body cutoff", &limits.RepeatBody, cleanfeed.MaxBodyRepeatCutoff},
		{"repeat_poster_cutoff", "Poster and destination cutoff", &limits.RepeatPoster, cleanfeed.MaxPosterRepeatCutoff},
		{"repeat_entries", "Repeat history entries per table", &settings.Policy.RepeatEntries, cleanfeed.MaxRepeatEntries},
	} {
		n, err := strconv.Atoi(strings.TrimSpace(c.PostForm(field.name)))
		if err != nil || n < 0 || field.max != 0 && n > field.max {
			if invalid == nil {
				if field.max == 0 {
					invalid = fmt.Errorf("%s must be a nonnegative integer", field.label)
				} else {
					invalid = fmt.Errorf("%s must be between 0 and %d", field.label, field.max)
				}
			}
			continue
		}
		*field.dest = n
	}
	return settings, invalid
}

func decodeCleanfeedJSON(raw string, dest any) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return fmt.Errorf("expected a single JSON object")
	}
	return nil
}

func (s *WebServer) adminLoadCleanfeedProfile(c *Context) {
	raw := c.PostForm("profile")
	settings, err := s.DB.CleanfeedSettings()
	editor := newCleanfeedEditor(settings, "")
	if err == nil && c.formErr != nil {
		err = fmt.Errorf("invalid Cleanfeed form: %w", c.formErr)
	}
	if err == nil {
		var profile struct {
			Policy *cleanfeed.Config
			Lists  map[string]string
		}
		err = decodeCleanfeedJSON(raw, &profile)
		if err == nil {
			err = applyCleanfeedProfile(&settings, profile.Policy, profile.Lists)
		}
		if err == nil {
			editor = newCleanfeedEditor(settings, "")
			editor.Notice = "Profile loaded into the form. Review it and save to apply."
		}
	}
	if err != nil {
		editor.Error = fmt.Sprintf("Could not load Cleanfeed profile: %v", err)
		editor.Profile = raw
	}
	c.Set(cleanfeedDraftKey, editor)
	s.adminPage(c)
}

func applyCleanfeedProfile(settings *database.CleanfeedSettings, policy *cleanfeed.Config, lists map[string]string) error {
	if policy == nil {
		return fmt.Errorf("profile is missing Policy")
	}
	if len(policy.BinaryGroupPatterns)+len(policy.BadPaths)+len(policy.BadHosts)+
		len(policy.BadFrom)+len(policy.BadAgents)+len(policy.BadSubject)+len(policy.BadBody)+len(policy.BadURL)+
		len(policy.TrustedPath)+len(policy.TrustedHost)+len(policy.TrustedFrom)+len(policy.TrustedMessageID) != 0 {
		return fmt.Errorf("put rule entries in Lists so they can be edited in the form")
	}
	if policy.Legacy != nil {
		raw, err := json.MarshalIndent(policy.Legacy, "", "  ")
		if err != nil {
			return err
		}
		if len(raw) > maxCleanfeedLegacyBytes {
			return fmt.Errorf("site policy exceeds %d bytes", maxCleanfeedLegacyBytes)
		}
	}
	for _, prefixes := range [][]string{policy.ExcludeGroupPrefixes, policy.BinaryGroupPrefixes,
		policy.HTMLGroupPrefixes, policy.MultipartHTMLGroupPrefixes} {
		if len(strings.Join(prefixes, "\n")) > maxCleanfeedPrefixBytes {
			return fmt.Errorf("group prefixes exceed %d bytes", maxCleanfeedPrefixBytes)
		}
		for _, prefix := range prefixes {
			fields := strings.Fields(prefix)
			if len(fields) != 1 || fields[0] != prefix {
				return fmt.Errorf("group prefixes must be nonempty and contain no whitespace")
			}
		}
	}
	allowed := make(map[string]bool)
	for _, name := range cleanfeed.ListNames() {
		allowed[name] = true
	}
	for name := range lists {
		if !allowed[name] {
			return fmt.Errorf("unknown Cleanfeed list %q", name)
		}
	}
	next := *settings
	next.Policy, next.Lists = *policy, lists
	if err := next.Validate(); err != nil {
		return err
	}
	*settings = next
	return nil
}
