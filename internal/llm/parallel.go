package llm

import (
	"context"
	"sync"
)

// Parallel runs tasks with at most workers concurrent goroutines and returns
// results indexed by task position (deterministic ordering). The first error
// (by task index among errors observed) cancels the shared context; all
// started goroutines are joined before returning. workers <= 0 clamps to 1.
func Parallel[T any](ctx context.Context, workers int, tasks []func(context.Context) (T, error)) ([]T, error) {
	results := make([]T, len(tasks))
	if len(tasks) == 0 {
		return results, nil
	}
	if workers <= 0 {
		workers = 1
	}
	if workers > len(tasks) {
		workers = len(tasks)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan int)
	errs := make([]error, len(tasks))
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if runCtx.Err() != nil {
					return
				}
				res, err := tasks[i](runCtx)
				if err != nil {
					errs[i] = err
					cancel()
					continue
				}
				results[i] = res
			}
		}()
	}
	feedDone := make(chan struct{})
	go func() {
		defer close(feedDone)
		defer close(jobs)
		for i := range tasks {
			select {
			case jobs <- i:
			case <-runCtx.Done():
				return
			}
		}
	}()
	wg.Wait()
	<-feedDone
	for _, err := range errs {
		if err != nil {
			return results, err
		}
	}
	if err := ctx.Err(); err != nil {
		return results, err
	}
	return results, nil
}

// RunParallel executes tasks with bounded concurrency, cancelling on the
// first error. It is the no-result form of Parallel.
func RunParallel(ctx context.Context, workers int, tasks []func(context.Context) error) error {
	if len(tasks) == 0 {
		return nil
	}
	wrapped := make([]func(context.Context) (struct{}, error), len(tasks))
	for i := range tasks {
		task := tasks[i]
		wrapped[i] = func(ctx context.Context) (struct{}, error) {
			return struct{}{}, task(ctx)
		}
	}
	_, err := Parallel(ctx, workers, wrapped)
	return err
}
