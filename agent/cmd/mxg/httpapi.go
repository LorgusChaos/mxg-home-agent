//go:build linux

package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"mxg/internal/fileapi"
)

// serveHTTP runs the viewer's data channel (internal/fileapi) until ctx ends. adb stays for maintenance only.
func (a *agent) serveHTTP(ctx context.Context) {
	a.mu.Lock()
	port, token := a.cfg.HTTPPort, a.cfg.HTTPToken
	a.mu.Unlock()
	if port <= 0 {
		log.Printf("http api off (http_port 0)")
		return
	}
	api := &fileapi.Server{Dir: a.dir, Token: token, Status: a.httpStatus}
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           api.Handler(),
		ReadHeaderTimeout: 20 * time.Second,
		WriteTimeout:      10 * time.Minute, // a whole day's CSV over a slow link
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		srv.Shutdown(sctx)
		cancel()
	}()
	for ctx.Err() == nil {
		log.Printf("http api on :%d", port)
		err := srv.ListenAndServe()
		if err == http.ErrServerClosed || ctx.Err() != nil {
			return
		}
		log.Printf("http api: %v (retry in 30s)", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func (a *agent) httpStatus() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := map[string]any{"version": version, "started": a.started.Format("2006-01-02 15:04:05")}
	if !a.last.Time.IsZero() {
		m["inverter_time"] = a.last.Time.Format("2006-01-02 15:04:05")
	}
	if !a.bmsTime.IsZero() {
		m["bms_time"] = a.bmsTime.Format("2006-01-02 15:04:05")
	}
	m["replica"] = repState.snapshot()
	if a.counter != nil {
		m["counter"] = map[string]any{"state": a.counter.State(), "percent": a.counter.Percent()}
	}
	return m
}
