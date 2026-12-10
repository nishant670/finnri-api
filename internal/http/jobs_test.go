package http

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackgroundJobsRecoverAndWaitForCurrentRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	jobs := backgroundJobs{ctx: ctx}
	var count atomic.Int32
	active := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	jobs.start("test_job", time.Millisecond, func() {
		switch count.Add(1) {
		case 1:
			panic("test panic")
		case 2:
			close(active)
			<-release
		}
	})
	select {
	case <-active:
	case <-time.After(2 * time.Second):
		t.Fatal("worker stopped after a panic")
	}

	cancel()
	done := make(chan struct{})
	go func() {
		jobs.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("worker reported completion before its active run returned")
	default:
	}
	release <- struct{}{}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not stop after cancellation")
	}
	if count.Load() != 2 {
		t.Fatalf("unexpected post-cancellation run, got %d runs", count.Load())
	}
}
