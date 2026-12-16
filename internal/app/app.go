package app

import (
	"context"
	"fmt"
	"log"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/buckelew/go-monitor/config"
	"github.com/buckelew/go-monitor/internal/api"
	"github.com/buckelew/go-monitor/internal/database"
	"github.com/buckelew/go-monitor/internal/discord"
	"github.com/buckelew/go-monitor/internal/httpclient"
	"github.com/buckelew/go-monitor/internal/hub"
	"github.com/buckelew/go-monitor/internal/monitor"
	"github.com/buckelew/go-monitor/internal/solver"
	"github.com/buckelew/go-monitor/internal/taskbuild"
	"github.com/buckelew/go-monitor/internal/web"
)

// healthStaleAfter is how long the scheduler may go without a successful task
// run before /healthz reports unhealthy.
const healthStaleAfter = 5 * time.Minute

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.UTC().Format(time.RFC3339)
}

func Run(cfg *config.Config) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Listen for interrupt signals for graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		log.Printf("received signal %v, shutting down...", sig)
		cancel()
	}()

	// pprof server for memory profiling
	go func() {
		log.Println("pprof: http://localhost:6060/debug/pprof/")
		log.Println(http.ListenAndServe(":6060", nil))
	}()

	queries, db, err := database.Connect(cfg.Database)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	// Discord bot
	bot, err := discord.NewBot(cfg.Discord.Token)
	if err != nil {
		log.Fatal(err)
	}
	if err := bot.Open(); err != nil {
		log.Fatal(err)
	}
	defer bot.Close()
	log.Println("discord bot connected")

	notifier := discord.NewNotifier(bot)

	// Event hub
	eventHub := hub.New()

	// Discord hub subscriber — bridges hub events to Discord notifications
	discordSub := discord.NewHubSubscriber(eventHub, notifier, queries)
	go discordSub.Run(ctx)

	// Shape solver client
	solverClient := solver.New(cfg.Solver.BaseURL, cfg.Solver.APIToken)

	// Proxy registry for hot-swapping proxies
	proxyRegistry := httpclient.NewProxyRegistry()

	// Build initial tasks
	dbTasks, err := queries.GetTasks(ctx)
	if err != nil {
		log.Fatal(err)
	}
	initialTasks := taskbuild.BuildInitialTasks(ctx, queries, dbTasks, solverClient, proxyRegistry)

	// Scheduler
	scheduler := monitor.NewScheduler(queries, eventHub)

	// Health check on the pprof port (127.0.0.1:6060 on the host), polled by
	// deploy/watchdog.sh. It fails only when no task has finished a run, success
	// or error, for healthStaleAfter: the scheduler is stuck or dead. Stores
	// blocking every request do not make it fail, so the watchdog does not
	// restart the app over a block it cannot fix.
	startedAt := time.Now()
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		attempt, success := scheduler.LastAttempt(), scheduler.LastSuccess()
		if attempt.IsZero() && time.Since(startedAt) < healthStaleAfter {
			fmt.Fprintln(w, "starting")
			return
		}
		if time.Since(attempt) > healthStaleAfter {
			http.Error(w, "no task has finished a run since "+formatTime(attempt), http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, "ok, last run %s, last success %s\n", formatTime(attempt), formatTime(success))
	})

	buildTask := func(ctx context.Context, q *database.Queries, t database.Task) (monitor.Task, error) {
		return taskbuild.BuildTask(ctx, q, t, solverClient, proxyRegistry)
	}

	// Web dashboard
	webServer := web.NewServer(queries, db, cfg.API.SessionSecret, bot, cfg.Discord.ClientID, proxyRegistry, scheduler, buildTask)
	go func() {
		addr := fmt.Sprintf(":%d", cfg.Web.Port)
		log.Printf("web dashboard: http://localhost%s", addr)
		if err := http.ListenAndServe(addr, webServer); err != nil && err != http.ErrServerClosed {
			log.Printf("web server error: %v", err)
		}
	}()

	// API server
	apiServer := api.NewServer(queries, db, eventHub, scheduler, bot, cfg, buildTask)
	go func() {
		addr := fmt.Sprintf(":%d", cfg.API.Port)
		log.Printf("api server: http://localhost%s", addr)
		if err := http.ListenAndServe(addr, apiServer); err != nil && err != http.ErrServerClosed {
			log.Printf("api server error: %v", err)
		}
	}()

	log.Printf("starting scheduler with %d task(s)", len(initialTasks))
	scheduler.Start(ctx, initialTasks)
	log.Println("shutdown complete")
}
