/*
MIT License

# Copyright (c) 2021 Chris Collins

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/
package cmd

import (
	"context"
	"dwarfbot/pkg/dwarfbot"
	"dwarfbot/pkg/metrics"
	"dwarfbot/pkg/mqtt"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// Default Twitch values
var (
	twitchChatServer string = "irc.chat.twitch.tv"
	twitchChatPort   string = "6667"
)

var cfgFile string

// rootCmd represents the base command when called without any subcommands
var rootCmd = &cobra.Command{
	Use:   "dwarfbot",
	Short: "A bot to assist with https://twitch.tv/hammerdwarf and Co.",
	Long: `Dwarfbot is a bot to assist with the Twitch channel for
	https://twitch.tv/hammerdwarf and related media, social and not.
	Supports both Twitch IRC and Discord channels.`,

	Run: func(cmd *cobra.Command, args []string) {
		name := viper.GetString("name")
		verbose := viper.GetBool("verbose")
		metricsPort := viper.GetString("metrics_port")

		// Twitch config
		twitchToken := viper.GetString("twitch_token")
		twitchChannels := getStringSlice("twitch_channels")
		server := viper.GetString("twitch_server")
		port := viper.GetString("twitch_port")

		// Discord config
		discordToken := viper.GetString("discord_token")
		discordChannels := getStringSlice("discord_channels")
		discordAdminRole := viper.GetString("discord_admin_role")

		twitchEnabled := twitchToken != "" && len(twitchChannels) > 0
		discordEnabled := discordToken != "" && len(discordChannels) > 0

		if !twitchEnabled && !discordEnabled {
			log.Fatal("At least one platform must be configured. Twitch: provide --twitch-token and --twitch-channels (or DWARFBOT_TWITCH_TOKEN and DWARFBOT_TWITCH_CHANNELS). Discord: provide --discord-token and --discord-channels (or DWARFBOT_DISCORD_TOKEN and DWARFBOT_DISCORD_CHANNELS).")
		}

		// Startup message config
		discordStartupChannels := getStringSlice("discord_startup_channels")
		if len(discordStartupChannels) == 0 {
			discordStartupChannels = discordChannels
		}

		// MQTT config
		mqttDiscordChannels := getStringSlice("mqtt_discord_channels")
		if len(mqttDiscordChannels) == 0 {
			mqttDiscordChannels = discordChannels
		}
		mqttConfig := mqtt.Config{
			Enabled:          viper.GetBool("mqtt_enabled"),
			Broker:           viper.GetString("mqtt_broker"),
			Username:         viper.GetString("mqtt_username"),
			Password:         viper.GetString("mqtt_password"),
			ClientID:         viper.GetString("mqtt_client_id"),
			Topics:           getStringSlice("mqtt_topics"),
			DiscordChannels:  mqttDiscordChannels,
			FlushSeconds:     viper.GetInt("mqtt_flush_seconds"),
			MaxBuffer:        viper.GetInt("mqtt_max_buffer"),
			MaxPayloadBytes:  viper.GetInt("mqtt_max_payload_bytes"),
			MaxPostsPerFlush: viper.GetInt("mqtt_max_posts_per_flush"),
		}

		if err := mqtt.ValidateConfig(mqttConfig, discordEnabled); err != nil {
			log.Fatalf("MQTT configuration error: %v", err)
		}

		if mqttConfig.Enabled && len(mqttConfig.Topics) == 0 {
			log.Println("WARNING: mqtt_enabled=true but mqtt_topics is empty; bridge will connect but forward nothing")
		}

		// Initialize metrics
		version := "dev"
		if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
			version = info.Main.Version
		}
		m := metrics.New()
		m.Init(version, time.Now())
		m.SetConfigMetrics([]metrics.SourceConfig{
			{Name: "twitch", Token: twitchToken, Channels: twitchChannels},
			{Name: "discord", Token: discordToken, Channels: discordChannels},
		})
		recorder := metrics.NewRecorder(m)

		// Start metrics HTTP server
		metricsSrv := metrics.NewServer(":"+metricsPort, m.Registry)
		go func() {
			log.Printf("Metrics server listening on :%s", metricsPort)
			if err := metricsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Printf("Metrics server error: %v", err)
			}
		}()

		// Start Discord bot if configured (non-fatal on failure)
		var discordBot *dwarfbot.DiscordBot
		discordRunning := false
		if discordEnabled {
			discordBot = &dwarfbot.DiscordBot{
				Token:      discordToken,
				ChannelIDs: discordChannels,
				AdminRole:  discordAdminRole,
				Name:       name,
				Metrics:    recorder,
			}

			if err := discordBot.Start(); err != nil {
				log.Printf("WARNING: Failed to start Discord bot: %v", err)
				discordBot = nil
			} else {
				discordRunning = true
				defer func() {
					if err := discordBot.Stop(); err != nil {
						log.Printf("Failed to stop Discord bot: %v", err)
					}
				}()
				log.Println("Discord bot is running")
				discordBot.SendStartupMessage(discordStartupChannels)
			}
		}

		// Start MQTT bridge after Discord (it depends on the Discord poster callback)
		var mqttBridge *mqtt.Bridge
		if mqttConfig.Enabled && discordRunning {
			mqttMetrics := mqtt.NewBridgeMetrics(m.Registry)
			postFunc := func(channelID, msg string) error {
				return discordBot.SendMessage(channelID, msg)
			}
			mqttBridge = mqtt.NewBridge(mqttConfig, postFunc, mqttMetrics)

			// Register the admin command handler
			dwarfbot.RegisterMQTTHandler(func(channelName string, platform dwarfbot.ChatPlatform, arguments []string) {
				if len(arguments) == 0 {
					_ = platform.SendMessage(channelName, "Usage: mqtt on|off|status")
					return
				}
				switch strings.ToLower(arguments[0]) {
				case "on":
					mqttBridge.Enable()
					_ = platform.SendMessage(channelName, "MQTT bridge enabled")
				case "off":
					mqttBridge.Disable()
					_ = platform.SendMessage(channelName, "MQTT bridge disabled")
				case "status":
					status := mqttBridge.Status()
					enabledStr := "disabled"
					if status.Enabled {
						enabledStr = "enabled"
					}
					connStr := "disconnected"
					if status.Connected {
						connStr = "connected"
					}
					msg := fmt.Sprintf("MQTT bridge: %s, %s, buffer: %d, topics: %s",
						enabledStr, connStr, status.BufferDepth, strings.Join(status.Topics, ", "))
					_ = platform.SendMessage(channelName, msg)
				default:
					_ = platform.SendMessage(channelName, "Usage: mqtt on|off|status")
				}
			})

			if err := mqttBridge.Start(); err != nil {
				log.Printf("WARNING: Failed to start MQTT bridge: %v", err)
			} else {
				log.Println("MQTT bridge is running")
			}
		} else if mqttConfig.Enabled && !discordRunning {
			log.Println("WARNING: MQTT bridge enabled but Discord is not running; bridge not started")
		}

		// Handle graceful shutdown via signal
		sc := make(chan os.Signal, 1)
		signal.Notify(sc, syscall.SIGINT, syscall.SIGTERM)

		// Start Twitch bot if configured (non-fatal on failure)
		twitchErrCh := make(chan error, 1)
		var twitchBot *dwarfbot.DwarfBot
		if twitchEnabled {
			twitchBot = &dwarfbot.DwarfBot{
				Credentials: &dwarfbot.OAuthCreds{
					Name:  name,
					Token: twitchToken,
				},
				Verbose:  verbose,
				Server:   server,
				Port:     port,
				Channels: twitchChannels,
				Name:     name,
				Metrics:  recorder,
			}

			go func() {
				twitchErrCh <- twitchBot.Start()
			}()
		}

		// Verify at least one platform started
		if !discordRunning && !twitchEnabled {
			log.Fatal("No platforms started successfully")
		}

		// Wait for signal or Twitch failure
		select {
		case <-sc:
			log.Println("Shutting down...")
			if mqttBridge != nil {
				mqttBridge.Stop()
			}
			if twitchBot != nil {
				twitchBot.Stop()
				select {
				case <-twitchErrCh:
				case <-time.After(5 * time.Second):
					log.Println("Twitch bot did not stop within timeout")
				}
			}
		case err := <-twitchErrCh:
			if err != nil {
				log.Printf("Twitch bot exited with error: %v", err)
				if !discordRunning {
					log.Fatal("All platforms have failed, exiting")
				}
				log.Println("Continuing with Discord only")
				<-sc
				log.Println("Shutting down...")
				if mqttBridge != nil {
					mqttBridge.Stop()
				}
			}
		}

		// Gracefully shut down metrics server
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := metricsSrv.Shutdown(ctx); err != nil {
			log.Printf("Metrics server shutdown error: %v", err)
		}
	},
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
func Execute() {
	cobra.CheckErr(rootCmd.Execute())
}

func init() {
	cobra.OnInitialize(initConfig)

	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default is $HOME/.dwarfbot.yaml)")

	// Twitch configuration
	rootCmd.PersistentFlags().String("twitch-token", "", "Twitch OAuth token")
	cobra.CheckErr(viper.BindPFlag("twitch_token", rootCmd.PersistentFlags().Lookup("twitch-token")))

	rootCmd.PersistentFlags().String("twitch-server", twitchChatServer, fmt.Sprintf("Twitch IRC server (default: %s)", twitchChatServer))
	cobra.CheckErr(viper.BindPFlag("twitch_server", rootCmd.PersistentFlags().Lookup("twitch-server")))

	rootCmd.PersistentFlags().String("twitch-port", twitchChatPort, fmt.Sprintf("Twitch IRC port (default: %s)", twitchChatPort))
	cobra.CheckErr(viper.BindPFlag("twitch_port", rootCmd.PersistentFlags().Lookup("twitch-port")))

	rootCmd.PersistentFlags().StringSlice("twitch-channels", []string{}, "Twitch channels to participate in")
	cobra.CheckErr(viper.BindPFlag("twitch_channels", rootCmd.PersistentFlags().Lookup("twitch-channels")))

	// General configuration
	rootCmd.PersistentFlags().BoolP("verbose", "v", false, "enable verbose logging")
	cobra.CheckErr(viper.BindPFlag("verbose", rootCmd.PersistentFlags().Lookup("verbose")))

	rootCmd.PersistentFlags().StringP("name", "n", "", "bot display name")
	cobra.CheckErr(viper.BindPFlag("name", rootCmd.PersistentFlags().Lookup("name")))

	// Discord configuration
	rootCmd.PersistentFlags().String("discord-token", "", "Discord bot token")
	cobra.CheckErr(viper.BindPFlag("discord_token", rootCmd.PersistentFlags().Lookup("discord-token")))

	rootCmd.PersistentFlags().StringSlice("discord-channels", []string{}, "Discord channel IDs to listen in")
	cobra.CheckErr(viper.BindPFlag("discord_channels", rootCmd.PersistentFlags().Lookup("discord-channels")))

	rootCmd.PersistentFlags().String("discord-admin-role", "dwarfbot-admin", "Discord role name for admin commands")
	cobra.CheckErr(viper.BindPFlag("discord_admin_role", rootCmd.PersistentFlags().Lookup("discord-admin-role")))

	rootCmd.PersistentFlags().StringSlice("discord-startup-channels", []string{}, "Discord channel IDs for startup message (defaults to discord-channels if empty)")
	cobra.CheckErr(viper.BindPFlag("discord_startup_channels", rootCmd.PersistentFlags().Lookup("discord-startup-channels")))

	// Metrics configuration
	rootCmd.PersistentFlags().String("metrics-port", "8080", "Port for Prometheus metrics HTTP server")
	cobra.CheckErr(viper.BindPFlag("metrics_port", rootCmd.PersistentFlags().Lookup("metrics-port")))

	// MQTT configuration
	rootCmd.PersistentFlags().Bool("mqtt-enabled", false, "Enable the MQTT-to-Discord bridge (off by default)")
	cobra.CheckErr(viper.BindPFlag("mqtt_enabled", rootCmd.PersistentFlags().Lookup("mqtt-enabled")))

	rootCmd.PersistentFlags().String("mqtt-broker", "", "MQTT broker URL (e.g. tcp://broker.mqtt.svc.cluster.local:1883)")
	cobra.CheckErr(viper.BindPFlag("mqtt_broker", rootCmd.PersistentFlags().Lookup("mqtt-broker")))

	rootCmd.PersistentFlags().String("mqtt-username", "", "MQTT username for authentication")
	cobra.CheckErr(viper.BindPFlag("mqtt_username", rootCmd.PersistentFlags().Lookup("mqtt-username")))

	rootCmd.PersistentFlags().String("mqtt-password", "", "MQTT password for authentication")
	cobra.CheckErr(viper.BindPFlag("mqtt_password", rootCmd.PersistentFlags().Lookup("mqtt-password")))

	rootCmd.PersistentFlags().String("mqtt-client-id", "dwarfbot", "MQTT client identifier")
	cobra.CheckErr(viper.BindPFlag("mqtt_client_id", rootCmd.PersistentFlags().Lookup("mqtt-client-id")))

	rootCmd.PersistentFlags().StringSlice("mqtt-topics", []string{}, "Comma-separated MQTT topic filters to subscribe to")
	cobra.CheckErr(viper.BindPFlag("mqtt_topics", rootCmd.PersistentFlags().Lookup("mqtt-topics")))

	rootCmd.PersistentFlags().StringSlice("mqtt-discord-channels", []string{}, "Discord channel IDs for MQTT digests (defaults to discord-channels if empty)")
	cobra.CheckErr(viper.BindPFlag("mqtt_discord_channels", rootCmd.PersistentFlags().Lookup("mqtt-discord-channels")))

	rootCmd.PersistentFlags().Int("mqtt-flush-seconds", 30, "Digest flush interval in seconds (5-86400)")
	cobra.CheckErr(viper.BindPFlag("mqtt_flush_seconds", rootCmd.PersistentFlags().Lookup("mqtt-flush-seconds")))

	rootCmd.PersistentFlags().Int("mqtt-max-buffer", 500, "Maximum buffered MQTT messages before drop-oldest")
	cobra.CheckErr(viper.BindPFlag("mqtt_max_buffer", rootCmd.PersistentFlags().Lookup("mqtt-max-buffer")))

	rootCmd.PersistentFlags().Int("mqtt-max-payload-bytes", 256, "Per-message payload truncation length")
	cobra.CheckErr(viper.BindPFlag("mqtt_max_payload_bytes", rootCmd.PersistentFlags().Lookup("mqtt-max-payload-bytes")))

	rootCmd.PersistentFlags().Int("mqtt-max-posts-per-flush", 5, "Maximum Discord messages per flush (outbound rate cap)")
	cobra.CheckErr(viper.BindPFlag("mqtt_max_posts_per_flush", rootCmd.PersistentFlags().Lookup("mqtt-max-posts-per-flush")))
}

func getStringSlice(key string) []string {
	v := viper.GetStringSlice(key)
	if len(v) == 1 && strings.Contains(v[0], ",") {
		var out []string
		for _, s := range strings.Split(v[0], ",") {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	}
	return v
}

// initConfig reads in config file and ENV variables if set.
// If no config file is found and none was explicitly requested via --config,
// the bot falls back to environment variables (DWARFBOT_*) and CLI flags.
func initConfig() {
	if cfgFile != "" {
		viper.SetConfigFile(cfgFile)
	} else {
		home, err := os.UserHomeDir()
		if err == nil {
			viper.AddConfigPath(home)
			viper.SetConfigType("yaml")
			viper.SetConfigName(".dwarfbot")
		}
	}

	viper.SetEnvPrefix("DWARFBOT")
	viper.AutomaticEnv()

	if err := viper.ReadInConfig(); err != nil {
		if cfgFile != "" {
			// User explicitly requested a config file that failed to load
			log.Fatalf("Error reading config file: %s", err.Error())
		}
		var notFound viper.ConfigFileNotFoundError
		if errors.As(err, &notFound) {
			log.Println("No config file found; using environment variables and/or CLI flags")
		} else {
			log.Fatalf("Error reading config file: %s", err.Error())
		}
	} else {
		fmt.Fprintln(os.Stderr, "Using config file:", viper.ConfigFileUsed())
	}
}
