package commands

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/faizur/mybot/internal/translate"
)

const (
	colorTranslate      = 0x67E8F9
	translateTimeout    = 25 * time.Second
	translateNoticeTTL  = 6 * time.Second
	translateMenuName   = "Translate to English"
	maxEmbedDescription = 4000
	maxReplyText        = 1900 // Discord messages max out at 2000 characters
)

// TranslateCommands returns /tl and the right-click "Translate to English" app command.
func TranslateCommands(svc *translate.Service) []Command {
	if svc == nil {
		return nil
	}
	return []Command{
		{
			Definition: &discordgo.ApplicationCommand{
				Name:        "tl",
				Description: "Translate text (only you see the result).",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:        discordgo.ApplicationCommandOptionString,
						Name:        "text",
						Description: "What to translate",
						Required:    true,
						MaxLength:   1500,
					},
					{
						Type:         discordgo.ApplicationCommandOptionString,
						Name:         "lang",
						Description:  "Target language (default English) — e.g. hindi, korean, ja",
						Required:     false,
						Autocomplete: true,
					},
				},
			},
			Handler:      slashTranslateHandler(svc),
			Autocomplete: langAutocomplete,
		},
		{
			Definition: &discordgo.ApplicationCommand{
				Name: translateMenuName,
				Type: discordgo.MessageApplicationCommand,
			},
			Handler: menuTranslateHandler(svc),
		},
	}
}

func slashTranslateHandler(svc *translate.Service) Handler {
	return func(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
		text := strings.TrimSpace(optionString(i, "text"))
		target := translate.English
		if raw := strings.TrimSpace(optionString(i, "lang")); raw != "" {
			l, ok := translate.Lookup(raw)
			if !ok {
				return respondEphemeral(s, i, fmt.Sprintf("I don't know the language `%s` yet. Try e.g. `en`, `hindi`, `korean`, `ja`.", truncateRunes(raw, 40)))
			}
			target = l
		}
		return translateInteraction(ctx, s, i, svc, text, target)
	}
}

func menuTranslateHandler(svc *translate.Service) Handler {
	return func(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
		data := i.ApplicationCommandData()
		var text string
		if data.Resolved != nil {
			if msg, ok := data.Resolved.Messages[data.TargetID]; ok && msg != nil {
				text = msg.Content
			}
		}
		return translateInteraction(ctx, s, i, svc, text, translate.English)
	}
}

// translateInteraction answers privately (ephemeral), so right-click and /tl never clutter chat.
func translateInteraction(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, svc *translate.Service, text string, target translate.Language) error {
	if strings.TrimSpace(text) == "" {
		return respondEphemeral(s, i, "That message has no text to translate.")
	}
	if err := deferEphemeral(s, i); err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, translateTimeout)
	defer cancel()

	res, err := svc.Translate(tctx, requesterID(i), text, target)
	if err != nil {
		return editDeferredEphemeral(s, i, translateErrorText(err))
	}
	return editDeferredEmbed(s, i, translationEmbed(res, target))
}

func langAutocomplete(_ context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
	var typed string
	for _, opt := range i.ApplicationCommandData().Options {
		if opt.Focused {
			typed = opt.StringValue()
		}
	}
	langs := translate.Search(typed, 25)
	choices := make([]*discordgo.ApplicationCommandOptionChoice, 0, len(langs))
	for _, l := range langs {
		choices = append(choices, &discordgo.ApplicationCommandOptionChoice{
			Name:  fmt.Sprintf("%s (%s)", l.Name, l.Code),
			Value: l.Code,
		})
	}
	return respondAutocomplete(s, i, choices)
}

// HandleTranslateReply handles "tl en" style replies in chat. It returns true
// when the message was a translate trigger (handled or rejected).
func HandleTranslateReply(ctx context.Context, logger *slog.Logger, svc *translate.Service, s *discordgo.Session, m *discordgo.MessageCreate) bool {
	if svc == nil || m.Author == nil || m.Author.Bot || m.MessageReference == nil {
		return false
	}
	target, ok := translate.ParseTrigger(m.Content)
	if !ok {
		return false
	}

	original := m.ReferencedMessage
	if original == nil && m.MessageReference.MessageID != "" {
		fetched, err := s.ChannelMessage(m.ChannelID, m.MessageReference.MessageID)
		if err != nil {
			logger.Warn("translate: could not load replied-to message", "error", err)
			return true
		}
		original = fetched
	}
	if original == nil {
		return true
	}
	if strings.TrimSpace(original.Content) == "" {
		sendTemporary(s, m.ChannelID, fmt.Sprintf("<@%s> that message has no text to translate.", m.Author.ID), m.Author.ID)
		return true
	}

	_ = s.ChannelTyping(m.ChannelID)
	tctx, cancel := context.WithTimeout(ctx, translateTimeout)
	defer cancel()

	res, err := svc.Translate(tctx, m.Author.ID, original.Content, target)
	if err != nil {
		sendTemporary(s, m.ChannelID, fmt.Sprintf("<@%s> %s", m.Author.ID, translateErrorText(err)), m.Author.ID)
		return true
	}

	_, err = s.ChannelMessageSendComplex(m.ChannelID, &discordgo.MessageSend{
		Content: TranslationText(res, target),
		Reference: &discordgo.MessageReference{
			MessageID: original.ID,
			ChannelID: m.ChannelID,
			GuildID:   m.GuildID,
		},
		// Reply without pinging anyone.
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	if err != nil {
		logger.Warn("translate: could not send translation", "error", err)
		return true
	}
	// Remove the "tl en" message to keep chat clean (needs Manage Messages; skipped if missing).
	_ = s.ChannelMessageDelete(m.ChannelID, m.ID)
	return true
}

// TranslationText is the public reply: the translation as a normal message,
// with a small grey "-#" line naming the languages.
func TranslationText(res translate.Result, target translate.Language) string {
	return truncateRunes(res.Text, maxReplyText) + "\n-# 🌐 " + languagePair(res, target)
}

// translationEmbed is used for private (ephemeral) results from /tl and right-click.
func translationEmbed(res translate.Result, target translate.Language) *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{
		Color:       colorTranslate,
		Author:      &discordgo.MessageEmbedAuthor{Name: "🌐 " + languagePair(res, target)},
		Description: truncateRunes(res.Text, maxEmbedDescription),
	}
}

func languagePair(res translate.Result, target translate.Language) string {
	source := res.Source
	if source == "" {
		source = "Auto"
	}
	return source + " → " + shortLangName(target)
}

func shortLangName(l translate.Language) string {
	if i := strings.Index(l.Name, " ("); i > 0 {
		return l.Name[:i]
	}
	return l.Name
}

func translateErrorText(err error) string {
	var cd translate.ErrCooldown
	switch {
	case errors.As(err, &cd):
		return fmt.Sprintf("easy — try again in %s.", cd.Wait)
	case errors.Is(err, translate.ErrBusy):
		return "translation is busy right now, try again in a minute."
	default:
		return "couldn't translate that one."
	}
}

func sendTemporary(s *discordgo.Session, channelID, content, mentionUserID string) {
	msg, err := s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Content:         content,
		AllowedMentions: &discordgo.MessageAllowedMentions{Users: []string{mentionUserID}},
	})
	if err != nil {
		return
	}
	time.AfterFunc(translateNoticeTTL, func() {
		_ = s.ChannelMessageDelete(msg.ChannelID, msg.ID)
	})
}
