// Command mebot runs the Mebot QQ bot framework.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/2erTwo6/mebot/internal/agent"
	"github.com/2erTwo6/mebot/internal/app"
	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/extensiondocs"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/logging"
	"github.com/2erTwo6/mebot/internal/media"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/reply"
	"github.com/2erTwo6/mebot/internal/store"
	"github.com/2erTwo6/mebot/internal/websearch"
)

var version = "0.1.0"

func main() {
	configPath := flag.String("config", "mebot.yaml", "path to YAML config")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("mebot " + version)
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		os.Exit(2)
	}
	log, err := logging.Setup(cfg.Log.Level, cfg.Log.Format, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "logging error:", err)
		os.Exit(2)
	}
	slog.SetDefault(log)

	skillsPath, err := extensiondocs.Ensure(cfg.ConfigDir)
	if err != nil {
		log.Error("extract extension development guide", "err", err)
		os.Exit(1)
	}
	log.Info("extension development guide ready", "path", skillsPath)

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		log.Error("open database", "err", err)
		os.Exit(1)
	}
	defer func() { _ = st.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if n, err := st.MarkRunningTasksAbnormal(ctx); err != nil {
		log.Warn("mark abnormal tasks", "err", err)
	} else if n > 0 {
		log.Info("marked previously running tasks abnormal", "count", n)
	}
	if err := st.ResetImagesInFlight(ctx); err != nil {
		log.Warn("reset image jobs", "err", err)
	}

	groupLLM := llm.New(cfg.LLM.Group, log)
	orchestrator := llm.New(cfg.LLM.Private.Orchestrator, log)
	workerLLM := llm.New(cfg.LLM.Private.Worker, log)
	var vlm *llm.Client
	if cfg.Image.Caption.Enabled {
		vlm = llm.New(cfg.LLM.VLM, log)
	}

	ob := onebot.NewServer(cfg.OneBot, log)
	mediaPipeline := media.New(st, cfg.Image, cfg.MediaDir(), vlm, log)
	mediaPipeline.SetMessageFetcher(ob)
	replyEngine := reply.New(st, cfg, groupLLM, ob, log)
	agentManager := agent.New(st, cfg, orchestrator, workerLLM, ob, log)
	agentManager.SetReadyCheck(ob.Connected)
	if cfg.WebSearch.Enabled {
		search := websearch.New(cfg.WebSearch, log)
		replyEngine.SetWebSearch(search)
		agentManager.SetWebSearch(search)
		log.Info("web search enabled", "provider", cfg.WebSearch.Provider,
			"max_results", cfg.WebSearch.MaxResults)
	}
	application := app.New(cfg, log, st, ob, mediaPipeline, replyEngine, agentManager)

	mediaPipeline.Start(ctx)
	replyEngine.Start(ctx)
	agentManager.Start(ctx)
	go agentManager.ReconcileAbnormalTasks(ctx)
	appDone := make(chan struct{})
	go func() {
		defer close(appDone)
		application.Run(ctx)
	}()
	proactiveDone := make(chan struct{})
	go func() {
		defer close(proactiveDone)
		application.RunProactive(ctx)
	}()

	mux := http.NewServeMux()
	mux.Handle(cfg.OneBot.Path, ob.Handler())
	mux.HandleFunc("/healthz", application.Health)
	srv := &http.Server{
		Addr:              cfg.OneBot.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Info("http listening", "addr", cfg.OneBot.Listen, "onebot_path", cfg.OneBot.Path)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server failed", "err", err)
			stop()
		}
	}()

	webhookMux := http.NewServeMux()
	webhookMux.Handle(cfg.Webhook.Path, application.WebhookHandler())
	webhookSrv := &http.Server{
		Addr:              cfg.Webhook.Listen,
		Handler:           webhookMux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Info("webhook listening", "addr", cfg.Webhook.Listen, "path", cfg.Webhook.Path)
		if err := webhookSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("webhook server failed", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	_ = webhookSrv.Shutdown(shutdownCtx)
	select {
	case <-appDone:
	case <-time.After(5 * time.Second):
		log.Warn("event loop did not stop in time")
	}
	select {
	case <-proactiveDone:
	case <-time.After(5 * time.Second):
		log.Warn("proactive loop did not stop in time")
	}
	application.Close()
	_ = ob.Close()
	log.Info("mebot stopped")
}
