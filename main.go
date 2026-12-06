// Operations service: dynamic modules, automation, orders/payments and service dispatch.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"time"

	"operations/config"
	"operations/handler"
	"operations/routes"
	"operations/services"
)

func main() {
	cfg := config.Load("operations")
	pool, err := services.Connect(context.Background(), cfg.DataServiceURL, cfg.InternalToken)
	if err != nil {
		slog.Error("dataservice connect failed", "err", err)
		os.Exit(1)
	}
	defer pool.Close()
	jwtm := services.NewManager(cfg.JWTSecret, cfg.JWTAccessTTL, cfg.JWTRefreshTTL)
	h := &handler.Handler{DB: pool}
	srv := &http.Server{Addr: cfg.Addr(), Handler: routes.New(h, jwtm), ReadHeaderTimeout: 5 * time.Second}
	slog.Info("operations listening", "addr", cfg.Addr())
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("serve failed", "err", err)
		os.Exit(1)
	}
}
