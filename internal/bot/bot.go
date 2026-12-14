// Package bot wires discordgo, command registration, and lifecycle management.
package bot

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/faizur/mybot/internal/ai"
	"github.com/faizur/mybot/internal/api"
	"github.com/faizur/mybot/internal/commands"
	"github.com/faizur/mybot/internal/config"
	"github.com/faizur/mybot/internal/linkdave"
	"github.com/faizur/mybot/internal/media"
	"github.com/faizur/mybot/internal/music"
	"github.com/faizur/mybot/internal/store"
	"github.com/faizur/mybot/internal/translate"
)

// Bot owns the Discord session and command registry for the process.
type Bot struct {
	cfg         config.Config
	logger      *slog.Logger
	session     *discordgo.Session
	registry    *commands.Registry
	linkdave    *linkdave.Client
	streamProxy *music.StreamProxy
	music       *music.Service
	store       *store.Store
	api         *api.Server
	media       *media.Guard
	translate   *translate.Service
	games       *commands.GameHub
	bump        *commands.BumpReminder
	confess     *commands.Confessions
}

// New creates a Bot from configuration and registers built-in commands.
func New(cfg config.Config, logger *slog.Logger) (*Bot, error) {
	session, err := discordgo.New("Bot " + cfg.DiscordToken)
	if err != nil {
		return nil, fmt.Errorf("creating discord session: %w", err)
	}

	// GuildMessages + MessageContent power media-only channels and "tl en" replies.
	// Message Content is privileged: it must stay enabled in the Developer Portal.
	session.Identify.Intents = discordgo.IntentsGuilds | discordgo.IntentsGuildVoiceStates |
		discordgo.IntentsGuildMessages | discordgo.IntentsMessageContent

	registry := commands.NewRegistry(logger)
	registry.Register(commands.PingCommand())
	registry.Register(commands.HelpCommand())

	b := &Bot{
		cfg:      cfg,
		logger:   logger,
		session:  session,
		registry: registry,
	}

	if cfg.MongoURI != "" {
		mongoCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		st, err := store.Connect(mongoCtx, cfg.MongoURI)
		cancel()
		if err != nil {
			logger.Warn("mongodb unavailable; live website sync disabled", "error", err)
		} else {
			b.store = st
			logger.Info("mongodb connected")
		}
	}

	if cfg.MusicEnabled() {
		ld, err := linkdave.NewClient(linkdave.Config{
			NodeURL:   cfg.LinkdaveURL,
			Password:  cfg.LinkdavePass,
			BotUserID: "0",
			Logger:    logger,
			UpdateVoice: func(guildID, channelID string, mute, deaf bool) error {
				return session.ChannelVoiceJoinManual(guildID, channelID, mute, deaf)
			},
		})
		if err != nil {
			return nil, fmt.Errorf("creating linkdave client: %w", err)
		}

		logger.Info("music enabled", "ytdlp", cfg.YTDLPPath, "ffmpeg", cfg.FFMPEGPath, "linkdave", cfg.LinkdaveURL)

		ytdlp := music.YTDLP{Binary: cfg.YTDLPPath, Proxy: cfg.YTDLPProxy}
		if cfg.YTDLPProxy != "" {
			logger.Info("yt-dlp proxy enabled", "proxy", cfg.YTDLPProxy)
		}
		if cfg.YTDLPCookiesFile != "" {
			writableCookies, err := music.PrepareCookiesFile(cfg.YTDLPCookiesFile)
			if err != nil {
				logger.Warn("yt-dlp cookies unavailable", "path", cfg.YTDLPCookiesFile, "error", err)
			} else if writableCookies != "" {
				ytdlp.CookiesFile = writableCookies
				logger.Info("yt-dlp cookies enabled", "path", cfg.YTDLPCookiesFile)
			}
		}

		proxy, err := music.NewStreamProxy(logger, ytdlp, cfg.FFMPEGPath)
		if err != nil {
			return nil, fmt.Errorf("creating stream proxy: %w", err)
		}
		b.streamProxy = proxy
		b.linkdave = ld
		b.music = music.NewService(logger, ld, music.NewResolver(ytdlp, proxy))
		if b.store != nil {
			b.music.SetStore(b.store)
		}
		aiClient := ai.New(cfg.GroqAPIKey, cfg.GroqModel)
		if aiClient != nil {
			logger.Info("groq AI enabled")
		}
		mem := ai.NewMemory()
		panel := commands.NewPlayerPanel(logger, b.music, aiClient)
		gameHub := commands.NewGameHub(ai.New(cfg.GroqAPIKey, cfg.GamesModel), b.music, commands.NewScoreBook(b.store))
		b.games = gameHub
		registry.SetComponentHandler(func(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
			if handled, err := gameHub.HandleComponent(ctx, s, i); handled {
				return err
			}
			return panel.HandleComponent(ctx, s, i)
		})
		for _, cmd := range commands.MusicCommands(b.music, panel) {
			registry.Register(cmd)
		}
		for _, cmd := range commands.PlaylistCommands(b.music, b.store) {
			registry.Register(cmd)
		}
		for _, cmd := range commands.AICommands(aiClient, b.music, panel, mem) {
			registry.Register(cmd)
		}
		for _, cmd := range commands.GameCommands(gameHub) {
			registry.Register(cmd)
		}
	} else {
		logger.Warn("music disabled: set LINKDAVE_URL and LINKDAVE_PASSWORD to enable voice commands")
		if aiClient := ai.New(cfg.GroqAPIKey, cfg.GroqModel); aiClient != nil {
			logger.Info("groq AI enabled")
			mem := ai.NewMemory()
			hub := commands.NewGameHub(ai.New(cfg.GroqAPIKey, cfg.GamesModel), nil, commands.NewScoreBook(b.store))
			registry.SetComponentHandler(func(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
				handled, err := hub.HandleComponent(ctx, s, i)
				if handled {
					return err
				}
				return nil
			})
			for _, cmd := range commands.AICommands(aiClient, nil, nil, mem) {
				registry.Register(cmd)
			}
			for _, cmd := range commands.GameCommands(hub) {
				registry.Register(cmd)
			}
		}
	}

	if b.store != nil {
		b.api = api.New(logger, b.store, cfg.APIAddr)
		b.bump = commands.NewBumpReminder(logger, b.store)
		for _, cmd := range commands.BumpCommands(b.bump) {
			registry.Register(cmd)
		}
		registry.PrependComponentHandler(func(_ context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) (bool, error) {
			return b.bump.HandleComponent(s, i)
		})

		b.confess = commands.NewConfessions(logger, b.store, ai.New(cfg.GroqAPIKey, cfg.GamesModel))
		for _, cmd := range commands.ConfessCommands(b.confess) {
			registry.Register(cmd)
		}
		registry.PrependComponentHandler(func(_ context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) (bool, error) {
			return b.confess.HandleComponent(s, i)
		})
	}

	b.media = media.NewGuard(logger, cfg.VoiceOnlyIDs, cfg.ImageOnlyIDs)
	if b.media != nil {
		logger.Info("media-only channels enabled", "voice", len(cfg.VoiceOnlyIDs), "image", len(cfg.ImageOnlyIDs))
	}
	b.translate = translate.New(logger, translate.Config{
		GroqAPIKey:   cfg.GroqAPIKey,
		GroqModel:    cfg.TranslateModel,
		GeminiAPIKey: cfg.GeminiAPIKey,
		GeminiModel:  cfg.GeminiModel,
	})
	if b.translate != nil {
		logger.Info("translation enabled", "providers", b.translate.ProviderNames())
		for _, cmd := range commands.TranslateCommands(b.translate) {
			registry.Register(cmd)
		}
	}

	session.AddHandler(b.onInteractionCreate)
	session.AddHandler(b.onMessageCreate)
	session.AddHandler(b.onVoiceStateUpdate)
	session.AddHandler(b.onVoiceServerUpdate)

	return b, nil
}

// Run connects to Discord, registers slash commands, and blocks until shutdown.
func (b *Bot) Run(ctx context.Context) error {
	if err := b.session.Open(); err != nil {
		return fmt.Errorf("opening discord session: %w", err)
	}

	if b.session.State.User == nil {
		_ = b.session.Close()
		return fmt.Errorf("discord session user is not ready")
	}

	if err := b.registerCommands(); err != nil {
		_ = b.session.Close()
		return fmt.Errorf("registering slash commands: %w", err)
	}

	if b.music != nil {
		b.music.SetSession(b.session)
	}

	if b.linkdave != nil {
		b.linkdave.SetBotUserID(b.session.State.User.ID)

		connectCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := b.linkdave.Connect(connectCtx)
		cancel()
		if err != nil {
			_ = b.session.Close()
			return fmt.Errorf("connecting to linkdave: %w", err)
		}
	}

	if b.bump != nil {
		go b.bump.Start(b.session)
	}
	if b.confess != nil {
		go b.confess.Start()
	}

	if b.api != nil {
		if err := b.api.Start(); err != nil {
			b.logger.Warn("public api failed to start", "error", err)
		}
	}

	b.logger.Info("bot is online", "user", b.session.State.User.Username)

	<-ctx.Done()

	b.logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if b.api != nil {
		_ = b.api.Shutdown(shutdownCtx)
	}
	if b.store != nil {
		_ = b.store.Close(shutdownCtx)
	}
	if b.linkdave != nil {
		b.linkdave.DisconnectAll(shutdownCtx)
		_ = b.linkdave.Close()
	}
	if b.streamProxy != nil {
		_ = b.streamProxy.Close()
	}

	if err := b.session.Close(); err != nil {
		return fmt.Errorf("closing discord session: %w", err)
	}

	return nil
}

// WaitForSignal returns a context cancelled on SIGINT or SIGTERM.
func WaitForSignal(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		select {
		case sig := <-sigCh:
			slog.Info("received signal", "signal", sig.String())
			cancel()
		case <-ctx.Done():
		}
		signal.Stop(sigCh)
	}()

	return ctx, cancel
}

func (b *Bot) onInteractionCreate(s *discordgo.Session, i *discordgo.InteractionCreate) {
	b.registry.HandleInteraction(context.Background(), s, i)
}

func (b *Bot) onMessageCreate(s *discordgo.Session, m *discordgo.MessageCreate) {
	if m == nil || m.Message == nil || m.Author == nil || m.GuildID == "" {
		return
	}
	b.bump.HandleMessage(s, m) // observes DISBOARD replies; never consumes the message
	if b.media.HandleMessage(s, m) {
		return
	}
	if b.games.HandleMessage(s, m) {
		return
	}
	commands.HandleTranslateReply(context.Background(), b.logger, b.translate, s, m)
}

func (b *Bot) onVoiceStateUpdate(s *discordgo.Session, vs *discordgo.VoiceStateUpdate) {
	if b.linkdave != nil {
		b.linkdave.HandleVoiceStateUpdate(vs)
	}
	if b.music != nil && vs != nil {
		b.music.ConsiderAutoLeave(s, vs.GuildID)
	}
}

func (b *Bot) onVoiceServerUpdate(_ *discordgo.Session, vs *discordgo.VoiceServerUpdate) {
	if b.linkdave == nil {
		return
	}
	b.linkdave.HandleVoiceServerUpdate(vs)
}

func (b *Bot) registerCommands() error {
	appID := b.session.State.User.ID
	defs := b.registry.All()

	if b.cfg.DiscordGuild != "" {
		for _, def := range defs {
			_, err := b.session.ApplicationCommandCreate(appID, b.cfg.DiscordGuild, def)
			if err != nil {
				return fmt.Errorf("creating guild command /%s: %w", def.Name, err)
			}
		}
		b.logger.Info("registered guild slash commands", "guild_id", b.cfg.DiscordGuild, "count", len(defs))
		return nil
	}

	for _, def := range defs {
		_, err := b.session.ApplicationCommandCreate(appID, "", def)
		if err != nil {
			return fmt.Errorf("creating global command /%s: %w", def.Name, err)
		}
	}
	b.logger.Info("registered global slash commands", "count", len(defs))
	return nil
}
