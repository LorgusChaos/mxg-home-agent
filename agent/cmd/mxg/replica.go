//go:build linux

package main

import (
	"context"
	"log"
	"sync"
	"time"

	"mxg/internal/replica"
	"mxg/internal/rules"
)

// replicaState is shown in /v1/status.
type replicaState struct {
	mu      sync.Mutex
	on      bool
	lastRun time.Time
	lastOK  time.Time
	lastErr string
	behind  int64
	copied  int64 // bytes since start
	refused string
}

var repState replicaState

func (s *replicaState) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return map[string]any{"on": false}
	}
	m := map[string]any{"on": true, "behind": s.behind, "copied": s.copied}
	if !s.lastRun.IsZero() {
		m["last_run"] = s.lastRun.Format("2006-01-02 15:04:05")
	}
	if !s.lastOK.IsZero() {
		m["last_ok"] = s.lastOK.Format("2006-01-02 15:04:05")
	}
	if s.lastErr != "" {
		m["error"] = s.lastErr
	}
	if s.refused != "" {
		m["refused"] = s.refused
	}
	return m
}

// replicaLoop copies the data folder to the network disk (see internal/replica). It never blocks recording or
// the bot: a missing disk only shows up in the log and in /v1/status, and the next pass catches up.
func (a *agent) replicaLoop(ctx context.Context) {
	a.mu.Lock()
	cfg := a.cfg.Replica
	if cfg.Server != "" && cfg.ID == "" {
		cfg.ID = "mxg-" + randomToken()[:12]
		a.cfg.Replica.ID = cfg.ID
		if err := a.saveConfig(); err != nil {
			log.Printf("replica: save id: %v", err)
		}
	}
	a.mu.Unlock()
	if cfg.Server == "" || cfg.Share == "" {
		log.Printf("replica off (no replica.server/share in config.json)")
		return
	}
	every := time.Duration(cfg.EveryMin) * time.Minute
	if every <= 0 {
		every = 5 * time.Minute
	}
	rep := &replica.Replicator{Src: a.dir, ID: cfg.ID, Budget: int64(cfg.BudgetKB) << 10}
	repState.mu.Lock()
	repState.on = true
	repState.mu.Unlock()
	log.Printf("replica on: \\\\%s\\%s\\%s every %s", cfg.Server, cfg.Share, cfg.Dir, every)

	backoff := time.Minute
	notifiedRefusal := false
	select { // let the first readings and the Wi-Fi settle
	case <-ctx.Done():
		return
	case <-time.After(30 * time.Second):
	}
	for ctx.Err() == nil {
		pctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		res, err := func() (replica.Result, error) {
			s, err := replica.DialSMB(pctx, cfg.SMBConfig)
			if err != nil {
				return replica.Result{}, err
			}
			defer s.Close()
			return rep.Pass(s)
		}()
		cancel()
		repState.mu.Lock()
		repState.lastRun = time.Now()
		repState.copied += res.Copied
		repState.refused = res.Refused
		if err == nil {
			repState.lastOK, repState.lastErr, repState.behind = repState.lastRun, "", res.Behind
		} else {
			repState.lastErr = err.Error()
		}
		repState.mu.Unlock()

		wait := every
		switch {
		case res.Refused != "":
			log.Printf("replica refused: %s", res.Refused)
			if !notifiedRefusal {
				notifiedRefusal = true
				a.notify([]rules.Event{{Time: time.Now(), Kind: "replica_refused", Notify: true,
					Text: "❗ Копия данных на сетевой диск не пишется: " + res.Refused}})
			}
			wait = 30 * time.Minute
		case err != nil:
			log.Printf("replica: %v (retry in %s)", err, backoff)
			wait = backoff
			if backoff *= 2; backoff > 5*time.Minute {
				backoff = 5 * time.Minute
			}
		default:
			backoff = time.Minute
			if res.Copied > 0 || res.Verified > 0 {
				log.Printf("replica: copied %d B, verified %d day(s), behind %d B", res.Copied, res.Verified, res.Behind)
			}
			if res.Behind > 0 { // catching up: next pass soon
				wait = time.Minute
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
