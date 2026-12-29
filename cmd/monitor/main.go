package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/agent"
	"github.com/haoqianwei/sing-box-monitor/internal/hub"
	"github.com/haoqianwei/sing-box-monitor/internal/setup"
	"github.com/haoqianwei/sing-box-monitor/internal/wire"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		slog.Error("sing-box-monitor", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Println("Usage: sing-box-monitor hub | agent run|install|uninstall | healthcheck | version")
		return nil
	}
	switch args[0] {
	case "hub":
		flags := flag.NewFlagSet("hub", flag.ContinueOnError)
		cfg := hub.Config{}
		flags.StringVar(&cfg.Listen, "listen", env("MONITOR_LISTEN", ":8080"), "HTTP listen address")
		flags.StringVar(&cfg.PublicURL, "public-url", os.Getenv("MONITOR_PUBLIC_URL"), "browser and Agent HTTPS URL")
		flags.StringVar(&cfg.DataDir, "data-dir", env("MONITOR_DATA_DIR", "data"), "SQLite directory")
		flags.StringVar(&cfg.AssetDir, "asset-dir", env("MONITOR_ASSET_DIR", "dist"), "Agent release assets")
		if err := parse(flags, args[1:]); err != nil {
			return err
		}
		password, err := adminPassword()
		if err != nil {
			return err
		}
		cfg.Password = password
		return hub.Run(ctx, cfg)
	case "agent":
		return runAgent(ctx, args[1:])
	case "healthcheck":
		flags := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
		addr := flags.String("url", "http://127.0.0.1:8080/healthz", "Hub health endpoint")
		if err := parse(flags, args[1:]); err != nil {
			return err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, *addr, nil)
		if err != nil {
			return err
		}
		client := http.Client{Timeout: 3 * time.Second}
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("Hub health check returned HTTP %d", response.StatusCode)
		}
		return nil
	case "version", "--version":
		fmt.Println(version)
		return nil
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func runAgent(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("specify agent run, install or uninstall")
	}
	flags := flag.NewFlagSet("agent "+args[0], flag.ContinueOnError)
	switch args[0] {
	case "run":
		path := flags.String("config", "/etc/sing-box-monitor/agent.json", "Agent configuration")
		if err := parse(flags, args[1:]); err != nil {
			return err
		}
		f, err := os.Open(*path)
		if err != nil {
			return err
		}
		var cfg wire.AgentConfig
		err = json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&cfg)
		_ = f.Close()
		if err != nil {
			return err
		}
		return agent.Run(ctx, cfg)
	case "install", "uninstall":
		caddy := flags.Bool("caddy", false, "manage the independent Caddy NaiveProxy Agent")
		address := flags.String("hub", "", "Hub URL")
		id := flags.String("node", "", "Node ID")
		ticket := flags.String("ticket", "", "short-lived Hub ticket")
		if err := parse(flags, args[1:]); err != nil {
			return err
		}
		operation, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		return setup.Run(operation, args[0], *address, *id, *ticket, *caddy)
	default:
		return fmt.Errorf("unknown Agent command %q", args[0])
	}
}

func env(key string, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func adminPassword() (string, error) {
	password, file := os.Getenv("MONITOR_ADMIN_PASSWORD"), os.Getenv("MONITOR_ADMIN_PASSWORD_FILE")
	if file == "" {
		return password, nil
	}
	if password != "" {
		return "", errors.New("set only one of MONITOR_ADMIN_PASSWORD and MONITOR_ADMIN_PASSWORD_FILE")
	}
	content, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("read administrator password file: %w", err)
	}
	return strings.TrimRight(string(content), "\r\n"), nil
}

func parse(flags *flag.FlagSet, args []string) error {
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments after %s options", flags.Name())
	}
	return nil
}
