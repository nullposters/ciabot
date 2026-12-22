package bot

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"

	"github.com/nullposters/ciabot/impl/go/internal/embed"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// maxDomainInput is the longest site or host option a mod can type. Longer than a domain, so a
// pasted link still fits; embed.ParseSite and embed.ParseHost do the real check.
const maxDomainInput = 300

// domainError turns a site or host parse error into a userError, as a sentence.
func domainError(err error) error {
	msg := err.Error()
	r, size := utf8.DecodeRuneInString(msg)
	return userErrorf("%s.", escapeMarkdown(string(unicode.ToUpper(r))+msg[size:]))
}

// fixerText is a rule's host, what happens to the query and whether videos are uploaded, like
// "`kkinstagram.com` (fakes the query, uploads videos)".
func fixerText(f store.EmbedFix) string {
	what := "fakes"
	if f.KeepQuery {
		what = "keeps"
	}
	upload := ""
	if f.Upload {
		upload = ", uploads videos"
	}
	return fmt.Sprintf("`%s` (%s the query%s)", f.Host, what, upload)
}

// embedFixText is a rule as one line, like "`instagram.com` → `kkinstagram.com` (fakes the query)".
func embedFixText(f store.EmbedFix) string { return fmt.Sprintf("`%s` → %s", f.Site, fixerText(f)) }

// embedFixChange says what changed in a site's rule, naming the query and uploads only if one of
// them changed.
func embedFixChange(old, new store.EmbedFix) string {
	if old.KeepQuery == new.KeepQuery && old.Upload == new.Upload {
		if old.Host == new.Host {
			return "no change"
		}
		return fmt.Sprintf("`%s` → `%s`", old.Host, new.Host)
	}
	return fixerText(old) + " → " + fixerText(new)
}

// embedsOffNote reminds the mod that embed fixes are switched off altogether.
func embedsOffNote(s store.Settings) string {
	if s.EmbedsEnabled {
		return ""
	}
	return "\nNote: embed fixes are switched off (`" + adminCmd + " set embeds:True` turns them on)."
}

// addEmbedFix adds a rule for site, or replaces the site's rule (spec section 6.1). upload nil
// keeps the site's current upload setting, or off for a new site.
func addEmbedFix(site, host string, keepQuery bool, upload *bool) settingsChange {
	return func(s *store.Settings) (string, error) {
		site, err := embed.ParseSite(site)
		if err != nil {
			return "", domainError(err)
		}
		host, err := embed.ParseHost(host, site)
		if err != nil {
			return "", domainError(err)
		}
		rule := store.EmbedFix{Site: site, Host: host, KeepQuery: keepQuery}
		if upload != nil {
			rule.Upload = *upload
		}
		if i := slices.IndexFunc(s.EmbedFixes, func(f store.EmbedFix) bool { return f.Site == site }); i >= 0 {
			old := s.EmbedFixes[i]
			if upload == nil {
				rule.Upload = old.Upload
			}
			s.EmbedFixes[i] = rule
			return fmt.Sprintf("Embed fix for `%s`: %s.", site, embedFixChange(old, rule)) + embedsOffNote(*s), nil
		}
		s.EmbedFixes = append(s.EmbedFixes, rule)
		return fmt.Sprintf("Added the embed fix %s. %s", embedFixText(rule), pluralCount(len(s.EmbedFixes), "embed-fix site")) + embedsOffNote(*s), nil
	}
}

// removeEmbedFix removes the site's rule; a site without one is refused.
func removeEmbedFix(site string) settingsChange {
	return func(s *store.Settings) (string, error) {
		site, err := embed.ParseSite(site)
		if err != nil {
			return "", domainError(err)
		}
		i := slices.IndexFunc(s.EmbedFixes, func(f store.EmbedFix) bool { return f.Site == site })
		if i < 0 {
			return "", userErrorf("`%s` has no embed fix. `"+adminCmd+" embeds list` shows them.", site)
		}
		s.EmbedFixes = slices.Delete(s.EmbedFixes, i, i+1)
		return fmt.Sprintf("Links to `%s` aren't fixed anymore. %s", site, pluralCount(len(s.EmbedFixes), "embed-fix site")), nil
	}
}

func embedFixesList(s store.Settings) discord.MessageCreate {
	items := make([]string, len(s.EmbedFixes))
	plain := make([]string, len(s.EmbedFixes))
	for i, f := range s.EmbedFixes {
		items[i] = embedFixText(f)
		plain[i] = strings.ReplaceAll(items[i], "`", "")
	}
	title := pluralCount(len(s.EmbedFixes), "embed-fix site")
	if !s.EmbedsEnabled {
		title += " (switched off)"
	}
	return listMessage(title, items, plain, "No embed fixes. Add one with `"+adminCmd+" embeds add`.", "embed-fixes.txt")
}

// embedSiteAutocomplete suggests the server's embed-fix sites that contain what was typed so far.
func embedSiteAutocomplete(st *store.Store, log *slog.Logger) handler.AutocompleteHandler {
	return func(e *handler.AutocompleteEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return e.AutocompleteResult(nil)
		}
		s, err := st.Settings(e.Ctx, *guildID)
		if err != nil {
			log.Error("embed site autocomplete", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			return e.AutocompleteResult(nil)
		}
		return e.AutocompleteResult(embedSiteChoices(s.EmbedFixes, e.Data.String("site")))
	}
}

// embedSiteChoices are the autocomplete choices for typed: sites containing it, in rule order,
// at most maxAutocompleteChoices.
func embedSiteChoices(fixes []store.EmbedFix, typed string) []discord.AutocompleteChoice {
	typed = strings.ToLower(strings.TrimSpace(typed))
	choices := []discord.AutocompleteChoice{}
	for _, f := range fixes {
		if len(choices) == maxAutocompleteChoices {
			break
		}
		if strings.Contains(f.Site, typed) {
			choices = append(choices, discord.AutocompleteChoiceString{Name: f.Site, Value: f.Site})
		}
	}
	return choices
}
