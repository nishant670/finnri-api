package http

import (
	"context"
	"sync"
	"time"

	"finnri/internal/config"
	"finnri/internal/monitoring"
)

type backgroundJobs struct {
	ctx context.Context
	wg  sync.WaitGroup
}

// StartBackgroundJobs starts the periodic workers. Cancel ctx to stop new
// runs. The returned channel closes after workers have finished active runs.
func StartBackgroundJobs(ctx context.Context, cfg *config.Config) <-chan struct{} {
	jobs := backgroundJobs{ctx: ctx}
	startMaintenanceJobs(&jobs, cfg)
	startSubscriptionAutomation(&jobs)
	startRefundAutomation(&jobs)
	startEMIPayerAutomation(&jobs, cfg)
	startSplitAutoReminders(&jobs)
	startCardStatementAutomation(&jobs)
	startMonthlyReviewJob(&jobs, cfg)
	startFirstWeekJob(&jobs, cfg)

	done := make(chan struct{})
	go func() {
		jobs.wg.Wait()
		close(done)
	}()
	return done
}

func (jobs *backgroundJobs) start(name string, interval time.Duration, run func()) {
	jobs.wg.Go(func() {
		if jobs.ctx.Err() != nil {
			return
		}
		runJob(name, run)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-jobs.ctx.Done():
				return
			case <-ticker.C:
				if jobs.ctx.Err() != nil {
					return
				}
				runJob(name, run)
			}
		}
	})
}

func runJob(name string, run func()) {
	defer func() {
		if recovered := recover(); recovered != nil {
			monitoring.ReportJobPanic(name, recovered)
		}
	}()
	run()
}
