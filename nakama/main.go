// Command gameservers is a Nakama server plugin (Go runtime) that starts a dedicated game server on Survival Servers
// Studio for every match Nakama's matchmaker makes, and sends each player in it the address to join. It is a
// Nakama fleet manager (runtime.FleetManager), so your own Go, Lua or TypeScript code can also start, find and stop
// game servers through nk.GetFleetManager(). Apache-2.0.
//
// Build it with the toolchain and nakama-common version of the Nakama it loads into (see README.md), then put
// gameservers.so in Nakama's runtime path and the settings in runtime.env.
package main

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/heroiclabs/nakama-common/runtime"
)

const moduleVersion = "0.1.0"

// InitModule is called by Nakama when it loads the plugin.
func InitModule(ctx context.Context, logger runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, initializer runtime.Initializer) error {
	env, _ := ctx.Value(runtime.RUNTIME_CTX_ENV).(map[string]string)
	cfg, err := configFromEnv(env)
	if err != nil {
		return fmt.Errorf("game servers: %w", err)
	}
	fm := newFleet(cfg, logger)
	if err := initializer.RegisterFleetManager(fm); err != nil {
		return fmt.Errorf("game servers: registering the fleet manager: %w", err)
	}
	// Turn the matchmaker hook off (GS_MATCHMAKER=off) when your own matchmaker-matched code calls the fleet manager.
	if env["GS_MATCHMAKER"] != "off" {
		err := initializer.RegisterMatchmakerMatched(func(ctx context.Context, logger runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, entries []runtime.MatchmakerEntry) (string, error) {
			return onMatched(ctx, logger, nk.GetFleetManager(), nk.NotificationsSend, entries)
		})
		if err != nil {
			return fmt.Errorf("game servers: registering the matchmaker hook: %w", err)
		}
	}
	logger.Info("game servers %s: app %s at %s, port %q", moduleVersion, cfg.App, cfg.APIURL, cfg.Port)
	return nil
}
